package client

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/lilong555/agentbox/internal/protocol"
	"golang.org/x/sync/errgroup"
)

var ErrIncomplete = errors.New("incomplete executor output")
var ErrOutputLimit = errors.New("tool output limit exceeded")

// RunStream uses a non-PTY session. The caller owns the session and its cleanup.
// Input has no replay protocol: an ambiguous write fails the entire attempt.
func (c *Client) RunStream(ctx context.Context, path string, input []byte, maxBytes int) ([]byte, protocol.Event, error) {
	group, ctx := errgroup.WithContext(ctx)
	var output []byte
	var exit protocol.Event
	group.Go(func() error {
		var err error
		output, exit, err = c.collect(ctx, path, maxBytes, false)
		return err
	})
	group.Go(func() error {
		for len(input) > 0 {
			n := min(len(input), 32<<10)
			frame := protocol.Input{Type: "stdin", Data: input[:n]}
			if err := c.Do(ctx, http.MethodPost, path+"/input", frame, nil); err != nil {
				return err
			}
			input = input[n:]
		}
		return c.Do(ctx, http.MethodPost, path+"/input", protocol.Input{Type: "eof"}, nil)
	})
	if err := group.Wait(); err != nil {
		return nil, exit, err
	}
	return output, exit, nil
}

// CombinedOutput collects both streams of a non-interactive, closed-stdin
// session. A gap or overflow invalidates the result, including partial output.
func (c *Client) CombinedOutput(ctx context.Context, path string, limit int) ([]byte, protocol.Event, error) {
	return c.collect(ctx, path, limit, true)
}

func (c *Client) collect(ctx context.Context, path string, limit int, combined bool) ([]byte, protocol.Event, error) {
	var out bytes.Buffer
	var exit protocol.Event
	var cursor uint64
	for attempt := 0; attempt < 3; attempt++ {
		err := c.readEvents(ctx, path, &cursor, &out, limit, &exit, combined)
		if err == nil {
			return out.Bytes(), exit, nil
		}
		if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, exit, err
		}
		select {
		case <-ctx.Done():
			return nil, exit, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	return nil, exit, ErrIncomplete
}

func (c *Client) readEvents(ctx context.Context, path string, cursor *uint64, out *bytes.Buffer, limit int, exit *protocol.Event, combined bool) error {
	url := "http://agentbox" + path + "/events?after=" + strconv.FormatUint(*cursor, 10)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return &HTTPError{Status: resp.StatusCode}
	}
	reader := bufio.NewReaderSize(resp.Body, protocol.MaxFrame)
	for {
		line, err := reader.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			return ErrOutputLimit
		}
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return io.ErrUnexpectedEOF
		}
		var event protocol.Event
		if json.Unmarshal(line, &event) != nil || event.Seq == 0 || event.Type == "gap" {
			return ErrIncomplete
		}
		if event.Seq <= *cursor {
			continue
		}
		if event.Seq != *cursor+1 {
			return ErrIncomplete
		}
		*cursor = event.Seq
		switch event.Type {
		case "started":
		case "output":
			if event.Stream == "stderr" && !combined {
				continue
			}
			if event.Stream != "stdout" && event.Stream != "stderr" {
				return ErrIncomplete
			}
			if out.Len()+len(event.Data) > limit {
				return ErrOutputLimit
			}
			out.Write(event.Data)
		case "exit":
			if event.Code == nil || event.Reason == "" {
				return ErrIncomplete
			}
			*exit = event
			return nil
		default:
			return ErrIncomplete
		}
	}
}

type HTTPError struct {
	Status int
	Body   string
}

func (e *HTTPError) Error() string { return fmt.Sprintf("HTTP %d: %s", e.Status, e.Body) }
