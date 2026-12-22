// Package terminal supplies tui-test sessions for capability probes and execution.
package terminal

import (
	"context"
	"encoding/json"
)

// LaunchOptions describes one explicitly selected, isolated target invocation.
type LaunchOptions struct {
	Executable string            `json:"executable"`
	Args       []string          `json:"args"`
	Cwd        string            `json:"cwd"`
	Env        map[string]string `json:"env"`
	Columns    int               `json:"columns"`
	Rows       int               `json:"rows"`
	FPS        int               `json:"fps,omitempty"`
	Foreground string            `json:"foreground,omitempty"`
	Background string            `json:"background,omitempty"`
}

// Event carries actual terminal output or target lifecycle information.
type Event struct {
	Kind     string
	Data     json.RawMessage
	Private  map[string]string
	ExitCode *int
	Signal   *int
	Err      error
}

// Session is a mechanical terminal boundary without case policy.
// Events remain ordered, and Close waits for the owned adapter and target to stop.
type Session interface {
	Start(context.Context, LaunchOptions) error
	Events() <-chan Event
	Input(context.Context, json.RawMessage) error
	Close(context.Context) error
}
