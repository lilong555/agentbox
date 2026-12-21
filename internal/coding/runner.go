package coding

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/lilong555/agentbox/internal/client"
	"github.com/lilong555/agentbox/internal/network"
	"github.com/lilong555/agentbox/internal/policy"
	"github.com/lilong555/agentbox/internal/protocol"
)

type Runner struct {
	Client         *client.Client
	ExpectedDigest string
}

type RunArgs struct {
	Args []string `json:"args" jsonschema:"Argument vector in the sandbox. Use /bin/sh -c explicitly for shell syntax."`
}

type Result struct {
	ID     string `json:"run_id"`
	Code   int    `json:"exit_code"`
	Reason string `json:"reason"`
	Output string `json:"output"`
}

var (
	errUnavailable = errors.New("sandbox unavailable")
	errIncomplete  = errors.New("incomplete command result")
)

// Run has a single effect on the daemon. No command or input is replayed.
// Cleanup is outside the request deadline, including when MCP cancels a call.
func (r Runner) Run(ctx context.Context, workspace protocol.Workspace, a RunArgs) (out Result, err error) {
	req := protocol.Start{Args: a.Args, TimeoutMS: 30000, CloseStdin: true}
	if len(a.Args) == 0 || len(a.Args) > 256 || a.Args[0] == "" {
		return out, errors.New("invalid command")
	}
	for _, arg := range a.Args {
		if strings.IndexByte(arg, 0) >= 0 {
			return out, errors.New("invalid command")
		}
	}
	if b, _ := json.Marshal(req); len(b) > protocol.MaxFrame {
		return out, errors.New("command too long")
	}
	if err = workspace.Validate(); err != nil {
		return out, err
	}

	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	spec := protocol.Create{
		NetworkPolicy: &policy.Spec{Mode: policy.Disabled}, CredentialRoutes: []protocol.CredentialRoute{},
		Limits: protocol.Limits{MemoryBytes: 512 << 20, CPUMillis: 1000, Pids: 256}, TTLSeconds: 90,
	}
	var box protocol.Sandbox
	if err = r.Client.Do(ctx, "POST", "/v1/sandboxes", spec, &box); err != nil {
		var api *client.HTTPError
		if errors.As(err, &api) && api.Status == 429 {
			return out, errors.New("sandbox capacity reached")
		}
		return out, errUnavailable
	}
	if !network.ValidID(box.ID) {
		return out, errUnavailable
	}
	base := "/v1/sandboxes/" + box.ID
	defer func() {
		cleanup, done := context.WithTimeout(context.Background(), 50*time.Second)
		defer done()
		if r.Client.Do(cleanup, "DELETE", base, nil, nil) != nil {
			out = Result{}
			err = errors.Join(err, errors.New("sandbox cleanup pending"))
		}
	}()
	if box.State != "running" || box.NetworkPolicy.Mode != policy.Disabled || box.CredentialRoutes == nil || len(box.CredentialRoutes) != 0 ||
		box.Limits != spec.Limits || (r.ExpectedDigest != "" && r.ExpectedDigest != box.ImageDigest) {
		return out, errors.New("sandbox profile mismatch")
	}
	if r.Client.Do(ctx, "POST", base+"/workspace", workspace, nil) != nil {
		return out, errors.New("workspace upload failed")
	}
	var session protocol.Session
	if r.Client.Do(ctx, "POST", base+"/sessions", req, &session) != nil || session.ID == "" {
		return out, errors.New("command could not start")
	}
	data, exit, err := r.Client.CombinedOutput(ctx, base+"/sessions/"+session.ID, 64<<10)
	if errors.Is(err, client.ErrOutputLimit) {
		return out, err
	}
	if err != nil || exit.Code == nil {
		return out, errIncomplete
	}
	return Result{box.ID, *exit.Code, exit.Reason, string(data)}, nil
}
