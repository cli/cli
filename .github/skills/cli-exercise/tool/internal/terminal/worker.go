package terminal

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/cli/cli/v2/cli-exercise/internal/cliutil"
	tuitest "github.com/microsoft/tui-test/bindings/go"
)

// Version is the tui-test Go module version compiled into this helper.
const Version = "v0.1.2"

const workerOutputLimit = 64 << 20

type workerRequest struct {
	ID     string          `json:"id"`
	Op     string          `json:"op"`
	Launch LaunchOptions   `json:"launch"`
	Action json.RawMessage `json:"action"`
}

type queuedOutput struct {
	data []byte
	done chan struct{}
}

type worker struct {
	client    *tuitest.Client
	pid       int
	output    chan queuedOutput
	failure   chan error
	pending   atomic.Int64
	failed    atomic.Bool
	stopping  atomic.Bool
	exited    atomic.Bool
	sampleMu  sync.Mutex
	last      []byte
	stop      chan struct{}
	sampled   chan struct{}
	operation sync.WaitGroup
}

func (worker *worker) fail(err error) {
	worker.failed.Store(true)
	select {
	case worker.failure <- err:
	default:
	}
}

func (worker *worker) send(value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	limit := int64(workerOutputLimit)
	if message, ok := value.(adapterMessage); ok && message.Type == "data" {
		limit -= 4096
		if len(worker.output) >= 1024 {
			return fmt.Errorf("terminal worker output backlog exceeded its bound")
		}
	}
	if worker.pending.Add(int64(len(data))) > limit {
		worker.pending.Add(-int64(len(data)))
		return fmt.Errorf("terminal worker output backlog exceeded its bound")
	}
	select {
	case worker.output <- queuedOutput{data: data}:
		return nil
	default:
		worker.pending.Add(-int64(len(data)))
		return fmt.Errorf("terminal worker output backlog exceeded its bound")
	}
}

func (worker *worker) write(output io.Writer) {
	for message := range worker.output {
		if message.done != nil {
			close(message.done)
			return
		}
		if _, err := output.Write(message.data); err != nil {
			worker.fail(fmt.Errorf("terminal worker output failed"))
			return
		}
		worker.pending.Add(-int64(len(message.data)))
	}
}

func (worker *worker) sample(force bool) error {
	worker.sampleMu.Lock()
	defer worker.sampleMu.Unlock()
	if worker.stopping.Load() || worker.exited.Load() {
		return nil
	}
	before, err := worker.client.State()
	if err != nil {
		return err
	}
	cells, err := worker.client.Cells(0, 0, before.Cols, before.Rows)
	if err != nil {
		return err
	}
	after, err := worker.client.State()
	if err != nil {
		return err
	}
	// These are sampled semantic observations, not an atomic PTY event feed.
	// Do not combine cells with geometry or cursor state from a changed screen.
	if !reflect.DeepEqual(before, after) {
		return nil
	}
	data, err := terminalData(after, cells)
	if err != nil {
		return err
	}
	metadata := map[string]string{}
	if after.Title != nil {
		metadata["title"] = *after.Title
	}
	if after.Cwd != nil {
		metadata["cwd"] = *after.Cwd
	}
	message := adapterMessage{Type: "data", Private: metadata}
	message.Data, err = json.Marshal(data)
	if err != nil {
		return err
	}
	fingerprint, err := json.Marshal(message)
	if err != nil {
		return err
	}
	if force || after.Exited != nil || !slices.Equal(worker.last, fingerprint) {
		if err := worker.send(message); err != nil {
			return err
		}
		worker.last = fingerprint
	}
	if after.Exited != nil {
		exit := adapterMessage{Type: "exit"}
		if after.ExitSignal != nil {
			signal, err := cliutil.ExitSignal(*after.ExitSignal)
			if err != nil {
				return err
			}
			exit.Signal = &signal
		} else {
			code := int(*after.Exited)
			exit.ExitCode = &code
		}
		if err := worker.send(exit); err != nil {
			return err
		}
		worker.exited.Store(true)
	}
	return nil
}

