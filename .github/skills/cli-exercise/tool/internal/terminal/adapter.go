package terminal

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cli/cli/v2/cli-exercise/internal/cliutil"
	"github.com/cli/cli/v2/cli-exercise/internal/recording"
)

type adapterMessage struct {
	Type     string            `json:"type"`
	ID       string            `json:"id"`
	OK       bool              `json:"ok"`
	Data     json.RawMessage   `json:"data"`
	ExitCode *int              `json:"exitCode"`
	Signal   *int              `json:"signal"`
	PID      *int              `json:"pid"`
	Private  map[string]string `json:"private"`
}

const adapterEventLimit = 64

// Adapter isolates the native tui-test engine in an owned copy of the Go helper.
type Adapter struct {
	helper       string
	library      string
	args         []string
	command      *exec.Cmd
	input        io.WriteCloser
	events       chan Event
	done         chan struct{}
	mu           sync.Mutex
	writeMu      sync.Mutex
	pending      map[string]chan adapterMessage
	waitErr      error
	closing      atomic.Bool
	processGroup atomic.Int64
	cleanupMu    sync.Mutex
}

// New prepares an adapter without starting a process.
func New(helper, library string) *Adapter {
	return &Adapter{
		helper: helper, library: library, args: []string{"terminal-worker"}, events: make(chan Event, adapterEventLimit+1),
		done: make(chan struct{}), pending: map[string]chan adapterMessage{},
	}
}

// Events returns the ordered, bounded terminal event stream.
func (adapter *Adapter) Events() <-chan Event { return adapter.events }

// Start launches only the selected adapter and target.
func (adapter *Adapter) Start(ctx context.Context, launch LaunchOptions) error {
	if adapter.command != nil {
		return fmt.Errorf("terminal adapter was already started")
	}
	command := exec.Command(adapter.helper, adapter.args...)
	command.Dir = launch.Cwd
	command.Env = []string{}
	for _, key := range []string{"HOME", "USERPROFILE", "APPDATA", "LOCALAPPDATA", "XDG_CONFIG_HOME",
		"XDG_CACHE_HOME", "TMPDIR", "TMP", "TEMP", "SystemRoot", "SystemDrive", "WINDIR", "TERM", "COLORTERM"} {
		if value, exists := launch.Env[key]; exists {
			command.Env = append(command.Env, key+"="+value)
		}
	}
	command.Env = append(command.Env, "CLI_EXERCISE_TERMINAL_WORKER=approved")
	if adapter.library != "" {
		command.Env = append(command.Env, "TUI_TEST_NATIVE_LIBRARY="+adapter.library)
	}
	cliutil.OwnProcessGroup(command)
	input, err := command.StdinPipe()
	if err != nil {
		return err
	}
	output, err := command.StdoutPipe()
	if err != nil {
		return errors.Join(err, input.Close())
	}
	command.Stderr = io.Discard
	adapter.command, adapter.input = command, input
	if err := command.Start(); err != nil {
		return errors.Join(err, input.Close(), output.Close())
	}
	go adapter.read(output)
	return adapter.request(ctx, map[string]any{"op": "open", "launch": launch})
}

func (adapter *Adapter) read(output io.Reader) {
	defer close(adapter.done)
	defer close(adapter.events)
	scanner := bufio.NewScanner(output)
	scanner.Buffer(make([]byte, 64<<10), 64<<20)
	var backlogErr error
	for scanner.Scan() {
		var message adapterMessage
		if err := json.Unmarshal(scanner.Bytes(), &message); err != nil {
			adapter.waitErr = fmt.Errorf("terminal adapter emitted malformed protocol data")
			break
		}
		if message.Type == "response" {
			adapter.mu.Lock()
			response := adapter.pending[message.ID]
			adapter.mu.Unlock()
			if response != nil {
				response <- message
			}
			continue
		}
		if message.Type == "process_group" {
			if message.PID == nil || *message.PID < 0 || *message.PID == 1 || *message.PID == adapter.command.Process.Pid {
				adapter.waitErr = fmt.Errorf("terminal adapter emitted an invalid owned process group")
				break
			}
			previous := adapter.processGroup.Load()
			if *message.PID != 0 && previous != 0 && previous != int64(*message.PID) {
				adapter.waitErr = fmt.Errorf("terminal adapter changed its owned process group")
				break
			}
			adapter.processGroup.Store(int64(*message.PID))
			continue
		}
		if backlogErr != nil {
			continue
		}
		event := Event{Kind: message.Type, Data: message.Data, Private: message.Private,
			ExitCode: message.ExitCode, Signal: message.Signal}
		if message.Type != "data" && message.Type != "exit" {
			event.Kind, event.Err = "error", fmt.Errorf("terminal adapter could not capture its target")
		}
		// Only this reader sends events; reserve a slot for failure rather than blocking response decoding.
		if len(adapter.events) >= adapterEventLimit {
			backlogErr = fmt.Errorf("terminal event backlog exceeded %d queued events; capture is incomplete", adapterEventLimit)
			adapter.events <- Event{Kind: "error", Err: backlogErr}
		} else {
			adapter.events <- event
		}
	}
	if err := scanner.Err(); err != nil {
		adapter.waitErr = fmt.Errorf("terminal adapter protocol stream failed: %w", err)
	}
	adapter.waitErr = errors.Join(adapter.waitErr, adapter.killTerminalGroup())
	if adapter.waitErr != nil {
		adapter.waitErr = errors.Join(adapter.waitErr, cliutil.KillOwned(adapter.command))
	}
	waitErr := adapter.command.Wait()
	adapter.waitErr = errors.Join(adapter.waitErr, waitErr, backlogErr)
	if !adapter.closing.Load() && backlogErr == nil {
		adapter.events <- Event{Kind: "error", Err: fmt.Errorf("terminal adapter ended before owned cleanup")}
	}
}

