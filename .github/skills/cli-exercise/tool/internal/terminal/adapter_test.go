package terminal

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cli/cli/v2/cli-exercise/internal/cliutil"
	"github.com/cli/cli/v2/cli-exercise/internal/recording"
	tuitest "github.com/microsoft/tui-test/bindings/go"
	"github.com/stretchr/testify/require"
)

type adapterCapture struct {
	mu     sync.Mutex
	text   string
	events []Event
	done   chan struct{}
}

func (capture *adapterCapture) wait(t *testing.T, expected string) {
	t.Helper()
	require.Eventually(t, func() bool {
		capture.mu.Lock()
		defer capture.mu.Unlock()
		return strings.Contains(capture.text, expected)
	}, 3*time.Second, 5*time.Millisecond, "missing fixture output %q", expected)
}

func (capture *adapterCapture) record(event Event) {
	capture.mu.Lock()
	defer capture.mu.Unlock()
	capture.events = append(capture.events, event)
	if event.Kind == "data" {
		var data recording.TerminalData
		if err := json.Unmarshal(event.Data, &data); err == nil {
			text, err := data.VisibleText()
			if err == nil {
				capture.text += text + "\n"
			}
		}
	}
}

func nativeAdapterCases(t *testing.T) {
	receipt := os.Getenv("CLI_EXERCISE_TEST_RECEIPT")
	if receipt == "" {
		t.Skip("Select a genuine ready receipt for tui-test session checks.")
	}
	skillRoot, err := filepath.Abs("../../..")
	require.NoError(t, err)
	executable, err := os.Executable()
	require.NoError(t, err)
	for _, tc := range []struct {
		name    string
		action  map[string]any
		want    string
		resize  bool
		request map[string]any
	}{
		{name: "unchanged snapshots"},
		{name: "text", action: map[string]any{"type": "text", "text": "Mona"}, want: "Name: Mona"},
		{name: "uppercase key", action: map[string]any{"type": "key", "key": "M"}, want: "Name: M"},
		{name: "named key", action: map[string]any{"type": "key", "key": "down"}, want: "Selected: Blue"},
		{name: "modifier chord", action: map[string]any{"type": "key", "key": []string{"ctrl", "c"}}, want: "Cancelled"},
		{name: "uppercase control M", action: map[string]any{"type": "key", "key": []string{"ctrl", "M"}}, want: "Submitted"},
		{name: "uppercase control I", action: map[string]any{"type": "key", "key": []string{"ctrl", "I"}}, want: "Focus: choice"},
		{name: "shifted letter", action: map[string]any{"type": "key", "key": []string{"shift", "m"}}, want: "Name: M"},
		{name: "resize", action: map[string]any{"type": "resize", "columns": 90, "rows": 30}, resize: true},
		{name: "mouse", action: map[string]any{"type": "click", "x": 4, "y": 2}, want: "Clicked"},
		{name: "no controller interpreter", request: map[string]any{"op": "run_controller", "controller": map[string]any{"rules": []any{}}}},
		{name: "no semantic policy", request: map[string]any{"op": "input", "action": map[string]any{"type": "select", "label": "Apply"}}},
		{name: "no second target", request: map[string]any{"op": "open", "launch": map[string]any{}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			for _, directory := range []string{"work", "home"} {
				require.NoError(t, os.Mkdir(filepath.Join(root, directory), 0o700))
			}
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			adapter, err := FromReceipt(ctx, skillRoot, receipt)
			require.NoError(t, err)
			capture := &adapterCapture{done: make(chan struct{})}
			go func() {
				defer close(capture.done)
				for event := range adapter.Events() {
					capture.record(event)
				}
			}()
			closed := false
			defer func() {
				if !closed {
					cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
					defer stop()
					if err := adapter.Close(cleanup); err != nil {
						t.Logf("fixture cleanup after failure: %v", err)
					}
				}
			}()
			require.NoError(t, adapter.Start(ctx, LaunchOptions{
				Executable: executable, Args: []string{}, Cwd: filepath.Join(root, "work"),
				Env: map[string]string{"HOME": filepath.Join(root, "home"),
					"CLI_EXERCISE_TEST_FIXTURE": "bytes", "GORACE": "atexit_sleep_ms=0"},
				Columns: 80, Rows: 24,
			}))
			capture.wait(t, "READY")
			if tc.request != nil {
				require.Error(t, adapter.request(ctx, tc.request))
			} else if tc.action != nil {
				raw, err := json.Marshal(tc.action)
				require.NoError(t, err)
				require.NoError(t, adapter.Input(ctx, raw))
			} else {
				capture.mu.Lock()
				before := len(capture.events)
				capture.mu.Unlock()
				time.Sleep(150 * time.Millisecond)
				capture.mu.Lock()
				after := len(capture.events)
				capture.mu.Unlock()
				require.Equal(t, before, after, "a static screen must not emit a snapshot on every sampling tick")
			}
			if tc.want != "" {
				capture.wait(t, tc.want)
			}
			if tc.resize {
				require.Eventually(t, func() bool {
					capture.mu.Lock()
					defer capture.mu.Unlock()
					for _, event := range capture.events {
						var size struct {
							Columns int `json:"cols"`
							Rows    int `json:"rows"`
						}
						if json.Unmarshal(event.Data, &size) == nil && size.Columns == 90 && size.Rows == 30 {
							return true
						}
					}
					return false
				}, time.Second, 5*time.Millisecond, "a quiet resize must emit its new geometry before further output")
				require.NoError(t, adapter.Input(ctx, json.RawMessage(`{"type":"text","text":"?"}`)))
				capture.wait(t, "SIZE:90x30")
			}
			cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
			defer stop()
			closeErr := adapter.Close(cleanup)
			closed = true
			if tc.request != nil {
				var exit *exec.ExitError
				require.ErrorAs(t, closeErr, &exit)
				require.Equal(t, 1, exit.ExitCode())
			} else {
				require.NoError(t, closeErr)
			}
			select {
			case <-capture.done:
			case <-time.After(time.Second):
				t.Fatal("owned adapter event reader did not close")
			}
			require.NotNil(t, adapter.command.ProcessState)
			require.True(t, adapter.command.ProcessState.Exited())
			if tc.request != nil {
				capture.mu.Lock()
				text := capture.text
				capture.mu.Unlock()
				require.NotContains(t, text, "Name: M")
			}
		})
	}
}

