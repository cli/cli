package engine

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/cli/cli/v2/cli-exercise/internal/cliutil"
	"github.com/cli/cli/v2/cli-exercise/internal/recording"
	"github.com/cli/cli/v2/cli-exercise/internal/terminal"
)

type pendingRecord struct {
	file string
	data []byte
	view document
}

// Runtime owns one immutable invocation, its policy, and its recorded evidence.
type Runtime struct {
	contract                                               *runContract
	terminal                                               terminal.Session
	runContext                                             context.Context
	cancelRun                                              context.CancelFunc
	privacy                                                privacyGuard
	mu                                                     sync.Mutex
	opMu                                                   sync.Mutex
	finishMu                                               sync.Mutex
	done                                                   chan struct{}
	files                                                  map[string]*os.File
	origin, lastAction, lastActivity                       time.Time
	startedAt                                              time.Time
	active, exited, alternate, inputPending, outputPending bool
	exitCode, exitSignal                                   *int
	revision, steps, actions, inputAttempts                int
	data                                                   *recording.TerminalData
	dataJSON                                               json.RawMessage
	lastSafe                                               document
	fingerprint, outputWindow, inputWindow, lastContent    string
	metadata, metadataWindows                              map[string]string
	pending                                                []pendingRecord
	savedBytes, pendingBytes                               int
	captureError, actionError                              *fault
	result                                                 json.RawMessage
	finishError                                            error
	controllers                                            map[string]map[string]int
}

// New validates and stages an invocation without launching its executable.
func New(options Options) (*Runtime, error) {
	if options.Terminal == nil {
		return nil, problem("invalid_contract", "A mechanical terminal adapter is required.")
	}
	contract, err := parseContract(options)
	if err != nil {
		return nil, err
	}
	if err := contract.prepare(options); err != nil {
		return nil, err
	}
	capture, err := cliutil.ConfinedDirectory(contract.workspace, "capture")
	if err != nil {
		return nil, err
	}
	if _, err := cliutil.ConfinedDirectory(contract.workspace, "capture/controllers"); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(capture, "contract.json"), contract.bytes, 0o400); err != nil {
		return nil, err
	}
	now := time.Now()
	runtime := &Runtime{
		contract: contract, terminal: options.Terminal, done: make(chan struct{}), files: map[string]*os.File{},
		origin: now, lastAction: now, lastActivity: now, controllers: map[string]map[string]int{},
		metadata: map[string]string{}, metadataWindows: map[string]string{},
		savedBytes: len(contract.bytes),
		privacy: privacyGuard{secrets: slices.Clone(contract.secrets), paths: slices.Clone(options.OperatorPaths),
			allowed: []string{contract.workspace, contract.stateDirectory, str(contract.command["executable"])}},
	}
	args, _ := stringList(contract.command["args"])
	for _, arg := range args {
		if filepath.IsAbs(arg) {
			runtime.privacy.allowed = append(runtime.privacy.allowed, arg)
		}
	}
	for _, name := range []string{"states", "events"} {
		file, err := os.OpenFile(filepath.Join(capture, name+".jsonl"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			for _, opened := range runtime.files {
				err = errors.Join(err, opened.Close())
			}
			return nil, err
		}
		runtime.files[name] = file
	}
	return runtime, nil
}

// Workspace returns the canonical private run directory.
func (runtime *Runtime) Workspace() string { return runtime.contract.workspace }

// CaseID preserves the caller's case identity.
func (runtime *Runtime) CaseID() string { return runtime.contract.id }

// ContractSHA256 identifies the immutable source bytes.
func (runtime *Runtime) ContractSHA256() string { return runtime.contract.hash }

// Done closes only after result persistence and owned terminal cleanup.
func (runtime *Runtime) Done() <-chan struct{} { return runtime.done }

// Result returns a copy of the finished result, when available.
func (runtime *Runtime) Result() (json.RawMessage, bool) {
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	return slices.Clone(runtime.result), runtime.result != nil
}

func (runtime *Runtime) stamp() float64       { return time.Since(runtime.origin).Seconds() }
func (runtime *Runtime) privacyPending() bool { return runtime.inputPending || runtime.outputPending }

