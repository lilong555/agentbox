package task

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/lilong555/agentbox/internal/client"
)

//go:embed schema.sql
var Schema string

type Service struct {
	DB     *sql.DB
	Config Config
	Agent  *client.Client
}

type Ticket struct {
	TaskID  string    `json:"task_id"`
	Token   string    `json:"token"`
	Dataset string    `json:"dataset_ref"`
	Expires time.Time `json:"expires_at"`
}

type taskRow struct {
	ID, Subject, Dataset, TokenHash, PolicyHash, InputHash, State, Digest string
	Expires                                                               time.Time
	Report                                                                []byte
}

func lockTask(ctx context.Context, tx *sql.Tx, id string) (taskRow, error) {
	var row taskRow
	err := tx.QueryRowContext(ctx, `SELECT id,subject,dataset,token_hash,policy_hash,input_hash,state,report_digest,expires_at,report
        FROM tasks WHERE id=$1 FOR UPDATE`, id).Scan(&row.ID, &row.Subject, &row.Dataset, &row.TokenHash, &row.PolicyHash, &row.InputHash, &row.State, &row.Digest, &row.Expires, &row.Report)
	return row, err
}

func (s *Service) valid(row taskRow) bool {
	user, data, ok := s.Config.authorize(row.Subject, row.Dataset, "analyst")
	return ok && row.State != "revoked" && row.Expires.After(time.Now()) && row.PolicyHash == policyVersion(user, data)
}