func transportBacklogCases(t *testing.T) {
	executable, err := os.Executable()
	require.NoError(t, err)
	for _, burst := range []int{32, 65} {
		t.Run(strconv.Itoa(burst)+" events before acknowledgement", func(t *testing.T) {
			adapter := New(executable, "")
			adapter.args = []string{"transport-fixture", strconv.Itoa(burst)}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			replied := make(chan error, 1)
			failure := make(chan error, 2)
			drained := make(chan struct{})
			var frames int
			go func() {
				defer close(drained)
				for event := range adapter.Events() {
					if strings.Contains(string(event.Data), "trigger") {
						replied <- adapter.Input(ctx, json.RawMessage(`{"type":"key","key":"x"}`))
					} else if event.Kind == "data" {
						frames++
					} else if event.Err != nil {
						failure <- event.Err
					}
				}
			}()
			closed := false
			defer func() {
				if !closed {
					cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
					defer stop()
					_ = adapter.Close(cleanup)
				}
			}()
			require.NoError(t, adapter.Start(ctx, LaunchOptions{Cwd: t.TempDir(), Env: map[string]string{}}))
			select {
			case err := <-replied:
				require.NoError(t, err, "event delivery must not block the only response reader")
			case <-ctx.Done():
				t.Fatal("output backlog deadlocked input acknowledgement")
			}

			cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
			defer stop()
			closeErr := adapter.Close(cleanup)
			closed = true
			select {
			case <-drained:
			case <-cleanup.Done():
				t.Fatal("owned transport did not finish")
			}
			if burst > 64 {
				require.ErrorContains(t, closeErr, "backlog")
				select {
				case err := <-failure:
					require.ErrorContains(t, err, "backlog")
				default:
					t.Fatal("overflow must fail capture explicitly")
				}
				require.Equal(t, 64, frames, "accepted events are preserved before the failure")
			} else {
				require.NoError(t, closeErr)
				require.Equal(t, burst, frames)
				require.Empty(t, failure)
			}
			require.True(t, adapter.command.ProcessState.Exited())
		})
	}
}

func processGroupProtocolCases(t *testing.T) {
	executable, err := os.Executable()
	require.NoError(t, err)
	for _, tc := range []struct {
		name string
		mode int
	}{
		{name: "missing group", mode: -1},
		{name: "init group", mode: -2},
		{name: "negative group", mode: -3},
		{name: "adapter group is not the terminal group", mode: -4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			adapter := New(executable, "")
			adapter.args = []string{"transport-fixture", strconv.Itoa(tc.mode)}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			startErr := adapter.Start(ctx, LaunchOptions{Cwd: t.TempDir(), Env: map[string]string{}})
			cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
			defer stop()
			closeErr := adapter.Close(cleanup)
			require.ErrorContains(t, closeErr, "invalid owned process group", "start result: %v", startErr)
			require.Zero(t, adapter.processGroup.Load(), "invalid identities must never become cleanup targets")
			require.NotNil(t, adapter.command.ProcessState)
		})
	}
}

