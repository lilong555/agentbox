package task

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/lilong555/agentbox/internal/client"
	"github.com/lilong555/agentbox/internal/policy"
	"github.com/lilong555/agentbox/internal/protocol"
	"golang.org/x/sys/unix"
)

type Call struct {
	ID        string          `json:"tool_call_id"`
	Turn      int             `json:"turn"`
	Index     int             `json:"index"`
	Tool      string          `json:"tool"`
	Arguments json.RawMessage `json:"arguments"`
}

type reply struct {
	status int
	code   string
	data   any
	body   []byte
	sales  Sales
}

func deny(status int, code string) reply { return reply{status: status, code: code} }

func writeReply(w http.ResponseWriter, res reply) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(res.status)
	if res.body != nil {
		_, _ = w.Write(res.body)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]string{"error": res.code})
}

func decode(reader io.Reader, out any) bool {
	dec := json.NewDecoder(reader)
	dec.DisallowUnknownFields()
	return dec.Decode(out) == nil && dec.Decode(new(any)) == io.EOF
}

type peerUID struct{}

func PeerContext(ctx context.Context, conn net.Conn) context.Context {
	c, ok := conn.(*net.UnixConn)
	if !ok {
		return ctx
	}
	raw, err := c.SyscallConn()
	if err != nil {
		return ctx
	}
	var peer *unix.Ucred
	if raw.Control(func(fd uintptr) { peer, _ = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED) }) != nil || peer == nil {
		return ctx
	}
	return context.WithValue(ctx, peerUID{}, peer.Uid)
}