func (worker *worker) open(launch LaunchOptions) error {
	if worker.client != nil || launch.Columns < 1 || launch.Columns > 1000 || launch.Rows < 1 || launch.Rows > 1000 {
		return fmt.Errorf("invalid terminal launch")
	}
	fps := launch.FPS
	if fps == 0 {
		fps = 30
	}
	if fps < 1 || fps > 60 {
		return fmt.Errorf("invalid terminal sampling cadence")
	}
	client, err := tuitest.Ephemeral("cli-exercise", tuitest.ClientOptions{
		Backend:            tuitest.Alacritty,
		Recording:          &tuitest.AutomaticRecording{Mode: tuitest.RecordingDisabled},
		Trace:              &tuitest.TraceOptions{Mode: tuitest.TraceOff},
		Artifacts:          &tuitest.ArtifactOptions{Dir: launch.Cwd, OnFailure: tuitest.ArtifactNone},
		ScreenHistoryLimit: new(uint16(0)),
	})
	if err != nil {
		return err
	}
	worker.client = client
	if err := os.Unsetenv("TUI_TEST_NATIVE_LIBRARY"); err != nil {
		return err
	}
	opened, err := client.Run(launch.Executable, launch.Args, tuitest.SpawnOptions{
		Cwd: launch.Cwd, Env: launch.Env, Cols: new(uint16(launch.Columns)), Rows: new(uint16(launch.Rows)),
		WaitReady: new(false),
		Profile: &tuitest.Profile{Scrollback: new(uint32(0)),
			Colors: terminalColors(launch)},
	})
	if err != nil {
		return err
	}
	if opened.ShellPID == nil || *opened.ShellPID <= 1 || int(*opened.ShellPID) == os.Getpid() {
		return fmt.Errorf("tui-test did not report an owned terminal process")
	}
	worker.pid = int(*opened.ShellPID)
	if err := worker.send(adapterMessage{Type: "process_group", PID: &worker.pid}); err != nil {
		return err
	}
	worker.sampled = make(chan struct{})
	go func() {
		defer close(worker.sampled)
		ticker := time.NewTicker(time.Second / time.Duration(fps))
		defer ticker.Stop()
		for {
			if err := worker.sample(false); err != nil {
				if !worker.stopping.Load() {
					worker.fail(err)
				}
				return
			}
			select {
			case <-worker.stop:
				return
			case <-ticker.C:
			}
		}
	}()
	return nil
}

func (worker *worker) input(raw json.RawMessage) error {
	if worker.client == nil || worker.stopping.Load() || worker.exited.Load() {
		return fmt.Errorf("terminal is unavailable")
	}
	var action struct {
		Type          string
		Text          *string
		Key           json.RawMessage
		Columns, Rows uint16
		X, Y          uint16
	}
	if err := json.Unmarshal(raw, &action); err != nil {
		return err
	}
	switch action.Type {
	case "text":
		if action.Text == nil {
			return fmt.Errorf("text input is missing")
		}
		return worker.client.Write(*action.Text)
	case "key":
		var key string
		if err := json.Unmarshal(action.Key, &key); err == nil {
			if key == "linefeed" {
				return worker.client.Write("\n")
			}
			return worker.client.Press(key)
		}
		var keys []string
		if err := json.Unmarshal(action.Key, &keys); err != nil || len(keys) == 0 {
			return fmt.Errorf("key input is missing")
		}
		return worker.client.Press(strings.Join(keys, "+"))
	case "resize":
		if action.Columns < 1 || action.Columns > 1000 || action.Rows < 1 || action.Rows > 1000 {
			return fmt.Errorf("invalid terminal geometry")
		}
		if err := worker.client.Resize(action.Columns, action.Rows); err != nil {
			return err
		}
		return worker.sample(true)
	case "click":
		return worker.client.Mouse.Click(tuitest.MouseClickOptions{
			X: &action.X, Y: &action.Y, Clicks: new(uint32(1)),
		})
	default:
		return fmt.Errorf("unsupported terminal input")
	}
}

func (worker *worker) close() error {
	worker.stopping.Store(true)
	close(worker.stop)
	if worker.client == nil {
		worker.operation.Wait()
		return nil
	}
	var groupErr error
	if worker.pid != 0 {
		ctx, cancel := context.WithTimeout(context.Background(), 3500*time.Millisecond)
		groupErr = cliutil.KillProcessGroup(ctx, worker.pid)
		cancel()
	}
	interruptErr := worker.client.Interrupt()
	worker.operation.Wait()
	if worker.sampled != nil {
		<-worker.sampled
	}
	closeErr := worker.client.Close()
	if err := errors.Join(groupErr, interruptErr, closeErr); err != nil {
		return err
	}
	pid := 0
	return worker.send(adapterMessage{Type: "process_group", PID: &pid})
}