func (runtime *Runtime) writeLocked(record pendingRecord, final bool) error {
	if !final && runtime.savedBytes+len(record.data) > 64<<20 {
		return problem("capture_limit", "The bounded capture evidence limit was reached.")
	}
	if _, err := runtime.files[record.file].Write(record.data); err != nil {
		return err
	}
	runtime.savedBytes += len(record.data)
	if record.view != nil {
		runtime.lastSafe = record.view
	}
	return nil
}

func (runtime *Runtime) recordLocked(file string, value any, view document, deferRecord, final bool) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	record := pendingRecord{file: file, data: append(data, '\n'), view: view}
	if deferRecord {
		if runtime.savedBytes+runtime.pendingBytes+len(record.data) > 64<<20 {
			return problem("capture_limit", "The bounded pending evidence limit was reached.")
		}
		runtime.pending = append(runtime.pending, record)
		runtime.pendingBytes += len(record.data)
		return nil
	}
	return runtime.writeLocked(record, final)
}

func (runtime *Runtime) eventLocked(kind, mode string, fields document) error {
	value := document{"t": runtime.stamp(), "type": kind, "mode": mode}
	maps.Copy(value, fields)
	return runtime.recordLocked("events", value, nil, runtime.privacyPending() && kind != "finished", kind == "finished")
}

func (runtime *Runtime) flushLocked() error {
	for _, record := range runtime.pending {
		if err := runtime.writeLocked(record, false); err != nil {
			return err
		}
	}
	runtime.pending, runtime.pendingBytes = nil, 0
	runtime.outputPending, runtime.inputPending = false, false
	return nil
}

func (runtime *Runtime) observationLocked() (document, error) {
	if runtime.data == nil {
		return nil, nil
	}
	text, err := runtime.data.VisibleText()
	if err != nil {
		return nil, err
	}
	rows, columns := runtime.data.Rows, runtime.data.Columns
	cursor := runtime.data.Cursor
	if len(cursor) != 2 {
		return nil, problem("capture_failed", "Terminal cursor must contain real cell coordinates.")
	}
	column, row := cursor[0], cursor[1]
	menu := menuObservation(text, columns)
	click := slices.Contains([]string{"click", "drag", "motion"}, runtime.data.MouseMode)
	return document{
		"t": runtime.stamp(), "revision": runtime.revision, "text": text, "columns": columns, "rows": rows,
		"cursor":          document{"column": column, "row": row, "visible": runtime.data.CursorVisible, "style": runtime.data.CursorStyle},
		"alternateScreen": runtime.alternate, "question": menu["question"], "selected": menu["selected"], "menu": menu,
		"capabilities": document{"text": true, "key": true, "resize": true, "click": click,
			"select": menu["supported"] == true && menu["kind"] == "line-select",
			"toggle": menu["supported"] == true && menu["kind"] == "line-checkbox"},
		"exited": runtime.exited, "exitCode": runtime.exitCode,
	}, nil
}

func observationDelta(previous, current string) string {
	index := 0
	for index < min(len(previous), len(current)) && previous[index] == current[index] {
		index++
	}
	for index < len(current) && !utf8.RuneStart(current[index]) {
		index--
	}
	return current[index:]
}

func (runtime *Runtime) captureLocked(data *recording.TerminalData, original json.RawMessage, metadata map[string]string) error {
	content, err := data.ContentText()
	if err != nil {
		return err
	}
	runtime.outputWindow += observationDelta(runtime.lastContent, content)
	runtime.lastContent = content
	var source any
	if err := json.Unmarshal(original, &source); err != nil {
		return err
	}
	if err := runtime.privacy.check([]any{source, content, runtime.outputWindow}, true); err != nil {
		return err
	}
	runtime.outputPending = runtime.privacy.pending(runtime.outputWindow)
	for key, value := range metadata {
		runtime.metadataWindows[key] += observationDelta(runtime.metadata[key], value)
		runtime.metadata[key] = value
		if err := runtime.privacy.check([]any{value, runtime.metadataWindows[key]}, true); err != nil {
			return err
		}
	}
	for _, value := range runtime.metadataWindows {
		runtime.outputPending = runtime.outputPending || runtime.privacy.pending(value)
	}
	runtime.data = data
	runtime.dataJSON = slices.Clone(original)
	runtime.alternate = data.AlternateScreen
	if runtime.fingerprint != "" && runtime.fingerprint != string(original) {
		runtime.revision++
	}
	runtime.fingerprint = string(original)
	view, err := runtime.observationLocked()
	if err != nil {
		return err
	}
	if err := runtime.recordLocked("states", document{"t": runtime.stamp(), "revision": runtime.revision,
		"alternateScreen": runtime.alternate, "data": original}, view, true, false); err != nil {
		return err
	}
	if !runtime.privacyPending() {
		if err := runtime.flushLocked(); err != nil {
			return err
		}
	}
	retained := 4096
	for _, secret := range runtime.contract.secrets {
		retained = max(retained, 2*len(secret))
	}
	if len(runtime.outputWindow) > retained {
		runtime.outputWindow = runtime.outputWindow[len(runtime.outputWindow)-retained:]
	}
	for key, value := range runtime.metadataWindows {
		if len(value) > retained {
			runtime.metadataWindows[key] = value[len(value)-retained:]
		}
	}
	runtime.lastActivity = time.Now()
	return nil
}

