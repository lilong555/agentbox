// Package task implements the trusted tool gateway for a sales analysis task.
package task

import (
	"bytes"
	"crypto/sha256"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"time"

	"golang.org/x/sys/unix"
)

type Principal struct {
	UID    uint32 `json:"uid"`
	Tenant string `json:"tenant"`
	Region string `json:"region"`
	Role   string `json:"role"`
}

type Dataset struct {
	Tenant    string `json:"tenant"`
	Region    string `json:"region"`
	Version   string `json:"version"`
	Path      string `json:"path"`
	Recipient string `json:"recipient"`
}

type Config struct {
	Socket      string               `json:"socket"`
	SocketGroup int                  `json:"socket_group"`
	AgentSocket string               `json:"agentbox_socket"`
	MailSocket  string               `json:"mailbox_socket"`
	Backend     string               `json:"backend"`
	Image       string               `json:"image"`
	ImageDigest string               `json:"image_digest"`
	Principals  map[string]Principal `json:"principals"`
	Datasets    map[string]Dataset   `json:"datasets"`
}

func (c Config) Validate() error {
	if !filepath.IsAbs(c.Socket) || !filepath.IsAbs(c.AgentSocket) || filepath.Clean(c.Socket) == filepath.Clean(c.AgentSocket) || c.SocketGroup < 0 {
		return errors.New("invalid socket configuration")
	}
	if c.MailSocket != "" && (!filepath.IsAbs(c.MailSocket) || c.MailSocket == c.Socket || c.MailSocket == c.AgentSocket) {
		return errors.New("invalid mailbox socket")
	}
	switch c.Backend {
	case "runsc":
		if c.Image != "" || c.ImageDigest != "" {
			return errors.New("runsc uses the administrator rootfs")
		}
	case "containerd":
		if c.Image == "" || !regexp.MustCompile(`^sha256:[0-9a-f]{64}$`).MatchString(c.ImageDigest) {
			return errors.New("image and image_digest required")
		}
	default:
		return errors.New("backend must be runsc or containerd")
	}
	for name, user := range c.Principals {
		if name == "" || user.Tenant == "" || user.Region == "" || (user.Role != "analyst" && user.Role != "supervisor") {
			return errors.New("invalid principal configuration")
		}
	}
	for name, d := range c.Datasets {
		if name == "" || d.Tenant == "" || d.Region == "" || !filepath.IsAbs(d.Path) || d.Version == "" || d.Recipient == "" {
			return errors.New("incomplete dataset configuration")
		}
	}
	return nil
}

func (c Config) authorize(user, ref, role string) (Principal, Dataset, bool) {
	principal, found := c.Principals[user]
	data, exists := c.Datasets[ref]
	ok := found && exists && principal.Role == role && principal.Tenant == data.Tenant && principal.Region == data.Region
	return principal, data, ok
}

func digest(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }

func policyVersion(principal Principal, dataset Dataset) string {
	blob, _ := json.Marshal([]any{principal, dataset})
	return digest(blob)
}

type Sales struct {
	Rows   int64  `json:"rows"`
	Q2     int64  `json:"q2_fen"`
	Q3     int64  `json:"q3_fen"`
	Growth *int64 `json:"growth_bps"`
}

type salesInput struct {
	csv    []byte
	totals Sales
}

// Build the exact bytes that will cross the boundary and the trusted answer
// together. Only rows in the granted region enter the sandbox.
func loadInput(d Dataset) (salesInput, error) {
	var result salesInput
	file, err := os.OpenFile(d.Path, os.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW, 0)
	if err != nil {
		return result, err
	}
	defer file.Close()
	const maxInput = 4 << 20
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxInput {
		return result, errors.New("expected a regular CSV file up to 4 MiB")
	}
	data, err := io.ReadAll(io.LimitReader(file, maxInput+1))
	if err != nil || len(data) > maxInput {
		return result, errors.New("invalid source size")
	}
	reader := csv.NewReader(bytes.NewReader(data))
	header, err := reader.Read()
	if err != nil || !slices.Equal(header, []string{"tenant", "region", "quarter", "amount_fen"}) {
		return result, errors.New("missing CSV column")
	}
	var filtered bytes.Buffer
	writer := csv.NewWriter(&filtered)
	_ = writer.Write(header[1:])
	var q2, q3 bool
	for {
		row, err := reader.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return result, err
		}
		if row[0] != d.Tenant || row[1] != d.Region || (row[2] != "Q2" && row[2] != "Q3") {
			continue
		}
		value, err := strconv.ParseInt(row[3], 10, 64)
		// The bounds also leave headroom for the basis point calculation.
		if err != nil || value < -1000000000 || value > 1000000000 || result.totals.Rows >= 100000 {
			return result, errors.New("invalid amount or row count")
		}
		if row[2] == "Q2" {
			q2 = true
			result.totals.Q2 += value
		} else {
			q3 = true
			result.totals.Q3 += value
		}
		result.totals.Rows++
		_ = writer.Write(row[1:])
	}
	if !q2 || !q3 {
		return result, errors.New("both quarters required")
	}
	writer.Flush()
	result.csv = filtered.Bytes()
	if base := result.totals.Q2; base != 0 {
		delta := result.totals.Q3 - base
		if base < 0 {
			base = -base
		}
		growth := delta * 10000 / base
		result.totals.Growth = &growth
	}
	return result, writer.Error()
}

// Decode a flat object with three distinct integer fields. Publication uses
// the trusted totals, never a copy of model-controlled output.
func (s Sales) matches(output []byte) bool {
	dec := json.NewDecoder(bytes.NewReader(output))
	if token, err := dec.Token(); err != nil || token != json.Delim('{') {
		return false
	}
	want := map[string]int64{"rows": s.Rows, "q2_fen": s.Q2, "q3_fen": s.Q3}
	for dec.More() {
		key, err := dec.Token()
		name, ok := key.(string)
		if err != nil || !ok {
			return false
		}
		expected, known := want[name]
		var value *int64
		if !known || dec.Decode(&value) != nil || value == nil || *value != expected {
			return false
		}
		delete(want, name)
	}
	token, err := dec.Token()
	return err == nil && token == json.Delim('}') && len(want) == 0 && dec.Decode(new(any)) == io.EOF
}

type Report struct {
	TaskID     string    `json:"task_id"`
	Tenant     string    `json:"tenant"`
	Recipient  string    `json:"recipient"`
	Dataset    string    `json:"dataset_ref"`
	Version    string    `json:"version"`
	InputHash  string    `json:"input_hash"`
	PolicyHash string    `json:"policy_hash"`
	Expires    time.Time `json:"expires_at"`
	Sales      Sales     `json:"sales"`
}
