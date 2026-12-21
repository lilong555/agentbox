package coding

import (
	"context"
	"errors"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	callBudget = 64
	runBudget  = 12
)

type task struct {
	lifetime    context.Context
	project     *Project
	runner      Runner
	busy        chan struct{}
	calls, runs int
}

// Server owns a single task and is intended for a single stdio connection.
func Server(lifetime context.Context, p *Project, r Runner) *mcp.Server {
	t := &task{lifetime: lifetime, project: p, runner: r, busy: make(chan struct{}, 1)}
	s := mcp.NewServer(&mcp.Implementation{Name: "agentbox", Version: "1.0.0"}, nil)
	add(s, t, "list_files", "List authorized repository files with their edit grants and revisions.", local(p.list))
	add(s, t, "read_file", "Read a line range from one authorized file.", local(p.read))
	add(s, t, "search", "Search for literal text in the source snapshot. Returns up to 40 matches.", local(p.search))
	add(s, t, "replace_text", "Replace one unique match in an editable file. Supply the current revision. Only these explicit edits persist.", local(p.edit))
	add(s, t, "run_command", "Run argv at /work in a fresh offline sandbox with the latest edits. Scratch changes are discarded. Stdin is closed. Output includes stderr. 30 seconds and 64 KiB per command.", t.run)
	add(s, t, "changes", "Return the edited files and their base digests for review. The host checkout is unchanged.", local(p.changes))
	return s
}

func local[In, Out any](f func(In) (Out, error)) func(context.Context, In) (Out, error) {
	return func(_ context.Context, arg In) (Out, error) { return f(arg) }
}

func add[In, Out any](s *mcp.Server, t *task, name, description string, fn func(context.Context, In) (Out, error)) {
	mcp.AddTool(s, &mcp.Tool{Name: name, Description: description}, func(ctx context.Context, _ *mcp.CallToolRequest, a In) (*mcp.CallToolResult, Out, error) {
		var zero Out
		select {
		case t.busy <- struct{}{}:
			defer func() { <-t.busy }()
		default:
			return nil, zero, errors.New("another tool is active")
		}
		if ctx.Err() != nil || t.lifetime.Err() != nil {
			return nil, zero, errors.New("task cancelled")
		}
		// The supervisor must be able to export edits after the agent's last call.
		if name != "changes" {
			if t.calls >= callBudget {
				return nil, zero, errors.New("tool call budget reached")
			}
			t.calls++
		}
		out, err := fn(ctx, a)
		return nil, out, err
	})
}

func (t *task) run(ctx context.Context, a RunArgs) (Result, error) {
	if t.runs >= runBudget {
		return Result{}, errors.New("run budget reached")
	}
	t.runs++
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(t.lifetime, cancel)
	defer stop()
	return t.runner.Run(ctx, t.project.snapshot(), a)
}
