package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"os"
	"strings"

	"github.com/lilong555/agentbox/internal/egress"
	"github.com/lilong555/agentbox/internal/manager"
	"github.com/lilong555/agentbox/internal/policy"
	"github.com/lilong555/agentbox/internal/protocol"
)

func jsonReply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
func failure(w http.ResponseWriter, err error) {
	status := 409
	switch {
	case err == os.ErrNotExist:
		status = http.StatusNotFound
	case errors.Is(err, egress.ErrInvalidGrant):
		status = http.StatusBadRequest
	case errors.Is(err, manager.ErrCapacity):
		status = http.StatusTooManyRequests
	case errors.Is(err, manager.ErrClosing):
		status = http.StatusServiceUnavailable
	}
	jsonReply(w, status, map[string]string{"error": err.Error()})
}
func Handler(m *manager.Manager, p *egress.Proxy) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) { jsonReply(w, 200, map[string]string{"status": "ok"}) })
	mux.HandleFunc("POST /v1/sandboxes", func(w http.ResponseWriter, r *http.Request) {
		var req protocol.Create
		d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
		d.DisallowUnknownFields()
		if err := d.Decode(&req); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		if d.Decode(new(any)) != io.EOF {
			http.Error(w, "trailing JSON", 400)
			return
		}
		if req.NetworkPolicy != nil {
			if err := req.NetworkPolicy.Validate(); err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
		}
		s, err := m.Create(r.Context(), req)
		if err != nil {
			failure(w, err)
			return
		}
		jsonReply(w, 201, s)
	})
	mux.HandleFunc("GET /v1/sandboxes", func(w http.ResponseWriter, r *http.Request) { jsonReply(w, 200, m.List()) })
	mux.HandleFunc("GET /v1/sandboxes/{id}", func(w http.ResponseWriter, r *http.Request) {
		s, err := m.Get(r.PathValue("id"))
		if err != nil {
			failure(w, err)
			return
		}
		jsonReply(w, 200, s)
	})
	mux.HandleFunc("DELETE /v1/sandboxes/{id}", func(w http.ResponseWriter, r *http.Request) {
		if err := m.Stop(r.PathValue("id")); err != nil {
			failure(w, err)
			return
		}
		w.WriteHeader(204)
	})
	mux.HandleFunc("GET /v1/sandboxes/{id}/stats", func(w http.ResponseWriter, r *http.Request) {
		s, err := m.Stats(r.Context(), r.PathValue("id"))
		if err != nil {
			failure(w, err)
			return
		}
		jsonReply(w, 200, s)
	})
	mux.HandleFunc("PUT /v1/sandboxes/{id}/network-policy", func(w http.ResponseWriter, r *http.Request) {
		var spec policy.Spec
		d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
		d.DisallowUnknownFields()
		if err := d.Decode(&spec); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		if d.Decode(new(any)) != io.EOF {
			http.Error(w, "trailing JSON", 400)
			return
		}
		if err := spec.Validate(); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		s, err := m.SetNetworkPolicy(r.PathValue("id"), spec)
		if err != nil {
			failure(w, err)
			return
		}
		jsonReply(w, 200, s)
	})
	mux.HandleFunc("DELETE /v1/sandboxes/{id}/credential-routes", func(w http.ResponseWriter, r *http.Request) {
		updated, err := m.RevokeCredentials(r.PathValue("id"))
		if err != nil {
			failure(w, err)
			return
		}
		jsonReply(w, 200, updated)
	})
	bridge := func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Origin") != "" {
			http.Error(w, "origin denied", 403)
			return
		}
		t, err := m.Transport(r.PathValue("id"))
		if err != nil {
			failure(w, err)
			return
		}
		prefix := "/v1/sandboxes/" + r.PathValue("id")
		proxy := httputil.ReverseProxy{Director: func(r *http.Request) {
			r.URL.Scheme = "http"
			r.URL.Host = "executor"
			r.Host = "executor"
			r.URL.Path = strings.TrimPrefix(r.URL.Path, prefix)
			r.URL.RawPath = ""
		}, Transport: t, FlushInterval: -1, ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) { http.Error(w, "executor unavailable", 502) }}
		proxy.ServeHTTP(w, r)
	}
	mux.HandleFunc("POST /v1/sandboxes/{id}/workspace", bridge)
	mux.HandleFunc("/v1/sandboxes/{id}/sessions", bridge)
	mux.HandleFunc("/v1/sandboxes/{id}/sessions/{rest...}", bridge)
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		fmt.Fprintf(w, "# TYPE agentbox_egress_allowed_total counter\nagentbox_egress_allowed_total %d\n# TYPE agentbox_egress_denied_total counter\nagentbox_egress_denied_total %d\n", p.Allowed.Load(), p.Denied.Load())
		c := m.Capacity()
		fmt.Fprintf(w, "# TYPE agentbox_admission_rejected_total counter\nagentbox_admission_rejected_total %d\n", c.Rejected)
		fmt.Fprintf(w, "agentbox_create_pending %d\nagentbox_create_inflight %d\nagentbox_create_concurrency %d\n", c.Pending, c.Creating, c.Concurrency)
		fmt.Fprintf(w, "agentbox_reserved_sandboxes %d\nagentbox_max_sandboxes %d\n", c.Slots, c.MaxSlots)
		fmt.Fprintf(w, "agentbox_reserved_memory_bytes %d\nagentbox_reserved_cpu_millis %d\nagentbox_reserved_pids %d\n", c.Reserved.MemoryBytes, c.Reserved.CPUMillis, c.Reserved.Pids)
		fmt.Fprintf(w, "agentbox_max_reserved_memory_bytes %d\nagentbox_max_reserved_cpu_millis %d\nagentbox_max_reserved_pids %d\n", c.Budget.MemoryBytes, c.Budget.CPUMillis, c.Budget.Pids)
		for _, s := range m.List() {
			fmt.Fprintf(w, "agentbox_sandbox_info{id=%q,state=%q} 1\nagentbox_sandbox_oom_kills_total{id=%q} %d\n", s.ID, s.State, s.ID, s.OOMKills)
		}
	})
	return mux
}
