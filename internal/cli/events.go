package cli

import (
	"encoding/json"
	"io"
	"sync"
	"time"
)

// EventRecord is emitted as a single line of JSON when --json-events is enabled.
type EventRecord struct {
	Type       string   `json:"type"`
	Time       string   `json:"time"`
	Version    string   `json:"version,omitempty"`
	Mode       string   `json:"mode,omitempty"`
	Files      int      `json:"files,omitempty"`
	Dirs       int      `json:"dirs,omitempty"`
	DirHandles int      `json:"dir_handles,omitempty"`
	Trigger    string   `json:"trigger,omitempty"`
	Paths      []string `json:"paths,omitempty"`
	Path       string   `json:"path,omitempty"`
	Command    []string `json:"command,omitempty"`
	PID        uint32   `json:"pid,omitempty"`
	ExitCode   *int     `json:"exit_code,omitempty"`
	DurationMS int64    `json:"duration_ms,omitempty"`
	Killed     bool     `json:"killed,omitempty"`
	Reason     string   `json:"reason,omitempty"`
	Message    string   `json:"message,omitempty"`
}

type eventEmitter struct {
	enabled bool
	w       io.Writer
	mu      sync.Mutex
}

func newEventEmitter(enabled bool, w io.Writer) *eventEmitter {
	return &eventEmitter{enabled: enabled, w: w}
}

func (e *eventEmitter) emit(rec EventRecord) {
	if !e.enabled || e.w == nil {
		return
	}
	rec.Time = time.Now().UTC().Format(time.RFC3339Nano)
	data, err := json.Marshal(rec)
	if err != nil {
		return
	}
	data = append(data, '\n')

	e.mu.Lock()
	_, _ = e.w.Write(data)
	e.mu.Unlock()
}

func intPtr(v int) *int {
	return &v
}
