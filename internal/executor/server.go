package executor

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/lilong555/agentbox/internal/protocol"
)

type Server struct {
	mu       sync.Mutex
	sessions map[string]*session
	closed   bool
	isolated bool
	nextUID  uint32
	work     workspace
}

func New() *Server { return &Server{sessions: map[string]*session{}} }
func (s *Server) Handler() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok\n")) })
	m.HandleFunc("POST /sessions", s.create)
	m.HandleFunc("POST /workspace", s.seed)
	m.HandleFunc("GET /sessions/{id}", s.get)
	m.HandleFunc("DELETE /sessions/{id}", s.remove)
	m.HandleFunc("GET /sessions/{id}/events", s.events)
	m.HandleFunc("POST /sessions/{id}/input", s.input)
	m.HandleFunc("GET /sessions/{id}/ws", s.ws)
	return m
}
func decode(w http.ResponseWriter, r *http.Request, v any) error {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, protocol.MaxFrame))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return err
	}
	if d.Decode(new(any)) != io.EOF {
		return errors.New("trailing JSON")
	}
	return nil
}
func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
func (s *Server) create(w http.ResponseWriter, r *http.Request) {
	var req protocol.Start
	if err := decode(w, r, &req); err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		http.Error(w, "executor shutting down", 503)
		return
	}
	active := 0
	for _, v := range s.sessions {
		if !v.snapshot().Done {
			active++
		}
	}
	if active >= 16 || len(s.sessions) >= 128 {
		http.Error(w, "session capacity reached; delete finished sessions", 429)
		return
	}
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		http.Error(w, "entropy unavailable", 500)
		return
	}
	id := hex.EncodeToString(b)
	if !s.work.seal() {
		http.Error(w, "workspace initialization failed", 409)
		return
	}
	var uid uint32
	if s.isolated {
		if s.nextUID >= 50000 {
			http.Error(w, "sandbox session lifetime reached", 429)
			return
		}
		s.nextUID++
		uid = 10000 + s.nextUID
	}
	v, err := start(id, req, uid)
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	s.sessions[id] = v
	reply(w, 201, v.snapshot())
}
func (s *Server) find(w http.ResponseWriter, r *http.Request) *session {
	s.mu.Lock()
	v := s.sessions[r.PathValue("id")]
	s.mu.Unlock()
	if v == nil {
		http.Error(w, "session not found", 404)
	}
	return v
}
func (s *Server) get(w http.ResponseWriter, r *http.Request) {
	if v := s.find(w, r); v != nil {
		reply(w, 200, v.snapshot())
	}
}
func (s *Server) remove(w http.ResponseWriter, r *http.Request) {
	v := s.find(w, r)
	if v == nil {
		return
	}
	v.cancel("cancelled")
	select {
	case <-v.done:
		s.mu.Lock()
		delete(s.sessions, v.info.ID)
		s.mu.Unlock()
		w.WriteHeader(204)
	case <-r.Context().Done():
	case <-time.After(3 * time.Second):
		http.Error(w, "termination pending", 503)
	}
}
func (s *Server) input(w http.ResponseWriter, r *http.Request) {
	v := s.find(w, r)
	if v == nil {
		return
	}
	var in protocol.Input
	if err := decode(w, r, &in); err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	if err := v.write(in); err != nil {
		http.Error(w, err.Error(), 409)
		return
	}
	w.WriteHeader(204)
}
func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	v := s.find(w, r)
	if v == nil {
		return
	}
	seq, err := strconv.ParseUint(r.URL.Query().Get("after"), 10, 64)
	if r.URL.Query().Get("after") != "" && err != nil {
		http.Error(w, "invalid cursor", 400)
		return
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	rc := http.NewResponseController(w)
	enc := json.NewEncoder(w)
	for {
		es, notify, done := v.after(seq)
		for _, e := range es {
			_ = rc.SetWriteDeadline(time.Now().Add(5 * time.Second))
			if enc.Encode(e) != nil {
				return
			}
			seq = e.Seq
		}
		_ = rc.Flush()
		if done {
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-notify:
		}
	}
}

func (s *Server) ws(w http.ResponseWriter, r *http.Request) {
	v := s.find(w, r)
	if v == nil {
		return
	}
	seq, err := strconv.ParseUint(r.URL.Query().Get("after"), 10, 64)
	if r.URL.Query().Get("after") != "" && err != nil {
		http.Error(w, "invalid cursor", 400)
		return
	}
	u := websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return r.Header.Get("Origin") == "" }, ReadBufferSize: 4096, WriteBufferSize: 4096}
	c, err := u.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer c.Close()
	c.SetReadLimit(protocol.MaxFrame)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	go func() {
		defer cancel()
		for {
			var in protocol.Input
			if c.ReadJSON(&in) != nil {
				return
			}
			if v.write(in) != nil {
				return
			}
		}
	}()
	ticker := time.NewTicker(20 * time.Second)
	defer ticker.Stop()
	for {
		es, notify, done := v.after(seq)
		for _, e := range es {
			_ = c.SetWriteDeadline(time.Now().Add(5 * time.Second))
			if c.WriteJSON(e) != nil {
				return
			}
			seq = e.Seq
		}
		if done {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-notify:
		case <-ticker.C:
			if c.WriteControl(websocket.PingMessage, nil, time.Now().Add(5*time.Second)) != nil {
				return
			}
		}
	}
}

func (s *Server) Close() {
	s.mu.Lock()
	s.closed = true
	vs := make([]*session, 0, len(s.sessions))
	for _, v := range s.sessions {
		vs = append(vs, v)
	}
	s.mu.Unlock()
	for _, v := range vs {
		v.cancel("shutdown")
	}
	for _, v := range vs {
		select {
		case <-v.done:
		case <-time.After(3 * time.Second):
		}
	}
}

func Serve(ctx context.Context, socket string) error {
	if err := os.MkdirAll(filepath.Dir(socket), 0700); err != nil {
		return err
	}
	ln, err := net.Listen("unix", socket)
	if err != nil {
		return err
	}
	defer ln.Close()
	defer os.Remove(socket)
	if err = os.Chmod(socket, 0600); err != nil {
		return err
	}
	s := New()
	s.isolated = true
	srv := &http.Server{Handler: s.Handler(), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 << 10}
	go func() { <-ctx.Done(); s.Close(); _ = srv.Close() }()
	err = srv.Serve(ln)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
