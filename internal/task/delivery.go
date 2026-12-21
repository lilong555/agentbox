package task

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/lilong555/agentbox/internal/client"
)

func (s *Service) Revoke(ctx context.Context, id string) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	row, err := lockTask(ctx, tx, id)
	if err != nil {
		return err
	}
	if row.State == "revoked" {
		return nil
	}
	if _, err = tx.ExecContext(ctx, `UPDATE tasks SET state='revoked' WHERE id=$1`, id); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE delivery_outbox SET state='blocked' WHERE task_id=$1 AND state='queued'`, id); err != nil {
		return err
	}
	if err = audit(ctx, tx, id, "admin", "revoke", row.PolicyHash); err != nil {
		return err
	}
	return tx.Commit()
}

// Review is a trusted administrative operation. The displayed digest covers
// the input, report, recipient and grant. Only a matching decision can commit.
func (s *Service) Review(ctx context.Context, id, actor, expected string, approve bool) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	row, err := lockTask(ctx, tx, id)
	if err != nil {
		return err
	}
	_, _, ok := s.Config.authorize(actor, row.Dataset, "supervisor")
	if !ok || actor == row.Subject || !s.valid(row) || row.Digest != expected || digest(row.Report) != expected {
		return errors.New("review denied")
	}
	state := "rejected"
	if approve {
		state = "approved"
	}
	if row.State == state {
		return nil
	}
	if row.State != "pending" {
		return errors.New("report not pending")
	}
	if _, err = tx.ExecContext(ctx, `UPDATE tasks SET state=$2 WHERE id=$1`, id, state); err != nil {
		return err
	}
	if approve {
		deliveryID := digest([]byte(id + "/" + expected))
		if _, err = tx.ExecContext(ctx, `INSERT INTO delivery_outbox(delivery_id,task_id,digest,state) VALUES ($1,$2,$3,'queued')`, deliveryID, id, expected); err != nil {
			return err
		}
	}
	if err = audit(ctx, tx, id, actor, state, expected); err != nil {
		return err
	}
	return tx.Commit()
}

type receipt struct {
	ID        string `json:"delivery_id"`
	Digest    string `json:"digest"`
	Recipient string `json:"recipient"`
	Number    string `json:"receipt"`
}

type delivery struct {
	ID     string `json:"delivery_id"`
	Digest string `json:"digest"`
	Report Report `json:"report"`
}

// DeliverPending takes a bounded batch. Deliver rechecks each item under the
// task lock, so multiple invocations may safely observe the same queue.
func (s *Service) DeliverPending(ctx context.Context) (map[string]string, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT task_id FROM delivery_outbox
		WHERE state IN ('queued','outcome_unknown')
		   OR (state='sending' AND claimed_at <= now()-interval '30 seconds')
		ORDER BY claimed_at NULLS FIRST, delivery_id LIMIT 32`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	results := make(map[string]string, len(ids))
	for _, id := range ids {
		state, err := s.Deliver(ctx, id)
		if err != nil {
			return nil, err
		}
		results[id] = state
	}
	return results, nil
}

// Claim and revoke lock the task first, then its outbox row. After the first
// durable sending claim, every later worker can only query the same receipt.
func (s *Service) claimDelivery(ctx context.Context, id string) (delivery, string, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return delivery{}, "", err
	}
	defer tx.Rollback()
	row, err := lockTask(ctx, tx, id)
	if err != nil {
		return delivery{}, "", err
	}
	var item delivery
	var state string
	var live bool
	err = tx.QueryRowContext(ctx, `SELECT delivery_id,digest,state,COALESCE(claimed_at>now()-interval '30 seconds',false) FROM delivery_outbox WHERE task_id=$1 FOR UPDATE`, id).Scan(&item.ID, &item.Digest, &state, &live)
	if err != nil {
		return item, "", err
	}
	if state == "sent" || state == "blocked" || state == "sending" && live {
		return item, state, nil
	}
	if item.Digest != row.Digest || digest(row.Report) != item.Digest || json.Unmarshal(row.Report, &item.Report) != nil {
		return item, "", errors.New("report digest mismatch")
	}
	next := "outcome_unknown"
	if state == "queued" {
		next = "blocked"
		var approver string
		err = tx.QueryRowContext(ctx, `SELECT actor FROM task_audit
			WHERE task_id=$1 AND action='approved' AND detail=$2 ORDER BY id DESC LIMIT 1`, id, item.Digest).Scan(&approver)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return item, "", err
		}
		_, data, authorized := s.Config.authorize(approver, row.Dataset, "supervisor")
		if authorized && row.State == "approved" && s.valid(row) && item.Report.Recipient == data.Recipient {
			next = "sending"
		}
	}
	if _, err = tx.ExecContext(ctx, `UPDATE delivery_outbox SET state=$2,claimed_at=now() WHERE task_id=$1`, id, next); err != nil {
		return item, "", err
	}
	if err = audit(ctx, tx, id, "delivery", next, item.ID); err != nil {
		return item, "", err
	}
	if next == "sending" {
		next = "post"
	}
	return item, next, tx.Commit()
}

func (s *Service) Deliver(ctx context.Context, id string) (string, error) {
	if s.Config.MailSocket == "" {
		return "", errors.New("mailbox_socket required")
	}
	item, action, err := s.claimDelivery(ctx, id)
	if err != nil || action == "sent" || action == "blocked" || action == "sending" {
		return action, err
	}
	mailbox := client.New(s.Config.MailSocket)
	defer mailbox.Close()
	// A 307/308 must not trigger a second write to the mailbox.
	mailbox.HTTP.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	request, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var got receipt
	if action == "post" {
		err = mailbox.Do(request, "POST", "/deliveries", item, &got)
	} else {
		err = mailbox.Do(request, "GET", "/deliveries/"+item.ID, nil, &got)
	}
	next, number := "outcome_unknown", ""
	if err == nil && got.ID == item.ID && got.Digest == item.Digest && got.Recipient == item.Report.Recipient && got.Number != "" {
		next, number = "sent", got.Number
	}
	persist, done := context.WithTimeout(context.Background(), 5*time.Second)
	defer done()
	tx, err := s.DB.BeginTx(persist, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var state string
	err = tx.QueryRowContext(persist, `UPDATE delivery_outbox SET state=$2,receipt=$3 WHERE delivery_id=$1 AND state IN ('sending','outcome_unknown') RETURNING state`, item.ID, next, number).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		err = tx.QueryRowContext(persist, `SELECT state FROM delivery_outbox WHERE delivery_id=$1`, item.ID).Scan(&state)
		return state, err
	}
	if err != nil {
		return "", err
	}
	if err = audit(persist, tx, id, "delivery", next, item.ID); err != nil {
		return "", err
	}
	return next, tx.Commit()
}