// WorkerMain hosts the native engine without inheriting the caller's account or configuration.
func WorkerMain(ctx context.Context, args []string, streams cliutil.Streams) int {
	if len(args) != 0 || os.Getenv("CLI_EXERCISE_TERMINAL_WORKER") != "approved" || !cliutil.ManagedProcesses() {
		if err := cliutil.Error(streams.ErrOut, "terminal_worker_failed", "The terminal worker requires its isolated Go owner."); err != nil {
			return 2
		}
		return 2
	}
	if err := os.Unsetenv("CLI_EXERCISE_TERMINAL_WORKER"); err != nil {
		if writeErr := cliutil.Error(streams.ErrOut, "terminal_worker_failed", "The terminal worker could not isolate its environment."); writeErr != nil {
			return 2
		}
		return 2
	}
	// Broken stdout must reach the error path so owned targets are still reaped.
	sigpipe := make(chan os.Signal, 1)
	signal.Notify(sigpipe, syscall.SIGPIPE)
	defer signal.Stop(sigpipe)
	worker := &worker{output: make(chan queuedOutput, 1028), failure: make(chan error, 1), stop: make(chan struct{})}
	go worker.write(streams.Out)
	requests := make(chan workerRequest)
	go func() {
		defer close(requests)
		scanner := bufio.NewScanner(streams.In)
		scanner.Buffer(make([]byte, 4096), 1<<20)
		for scanner.Scan() {
			var request workerRequest
			if err := json.Unmarshal(scanner.Bytes(), &request); err != nil || request.ID == "" {
				worker.fail(fmt.Errorf("invalid terminal worker request"))
				return
			}
			select {
			case requests <- request:
			case <-worker.stop:
				return
			}
		}
		if err := scanner.Err(); err != nil {
			worker.fail(fmt.Errorf("terminal worker request stream failed"))
		}
	}()
	failed := false
	respond := func(id string, err error) {
		if err != nil {
			worker.fail(err)
		}
		if sendErr := worker.send(adapterMessage{Type: "response", ID: id, OK: err == nil}); sendErr != nil {
			worker.fail(sendErr)
		}
	}
	operations := make(chan workerRequest, 1)
	worker.operation.Go(func() {
		for {
			select {
			case <-worker.stop:
				return
			case request := <-operations:
				if worker.stopping.Load() {
					return
				}
				respond(request.ID, worker.input(request.Action))
			}
		}
	})
	closeID := ""
loop:
	for {
		select {
		case <-ctx.Done():
			failed = true
			break loop
		case <-worker.failure:
			failed = true
			break loop
		case request, open := <-requests:
			if !open {
				break loop
			}
			switch request.Op {
			case "open":
				respond(request.ID, worker.open(request.Launch))
			case "input":
				if worker.client == nil {
					respond(request.ID, fmt.Errorf("terminal input is unavailable"))
					continue
				}
				select {
				case operations <- request:
				case <-worker.failure:
					failed = true
					break loop
				case <-ctx.Done():
					failed = true
					break loop
				}
			case "close":
				closeID = request.ID
				break loop
			default:
				respond(request.ID, fmt.Errorf("unsupported terminal worker operation"))
			}
		}
	}
	closeErr := worker.close()
	if closeErr != nil {
		failed = true
	}
	if closeID != "" {
		respond(closeID, closeErr)
	}
	failed = failed || worker.failed.Load()
	if failed {
		if err := worker.send(adapterMessage{Type: "error"}); err != nil {
			if _, writeErr := io.WriteString(streams.ErrOut, "The terminal worker could not report capture failure.\n"); writeErr != nil {
				return 2
			}
		}
	}
	flushed := make(chan struct{})
	select {
	case worker.output <- queuedOutput{done: flushed}:
		select {
		case <-flushed:
		case <-time.After(3500 * time.Millisecond):
			if err := cliutil.Error(streams.ErrOut, "terminal_worker_failed", "The terminal worker output did not drain before its deadline."); err != nil {
				return 2
			}
			return 2
		}
	default:
		if err := cliutil.Error(streams.ErrOut, "terminal_worker_failed", "The terminal worker output queue remained full."); err != nil {
			return 2
		}
		return 2
	}
	if failed {
		return 1
	}
	return 0
}