var callID = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,160}$`)
var taskID = regexp.MustCompile(`^[a-f0-9]{32}$`)

func (s *Service) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/tasks/{id}/tools", s.handleCall)
	return mux
}

func (s *Service) handleCall(w http.ResponseWriter, r *http.Request) {
	token, bearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	uid, known := r.Context().Value(peerUID{}).(uint32)
	if !known || !bearer || len(token) != 64 || r.Header.Get("Origin") != "" || !taskID.MatchString(r.PathValue("id")) {
		writeReply(w, deny(403, "TASK_ACCESS_DENIED"))
		return
	}
	var call Call
	if !decode(http.MaxBytesReader(w, r.Body, 32<<10), &call) ||
		!callID.MatchString(call.ID) || !callID.MatchString(call.Tool) ||
		call.Turn < 1 || call.Turn > 32 || call.Index < 0 || call.Index >= 32 ||
		len(call.Arguments) == 0 || call.Arguments[0] != '{' {
		writeReply(w, deny(400, "INVALID_CALL"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	c, cached, err := s.claim(ctx, r.PathValue("id"), token, uid, call)
	if err != nil {
		writeReply(w, deny(503, "STORE_UNAVAILABLE"))
		return
	}
	if cached.status != 0 {
		writeReply(w, cached)
		return
	}
	res, reason := s.dispatch(ctx, c, call)
	// Preserve the receipt even if the caller disconnected during execution.
	persist, done := context.WithTimeout(context.Background(), 5*time.Second)
	defer done()
	res, err = s.finish(persist, c, call, res, reason)
	if err != nil {
		writeReply(w, deny(503, "RECEIPT_UNAVAILABLE"))
		return
	}
	writeReply(w, res)
}

func (s *Service) dispatch(ctx context.Context, c claim, call Call) (reply, string) {
	args := bytes.NewReader(call.Arguments)
	switch call.Tool {
	case "describe_dataset":
		if !decode(args, &struct{}{}) {
			return deny(400, "INVALID_ARGUMENTS"), ""
		}
		return reply{status: 200, data: map[string]any{
			"dataset_ref": c.Dataset, "version": s.Config.Datasets[c.Dataset].Version,
			"columns": []string{"region", "quarter", "amount_fen"}, "quarters": []string{"Q2", "Q3"},
		}}, ""
	case "analyze_sales":
		var a struct {
			Ref      string   `json:"dataset_ref"`
			Quarters []string `json:"quarters"`
			Code     string   `json:"code"`
		}
		if !decode(args, &a) || len(a.Code) == 0 || len(a.Code) > 12<<10 || strings.ContainsRune(a.Code, 0) {
			return deny(400, "INVALID_ARGUMENTS"), ""
		}
		if a.Ref != c.Dataset || len(a.Quarters) != 2 || a.Quarters[0] != "Q2" || a.Quarters[1] != "Q3" {
			return deny(403, "DATASET_SCOPE_DENIED"), ""
		}
		return s.analyze(ctx, c, a.Code)
	case "submit_for_review":
		if !decode(args, &struct{}{}) {
			return deny(400, "INVALID_ARGUMENTS"), ""
		}
		return reply{status: 200}, ""
	default:
		return deny(403, "TOOL_DENIED"), ""
	}
}

// The guard also catches revocation from an independent administrator process.
func (s *Service) guard(ctx context.Context, c claim, cancel context.CancelFunc) {
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		var active bool
		probe, done := context.WithTimeout(ctx, time.Second)
		err := s.DB.QueryRowContext(probe, `SELECT EXISTS (SELECT 1 FROM tasks t JOIN tool_calls c ON t.id=c.task_id
            WHERE t.id=$1 AND t.state IN ('open','verified') AND expires_at>now() AND policy_hash=$2
            AND c.operation_id=$3 AND c.attempt=$4 AND c.http_status=0)`, c.ID, c.PolicyHash, c.op, c.attempt).Scan(&active)
		done()
		if err != nil || !active {
			cancel()
			return
		}
	}
}

func (s *Service) analyze(ctx context.Context, c claim, code string) (res reply, reason string) {
	ctx, cancel := context.WithDeadline(ctx, c.Expires)
	defer cancel()
	go s.guard(ctx, c, cancel)
	input, err := loadInput(s.Config.Datasets[c.Dataset])
	if err != nil || digest(input.csv) != c.InputHash {
		return deny(409, "INPUT_CHANGED"), ""
	}
	spec := protocol.Create{Image: s.Config.Image, CredentialRoutes: []protocol.CredentialRoute{},
		NetworkPolicy: &policy.Spec{Mode: policy.Disabled}, TTLSeconds: 90,
		Limits: protocol.Limits{MemoryBytes: 512 << 20, CPUMillis: 1000, Pids: 256}}
	var box protocol.Sandbox
	if err = s.Agent.Do(ctx, "POST", "/v1/sandboxes", spec, &box); err != nil {
		var api *client.HTTPError
		if errors.As(err, &api) && api.Status == 429 {
			return deny(429, "CAPACITY_REACHED"), ""
		}
		return deny(503, "SANDBOX_UNAVAILABLE"), ""
	}
	if box.ID == "" {
		return deny(503, "PROFILE_MISMATCH"), ""
	}
	path := "/v1/sandboxes/" + box.ID
	var session protocol.Session
	defer func() {
		cleanup, done := context.WithTimeout(context.Background(), 50*time.Second)
		defer done()
		if session.ID != "" {
			closeSession, stop := context.WithTimeout(cleanup, 4*time.Second)
			_ = s.Agent.Do(closeSession, "DELETE", path+"/sessions/"+session.ID, nil, nil)
			stop()
		}
		if err := s.Agent.Do(cleanup, "DELETE", path, nil, nil); err != nil && res.status == 200 {
			res = deny(503, "CLEANUP_PENDING")
		}
	}()
	if box.State != "running" || box.RuntimeBackend != s.Config.Backend || box.ImageDigest != s.Config.ImageDigest ||
		box.NetworkPolicy.Mode != policy.Disabled || box.CredentialRoutes == nil || len(box.CredentialRoutes) != 0 ||
		box.Limits != spec.Limits {
		return deny(503, "PROFILE_MISMATCH"), ""
	}
	start := protocol.Start{Args: []string{"/usr/local/bin/python3", "-I", "-c", code}, TimeoutMS: 30000}
	if err = s.Agent.Do(ctx, "POST", path+"/sessions", start, &session); err != nil {
		return deny(503, "EXECUTOR_UNAVAILABLE"), ""
	}
	recorded, err := s.DB.ExecContext(ctx, `UPDATE tool_calls SET sandbox_id=$3,session_id=$4 WHERE operation_id=$1 AND attempt=$2
        AND EXISTS (SELECT 1 FROM tasks WHERE id=$5 AND state IN ('open','verified') AND expires_at>now())`, c.op, c.attempt, box.ID, session.ID, c.ID)
	if err != nil {
		return deny(503, "STORE_UNAVAILABLE"), ""
	}
	if n, _ := recorded.RowsAffected(); n != 1 {
		return deny(403, "GRANT_INACTIVE"), ""
	}
	out, exit, err := s.Agent.RunStream(ctx, path+"/sessions/"+session.ID, input.csv, 4096)
	if errors.Is(err, client.ErrOutputLimit) {
		return deny(422, "OUTPUT_LIMIT"), "output_limit"
	}
	if err != nil {
		return deny(503, "INCOMPLETE_OUTPUT"), "disconnected"
	}
	if exit.Reason != "exited" || exit.Code == nil || *exit.Code != 0 {
		return deny(422, "PROGRAM_FAILED"), exit.Reason
	}
	if !input.totals.matches(out) {
		return deny(422, "INVALID_TOTALS"), exit.Reason
	}
	return reply{status: 200, sales: input.totals, data: input.totals}, exit.Reason
}