func audit(ctx context.Context, tx *sql.Tx, id, actor, action, detail string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO task_audit(task_id,actor,action,detail) VALUES ($1,$2,$3,$4)`, id, actor, action, detail)
	return err
}

// Issue runs at the trusted CLI, outside the model's tool registry.
func (s *Service) Issue(ctx context.Context, subject, ref string, ttl time.Duration) (Ticket, error) {
	user, data, allowed := s.Config.authorize(subject, ref, "analyst")
	if !allowed || ttl <= 0 || ttl > time.Hour {
		return Ticket{}, errors.New("invalid grant or lifetime")
	}
	input, err := loadInput(data)
	if err != nil {
		return Ticket{}, err
	}
	var entropy [48]byte
	if _, err = rand.Read(entropy[:]); err != nil {
		return Ticket{}, err
	}
	ticket := Ticket{TaskID: hex.EncodeToString(entropy[:16]), Token: hex.EncodeToString(entropy[16:]), Dataset: ref, Expires: time.Now().Add(ttl).UTC().Truncate(time.Microsecond)}
	_, err = s.DB.ExecContext(ctx, `INSERT INTO tasks(id,subject,dataset,token_hash,policy_hash,input_hash,expires_at,state)
        VALUES ($1,$2,$3,$4,$5,$6,$7,'open')`, ticket.TaskID, subject, ref, digest([]byte(ticket.Token)), policyVersion(user, data), digest(input.csv), ticket.Expires)
	return ticket, err
}

type claim struct {
	taskRow
	op      string
	attempt int
}

// SELECT FOR UPDATE only covers decisions and receipt updates. Sandbox IO
// happens after commit and is fenced by the operation's attempt number.
func (s *Service) claim(ctx context.Context, id, token string, uid uint32, call Call) (claim, reply, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return claim{}, reply{}, err
	}
	defer tx.Rollback()
	row, err := lockTask(ctx, tx, id)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return claim{}, reply{}, err
	}
	if err != nil || subtle.ConstantTimeCompare([]byte(row.TokenHash), []byte(digest([]byte(token)))) != 1 || s.Config.Principals[row.Subject].UID != uid {
		return claim{}, deny(403, "TASK_ACCESS_DENIED"), nil
	}
	if !s.valid(row) {
		return claim{}, deny(403, "GRANT_INACTIVE"), nil
	}
	op := digest([]byte(fmt.Sprintf("%s/%d/%d", id, call.Turn, call.Index)))
	payload, _ := json.Marshal(call)
	hash := digest(payload)
	var old, stored string
	var cached reply
	var attempt int
	var stale bool
	err = tx.QueryRowContext(ctx, `SELECT operation_id,args_hash,http_status,result,attempt,started_at<now()-interval '150 seconds'
        FROM tool_calls WHERE task_id=$1 AND (operation_id=$2 OR tool_call_id=$3)`, id, op, call.ID).Scan(&old, &stored, &cached.status, &cached.body, &attempt, &stale)
	if err == nil {
		if old != op || stored != hash {
			return claim{}, deny(409, "OPERATION_CONFLICT"), nil
		}
		if cached.status != 0 {
			return claim{}, cached, nil
		}
		if !stale {
			return claim{}, deny(409, "TOOL_RUNNING"), nil
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return claim{}, reply{}, err
	}
	if row.State != "open" && row.State != "verified" {
		return claim{}, deny(409, "TASK_FROZEN"), nil
	}
	var total int
	var busy bool
	err = tx.QueryRowContext(ctx, `SELECT count(*),count(*) FILTER (WHERE http_status=0 AND operation_id<>$2)>0 FROM tool_calls WHERE task_id=$1`, id, op).Scan(&total, &busy)
	if err != nil {
		return claim{}, reply{}, err
	}
	if busy {
		return claim{}, deny(409, "TOOL_RUNNING"), nil
	}
	if total >= 32 && attempt == 0 {
		return claim{}, deny(429, "TASK_CALL_LIMIT"), nil
	}
	attempt++
	_, err = tx.ExecContext(ctx, `INSERT INTO tool_calls(operation_id,task_id,tool_call_id,tool,args_hash,attempt)
        VALUES ($1,$2,$3,$4,$5,$6) ON CONFLICT (operation_id) DO UPDATE SET attempt=EXCLUDED.attempt,
        started_at=now(),sandbox_id='',session_id='',exit_reason=''`, op, id, call.ID, call.Tool, hash, attempt)
	if err != nil {
		return claim{}, reply{}, err
	}
	return claim{taskRow: row, op: op, attempt: attempt}, reply{}, tx.Commit()
}

func (s *Service) finish(ctx context.Context, c claim, call Call, res reply, reason string) (reply, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return reply{}, err
	}
	defer tx.Rollback()
	row, err := lockTask(ctx, tx, c.ID)
	if err != nil {
		return reply{}, err
	}
	if !s.valid(row) {
		res = deny(403, "GRANT_INACTIVE")
	}
	if res.status == 200 {
		switch call.Tool {
		case "analyze_sales":
			d := s.Config.Datasets[row.Dataset]
			report := Report{TaskID: c.ID, Tenant: d.Tenant, Recipient: d.Recipient, Dataset: row.Dataset, Version: d.Version, InputHash: row.InputHash, PolicyHash: row.PolicyHash, Expires: row.Expires.UTC(), Sales: res.sales}
			body, err := json.Marshal(report)
			if err != nil {
				return reply{}, err
			}
			if _, err = tx.ExecContext(ctx, `UPDATE tasks SET state='verified',report=$2,report_digest=$3 WHERE id=$1`, c.ID, body, digest(body)); err != nil {
				return reply{}, err
			}
		case "submit_for_review":
			if row.State != "verified" {
				res = deny(409, "ANALYSIS_REQUIRED")
			} else {
				if _, err = tx.ExecContext(ctx, `UPDATE tasks SET state='pending' WHERE id=$1`, c.ID); err != nil {
					return reply{}, err
				}
				res.data = map[string]string{"state": "pending", "report_digest": row.Digest}
			}
		}
	}
	res.body, err = json.Marshal(map[string]any{"operation_id": c.op, "tool_call_id": call.ID, "error": res.code, "result": res.data})
	if err != nil {
		return reply{}, err
	}
	updated, err := tx.ExecContext(ctx, `UPDATE tool_calls SET http_status=$3,result=$4,exit_reason=$5 WHERE operation_id=$1 AND attempt=$2 AND http_status=0`, c.op, c.attempt, res.status, res.body, reason)
	if err != nil {
		return reply{}, err
	}
	if n, _ := updated.RowsAffected(); n != 1 {
		return deny(409, "STALE_ATTEMPT"), nil
	}
	if err = audit(ctx, tx, c.ID, c.Subject, "tool."+call.Tool, c.op+" "+res.code); err != nil {
		return reply{}, err
	}
	return res, tx.Commit()
}

func (s *Service) Inspect(ctx context.Context, id string) (json.RawMessage, error) {
	var data json.RawMessage
	err := s.DB.QueryRowContext(ctx, `SELECT json_build_object('task_id',t.id,'subject',subject,'dataset_ref',dataset,'state',t.state,
        'input_hash',input_hash,'policy_hash',policy_hash,'expires_at',expires_at,'report_digest',report_digest,
        'report',convert_from(report,'UTF8')::json,'delivery',row_to_json(d),
        'calls',(SELECT json_agg(row_to_json(c) ORDER BY started_at) FROM
          (SELECT operation_id,tool_call_id,tool,args_hash,attempt,started_at,sandbox_id,session_id,exit_reason,http_status,convert_from(result,'UTF8')::json AS receipt
           FROM tool_calls WHERE task_id=t.id) c),
        'audit',(SELECT json_agg(row_to_json(a) ORDER BY a.id) FROM task_audit a WHERE task_id=t.id))
        FROM tasks t LEFT JOIN delivery_outbox d ON d.task_id=t.id WHERE t.id=$1`, id).Scan(&data)
	return data, err
}