// Start launches the selected target and begins ordered capture and budget checks.
func (runtime *Runtime) Start(ctx context.Context) error {
	if err := runtime.contract.verifyExecutable(); err != nil {
		return err
	}
	runtime.mu.Lock()
	runtime.active = true
	runtime.runContext, runtime.cancelRun = context.WithCancel(ctx)
	runContext := runtime.runContext
	runtime.origin, runtime.lastAction, runtime.lastActivity = time.Now(), time.Now(), time.Now()
	runtime.startedAt = runtime.origin
	runtime.mu.Unlock()
	go runtime.consume(runContext)
	args, _ := stringList(runtime.contract.command["args"])
	columns, _ := integer(runtime.contract.terminal["columns"])
	rows, _ := integer(runtime.contract.terminal["rows"])
	fps, _ := integer(runtime.contract.terminal["fps"])
	err := runtime.terminal.Start(runContext, terminal.LaunchOptions{Executable: str(runtime.contract.command["executable"]),
		Args: args, Cwd: runtime.contract.cwd, Env: runtime.contract.env, Columns: columns, Rows: rows, FPS: fps,
		Foreground: str(runtime.contract.terminal["foreground"]), Background: str(runtime.contract.terminal["background"])})
	if err != nil {
		runtime.fail(err)
		return err
	}
	runtime.mu.Lock()
	err = runtime.eventLocked("started", "host", document{"caseId": runtime.CaseID(), "contractSha256": runtime.ContractSHA256()})
	runtime.mu.Unlock()
	if err != nil {
		runtime.fail(err)
		return err
	}
	go runtime.watch(ctx)
	return nil
}

func (runtime *Runtime) consume(ctx context.Context) {
	for event := range runtime.terminal.Events() {
		runtime.mu.Lock()
		if !runtime.active {
			runtime.mu.Unlock()
			continue
		}
		var err error
		switch event.Kind {
		case "data":
			var data recording.TerminalData
			err = json.Unmarshal(event.Data, &data)
			if err == nil {
				err = runtime.captureLocked(&data, event.Data, event.Private)
			}
		case "exit":
			runtime.exited = true
			runtime.exitCode, runtime.exitSignal = event.ExitCode, event.Signal
			if event.Signal != nil && *event.Signal != 0 {
				runtime.exitCode = nil
			} else {
				runtime.exitSignal = nil
			}
			go func() {
				time.Sleep(30 * time.Millisecond)
				_, _ = runtime.Finish(context.Background(), "target_exit", false)
			}()
		default:
			err = event.Err
			if err == nil {
				err = problem("capture_failed", "The mechanical terminal adapter failed.")
			}
		}
		runtime.mu.Unlock()
		if err != nil {
			runtime.fail(err)
			continue
		}
	}
}

func (runtime *Runtime) watch(ctx context.Context) {
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-runtime.done:
			return
		case <-ctx.Done():
			_, _ = runtime.Finish(context.Background(), "signal", true)
			return
		case <-ticker.C:
			runtime.mu.Lock()
			reason := ""
			if runtime.active && runtime.stamp() >= runtime.contract.duration {
				reason = "duration_limit"
			} else if runtime.active && time.Since(runtime.lastActivity).Seconds() >= runtime.contract.idle {
				reason = "idle_limit"
			}
			runtime.mu.Unlock()
			if reason != "" {
				_, _ = runtime.Finish(context.Background(), reason, true)
				return
			}
		}
	}
}

