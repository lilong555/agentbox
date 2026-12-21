package client

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/gorilla/websocket"
)

type Client struct {
	Socket string
	HTTP   *http.Client
}

func New(socket string) *Client {
	d := &net.Dialer{Timeout: 5 * time.Second}
	t := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return d.DialContext(ctx, "unix", socket) }}
	return &Client{Socket: socket, HTTP: &http.Client{Transport: t, Timeout: 60 * time.Second}}
}
func (c *Client) Close() { c.HTTP.CloseIdleConnections() }
func (c *Client) Do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	r, err := http.NewRequestWithContext(ctx, method, "http://agentbox"+path, body)
	if err != nil {
		return err
	}
	r.Header.Set("Content-Type", "application/json")
	requestClient := c.HTTP
	if method == "POST" && path == "/v1/sandboxes" {
		copy := *c.HTTP
		copy.Timeout = 5 * time.Minute
		requestClient = &copy
	}
	resp, err := requestClient.Do(r)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
		return &HTTPError{Status: resp.StatusCode, Body: string(b)}
	}
	if out != nil {
		return json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(out)
	}
	return nil
}
func (c *Client) WebSocket(ctx context.Context, path string) (*websocket.Conn, error) {
	d := websocket.Dialer{HandshakeTimeout: 10 * time.Second, NetDialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", c.Socket)
	}}
	ws, resp, err := d.DialContext(ctx, "ws://agentbox"+path, nil)
	if err != nil && resp != nil {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		return nil, fmt.Errorf("websocket: %s: %w", b, err)
	}
	return ws, err
}