func (adapter *Adapter) killTerminalGroup() error {
	adapter.cleanupMu.Lock()
	defer adapter.cleanupMu.Unlock()
	group := adapter.processGroup.Load()
	if group == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3500*time.Millisecond)
	defer cancel()
	if err := cliutil.KillProcessGroup(ctx, int(group)); err != nil {
		return err
	}
	adapter.processGroup.CompareAndSwap(group, 0)
	return nil
}

func (adapter *Adapter) request(ctx context.Context, request map[string]any) error {
	id, err := cliutil.NewRequestID()
	if err != nil {
		return err
	}
	request["id"] = id
	data, err := json.Marshal(request)
	if err != nil {
		return err
	}
	if len(data) > 1<<20 {
		return fmt.Errorf("terminal adapter request exceeds its bounded size")
	}
	response := make(chan adapterMessage, 1)
	adapter.mu.Lock()
	adapter.pending[id] = response
	adapter.mu.Unlock()
	defer func() {
		adapter.mu.Lock()
		delete(adapter.pending, id)
		adapter.mu.Unlock()
	}()
	adapter.writeMu.Lock()
	_, err = adapter.input.Write(append(data, '\n'))
	adapter.writeMu.Unlock()
	if err != nil {
		return fmt.Errorf("terminal adapter input delivery failed")
	}
	select {
	case result := <-response:
		if !result.OK {
			return fmt.Errorf("terminal adapter rejected a mechanical operation")
		}
		return nil
	case <-ctx.Done():
		return fmt.Errorf("terminal adapter operation did not complete: %w", ctx.Err())
	case <-adapter.done:
		return fmt.Errorf("terminal adapter closed during an operation")
	}
}

// Input delivers an already validated physical action.
func (adapter *Adapter) Input(ctx context.Context, action json.RawMessage) error {
	return adapter.request(ctx, map[string]any{"op": "input", "action": action})
}

// Close stops and reaps the owned adapter and terminal.
func (adapter *Adapter) Close(ctx context.Context) error {
	if adapter.command == nil || adapter.command.Process == nil {
		return nil
	}
	adapter.closing.Store(true)
	select {
	case <-adapter.done:
		return adapter.waitErr
	default:
	}
	requestErr := adapter.request(ctx, map[string]any{"op": "close"})
	closeErr := adapter.input.Close()
	select {
	case <-adapter.done:
		return errors.Join(requestErr, closeErr, adapter.waitErr)
	case <-ctx.Done():
		killErr := errors.Join(adapter.killTerminalGroup(), cliutil.KillOwned(adapter.command))
		select {
		case <-adapter.done:
			return errors.Join(ctx.Err(), requestErr, closeErr, killErr, adapter.waitErr)
		case <-time.After(5 * time.Second):
			return errors.Join(ctx.Err(), killErr, fmt.Errorf("owned adapter did not stop"))
		}
	}
}

// FromReceipt validates selected tools before creating the production adapter.
func FromReceipt(ctx context.Context, skillRoot, receiptPath string) (*Adapter, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !cliutil.ManagedProcesses() {
		return nil, fmt.Errorf("owned terminal process cleanup is not implemented on this platform")
	}
	var receipt recording.Receipt
	if _, err := cliutil.ReadJSON(receiptPath, 4<<20, &receipt); err != nil {
		return nil, fmt.Errorf("ready preflight receipt is unavailable")
	}
	hash, err := cliutil.ManifestHash(skillRoot)
	if err != nil || receipt.SchemaVersion != 2 || receipt.Status != "ready" || receipt.Manifest != hash {
		return nil, fmt.Errorf("preflight receipt does not match the pinned manifests")
	}
	selected := receipt.Tools.TUITest
	if selected == nil || !filepath.IsAbs(selected.Path) || selected.Version != Version {
		return nil, fmt.Errorf("preflight must identify the pinned tui-test helper")
	}
	actual, err := cliutil.SHA256File(selected.Path)
	if err != nil || selected.SHA256 != actual {
		return nil, fmt.Errorf("the tui-test helper no longer matches preflight")
	}
	library := receipt.Tools.NativeLibrary
	if library == nil || !filepath.IsAbs(library.Path) {
		return nil, fmt.Errorf("preflight must select a fixed native tui-test engine")
	}
	actual, err = cliutil.SHA256File(library.Path)
	if err != nil || actual != library.SHA256 {
		return nil, fmt.Errorf("the selected tui-test native engine no longer matches preflight")
	}
	return New(selected.Path, library.Path), nil
}
