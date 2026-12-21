package protocol

import (
	"time"

	"github.com/lilong555/agentbox/internal/policy"
)

const MaxFrame = 64 << 10

type Start struct {
	Args       []string          `json:"args"`
	Env        map[string]string `json:"env,omitempty"`
	Dir        string            `json:"dir,omitempty"`
	PTY        bool              `json:"pty,omitempty"`
	CloseStdin bool              `json:"close_stdin,omitempty"`
	Rows       uint16            `json:"rows,omitempty"`
	Cols       uint16            `json:"cols,omitempty"`
	TimeoutMS  int64             `json:"timeout_ms,omitempty"`
}

type Event struct {
	Seq    uint64 `json:"seq,omitempty"`
	Type   string `json:"type"`
	Stream string `json:"stream,omitempty"`
	Data   []byte `json:"data,omitempty"`
	Code   *int   `json:"code,omitempty"`
	Reason string `json:"reason,omitempty"`
}

type Input struct {
	Type   string `json:"type"`
	Data   []byte `json:"data,omitempty"`
	Rows   uint16 `json:"rows,omitempty"`
	Cols   uint16 `json:"cols,omitempty"`
	Signal string `json:"signal,omitempty"`
}

type Session struct {
	ID        string    `json:"id"`
	PID       int       `json:"pid"`
	PTY       bool      `json:"pty"`
	CreatedAt time.Time `json:"created_at"`
	Done      bool      `json:"done"`
	ExitCode  *int      `json:"exit_code,omitempty"`
	Reason    string    `json:"reason,omitempty"`
	LastSeq   uint64    `json:"last_seq"`
}

type Limits struct {
	MemoryBytes int64 `json:"memory_bytes"`
	CPUMillis   int64 `json:"cpu_millis"`
	Pids        int64 `json:"pids"`
}

// An explicit empty credential_routes list denies every broker route.
// A missing list preserves the original administrator API's domain-only policy.
type CredentialRoute struct {
	Name     string `json:"name"`
	MaxCalls int64  `json:"max_calls"`
}

type Create struct {
	CredentialRoutes []CredentialRoute `json:"credential_routes"`
	Image            string            `json:"image,omitempty"`
	Limits           Limits            `json:"limits"`
	TTLSeconds       int               `json:"ttl_seconds"`
	NetworkPolicy    *policy.Spec      `json:"network_policy,omitempty"`
}

type Startup struct {
	QueueMS    int64 `json:"queue_ms"`
	NetworkMS  int64 `json:"network_ms"`
	ImageMS    int64 `json:"image_ms,omitempty"`
	SnapshotMS int64 `json:"snapshot_ms,omitempty"`
	TaskMS     int64 `json:"task_ms"`
	ReadyMS    int64 `json:"ready_ms"`
}

type Sandbox struct {
	CredentialRoutes []CredentialRoute `json:"credential_routes"`
	Startup          Startup           `json:"startup"`
	RuntimeBackend   string            `json:"runtime_backend"`
	Image            string            `json:"image,omitempty"`
	ImageDigest      string            `json:"image_digest,omitempty"`
	ID               string            `json:"id"`
	State            string            `json:"state"`
	CreatedAt        time.Time         `json:"created_at"`
	ExpiresAt        time.Time         `json:"expires_at"`
	Limits           Limits            `json:"limits"`
	IP               string            `json:"ip,omitempty"`
	Gateway          string            `json:"gateway,omitempty"`
	Error            string            `json:"error,omitempty"`
	OOMKills         uint64            `json:"oom_kills"`
	StopReason       string            `json:"stop_reason,omitempty"`
	NetworkPolicy    policy.Spec       `json:"network_policy"`
}