func snapshotCases(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		change                    func(*tuitest.State, *[]tuitest.Cell)
		text, content, foreground string
		bad                       bool
	}{
		{name: "native profile palette", foreground: "#000080"},
		{name: "observed palette override", foreground: "#123456", change: func(state *tuitest.State, _ *[]tuitest.Cell) {
			state.Colors.Palette = map[uint8]string{4: "#123456"}
		}},
		{name: "extended indexed color", foreground: "#ff0000", change: func(_ *tuitest.State, cells *[]tuitest.Cell) {
			(*cells)[0].FG = "196"
		}},
		{name: "native default color", foreground: "#e6edf3", change: func(_ *tuitest.State, cells *[]tuitest.Cell) {
			(*cells)[0].FG = "default"
		}},
		{name: "wide cell continuation", text: "界C", content: "界C", change: func(_ *tuitest.State, cells *[]tuitest.Cell) {
			(*cells)[0].Char, (*cells)[1].Char = "界", ""
		}},
		{name: "hidden content", text: "  C", content: "ABC", change: func(_ *tuitest.State, cells *[]tuitest.Cell) {
			(*cells)[0].Invisible, (*cells)[1].Invisible = true, true
		}},
		{name: "incomplete grid", bad: true, change: func(_ *tuitest.State, cells *[]tuitest.Cell) {
			*cells = (*cells)[:2]
		}},
		{name: "invalid coordinates", bad: true, change: func(_ *tuitest.State, cells *[]tuitest.Cell) {
			(*cells)[0].X = 1
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := tuitest.State{Cols: 3, Rows: 1, Cursor: tuitest.Cursor{Shape: "bar", Visible: true},
				Colors: tuitest.TerminalColors{Foreground: "#e6edf3", Background: "#0d1117"},
				Modes:  map[string]bool{"alternate_screen": true}, MouseMode: "click"}
			cells := []tuitest.Cell{
				{X: 0, Char: "A", FG: "4", BG: "default"},
				{X: 1, Char: "B", FG: "default", BG: "default"},
				{X: 2, Char: "C", FG: "default", BG: "default"},
			}
			if tc.change != nil {
				tc.change(&state, &cells)
			}
			data, err := terminalData(state, cells)
			if tc.bad {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			text, err := data.VisibleText()
			require.NoError(t, err)
			content, err := data.ContentText()
			require.NoError(t, err)
			if tc.content == "" {
				tc.text, tc.content = "ABC", "ABC"
			}
			require.Equal(t, tc.text, text)
			require.Equal(t, tc.content, content)
			if tc.foreground != "" {
				require.Equal(t, tc.foreground, data.Lines[0].Spans[0].FG)
			}
			width := 0
			for _, span := range data.Lines[0].Spans {
				width += *span.Width
			}
			require.Equal(t, 3, width)
			require.True(t, data.AlternateScreen)
			require.Equal(t, "click", data.MouseMode)
		})
	}
}

func receiptCases(t *testing.T) {
	if !cliutil.ManagedProcesses() {
		_, err := FromReceipt(context.Background(), "", "")
		require.ErrorContains(t, err, "owned terminal process cleanup is not implemented")
		t.Skip("receipt validation requires owned process-group support")
	}
	for _, name := range []string{"ready", "old receipt", "changed helper", "changed native engine", "missing native engine", "changed manifests"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			require.NoError(t, os.Mkdir(filepath.Join(root, "tool"), 0o700))
			for _, path := range []string{"tool/go.mod", "tool/go.sum", "helper", "engine"} {
				require.NoError(t, os.WriteFile(filepath.Join(root, path), []byte("fixture"), 0o600))
			}
			manifest, err := cliutil.ManifestHash(root)
			require.NoError(t, err)
			hash, err := cliutil.SHA256File(filepath.Join(root, "helper"))
			require.NoError(t, err)
			receipt := recording.Receipt{SchemaVersion: 2, Status: "ready", Manifest: manifest,
				Tools: recording.Tools{
					TUITest:       &recording.Executable{Path: filepath.Join(root, "helper"), Version: Version, SHA256: hash},
					NativeLibrary: &recording.NativeLibrary{Path: filepath.Join(root, "engine"), SHA256: hash},
				}}
			switch name {
			case "old receipt":
				receipt.SchemaVersion = 1
			case "changed helper":
				require.NoError(t, os.WriteFile(filepath.Join(root, "helper"), []byte("changed"), 0o600))
			case "changed native engine":
				require.NoError(t, os.WriteFile(filepath.Join(root, "engine"), []byte("changed"), 0o600))
			case "missing native engine":
				receipt.Tools.NativeLibrary = nil
			case "changed manifests":
				require.NoError(t, os.WriteFile(filepath.Join(root, "tool/go.sum"), []byte("changed"), 0o600))
			}
			path := filepath.Join(root, "receipt.json")
			require.NoError(t, cliutil.WriteJSON(path, receipt))
			_, err = FromReceipt(context.Background(), root, path)
			if name == "ready" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestRun(t *testing.T) {
	t.Run("semantic snapshot normalization", snapshotCases)
	t.Run("selected engine identity", receiptCases)
	t.Run("transport backpressure", transportBacklogCases)
	t.Run("owned process group metadata", processGroupProtocolCases)
	t.Run("native mechanical adapter", nativeAdapterCases)
	t.Run("native process cleanup", nativeCleanupCases)
	t.Run("native output buffering", nativeOutputBudgetCases)
}