func (runtime *Runtime) fail(err error) {
	runtime.mu.Lock()
	if runtime.captureError == nil {
		runtime.captureError = safeFault(err)
	}
	runtime.active = false
	runtime.pending, runtime.pendingBytes = nil, 0
	runtime.mu.Unlock()
	go func() { _, _ = runtime.Finish(context.Background(), "capture_failure", true) }()
}

// Finish stops only the owned terminal, then persists the actual case and capture outcomes.
func (runtime *Runtime) Finish(ctx context.Context, reason string, interrupted bool) (json.RawMessage, error) {
	runtime.finishMu.Lock()
	defer runtime.finishMu.Unlock()
	runtime.mu.Lock()
	if runtime.result != nil {
		result, err := slices.Clone(runtime.result), runtime.finishError
		runtime.mu.Unlock()
		return result, err
	}
	runtime.active = false
	cancel := runtime.cancelRun
	runtime.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	runtime.opMu.Lock()
	defer runtime.opMu.Unlock()
	runtime.mu.Lock()
	saved, err := os.ReadFile(filepath.Join(runtime.Workspace(), "contract.json"))
	if err != nil || string(saved) != string(runtime.contract.bytes) {
		runtime.captureError = &fault{Code: "contract_modified", Message: "The immutable contract no longer matches its saved bytes."}
	}
	if runtime.captureError == nil {
		if runtime.data != nil {
			err = runtime.captureLocked(runtime.data, runtime.dataJSON, nil)
		}
		if err == nil {
			err = runtime.flushLocked()
		}
		if err != nil {
			runtime.captureError = safeFault(err)
		}
	}
	duration := runtime.stamp()
	runtime.mu.Unlock()
	cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	closeErr := runtime.terminal.Close(cleanup)
	cancel()
	finishedAt := time.Now()
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if closeErr != nil {
		runtime.captureError = &fault{Code: "cleanup_failed", Message: "The owned terminal did not close cleanly."}
	}
	if runtime.captureError == nil && (interrupted || runtime.exitCode == nil || runtime.exitSignal != nil) {
		runtime.captureError = &fault{Code: "incomplete_exit", Message: "Capture ended without a fully captured normal exit."}
	}
	status := "complete"
	if runtime.captureError != nil {
		status = "failed"
	}
	outcome := evaluate(runtime.contract, runtime.lastSafe, runtime.exitCode, status == "complete", interrupted, runtime.steps)
	value := document{
		"schemaVersion": 2, "caseId": runtime.CaseID(), "command": runtime.contract.command,
		"captureMode": "semantic-snapshots", "samplingFPS": runtime.contract.terminal["fps"],
		"terminalBackend": "tui-test", "terminalBindingVersion": terminal.Version,
		"contractSha256": runtime.ContractSHA256(), "originalContract": "capture/contract.json",
		"finishedAt":      finishedAt.UTC().Format(time.RFC3339Nano),
		"durationSeconds": duration, "exitCode": runtime.exitCode, "exitSignal": runtime.exitSignal,
		"captureStatus": status, "caseStatus": outcome["caseStatus"], "expectations": outcome["expectations"],
		"stepsCompleted": runtime.steps, "expectedSteps": len(runtime.contract.steps), "actionsCompleted": runtime.actions,
		"stopReason": reason, "interrupted": interrupted, "captureError": runtime.captureError,
		"actionError": runtime.actionError, "cleanupError": closeErr != nil,
		"cleanupDurationSeconds": runtime.stamp() - duration, "finalObservation": runtime.lastSafe,
	}
	if !runtime.startedAt.IsZero() {
		value["startedAt"] = runtime.startedAt.UTC().Format(time.RFC3339Nano)
	}
	recordErr := runtime.eventLocked("finished", "host", document{"stopReason": reason, "captureStatus": status, "caseStatus": outcome["caseStatus"]})
	runtime.result, err = json.Marshal(value)
	if err == nil {
		err = cliutil.WriteJSON(filepath.Join(runtime.Workspace(), "result.json"), value)
	}
	for _, file := range runtime.files {
		err = errors.Join(err, file.Close())
	}
	runtime.finishError = errors.Join(err, recordErr)
	close(runtime.done)
	return slices.Clone(runtime.result), runtime.finishError
}
