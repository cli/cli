package terminal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/term"

	"github.com/cli/cli/v2/cli-exercise/internal/cliutil"
)

func TestMain(tests *testing.M) {
	var err error
	if len(os.Args) == 2 && os.Args[1] == "terminal-worker" {
		os.Exit(WorkerMain(context.Background(), nil, cliutil.Streams{In: os.Stdin, Out: os.Stdout, ErrOut: os.Stderr}))
	} else if len(os.Args) == 3 && os.Args[1] == "transport-fixture" {
		var burst int
		burst, err = strconv.Atoi(os.Args[2])
		if err == nil {
			err = transportFixture(burst)
		}
	} else if os.Getenv("CLI_EXERCISE_TEST_FIXTURE") == "bytes" {
		err = rawFixture()
	} else if mode := os.Getenv("CLI_EXERCISE_TEST_FIXTURE"); mode == "descendants" || mode == "descendant-child" {
		err = descendantFixture(mode)
	} else if os.Getenv("CLI_EXERCISE_TEST_FIXTURE") == "output-grid" {
		err = outputGridFixture()
	} else {
		os.Exit(tests.Run())
	}
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

func transportFixture(burst int) error {
	decoder, encoder := json.NewDecoder(os.Stdin), json.NewEncoder(os.Stdout)
	data := func(text string) error {
		return encoder.Encode(map[string]any{"type": "data", "data": map[string]any{
			"cols": 80, "rows": 24, "cursor": []int{0, 0}, "cursorVisible": true, "cursorStyle": "block",
			"lines": []any{map[string]any{"spans": []any{map[string]any{"text": text, "width": len(text), "flags": 0}}}},
		}})
	}
	for {
		var request struct{ ID, Op string }
		if err := decoder.Decode(&request); err != nil {
			return err
		}
		if request.Op == "open" && burst < 0 {
			message := map[string]any{"type": "process_group"}
			switch burst {
			case -2:
				message["pid"] = 1
			case -3:
				message["pid"] = -1
			case -4:
				message["pid"] = os.Getpid()
			}
			if err := encoder.Encode(message); err != nil {
				return err
			}
		}
		if request.Op == "input" {
			for index := range burst {
				if err := data(fmt.Sprintf("frame-%d", index)); err != nil {
					return err
				}
			}
		}
		if err := encoder.Encode(map[string]any{"type": "response", "id": request.ID, "ok": true}); err != nil {
			return err
		}
		if request.Op == "close" {
			return nil
		}
		if request.Op == "open" {
			if err := data("trigger"); err != nil {
				return err
			}
		}
	}
}

func rawFixture() (err error) {
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	if os.Getenv("HOME") != filepath.Join(filepath.Dir(cwd), "home") ||
		os.Getenv("GH_TOKEN") != "" || os.Getenv("GITHUB_TOKEN") != "" ||
		os.Getenv("TUI_TEST_NATIVE_LIBRARY") != "" ||
		!term.IsTerminal(int(os.Stdin.Fd())) {
		return fmt.Errorf("synthetic Go fixture requires its isolated owned terminal")
	}
	saved, err := term.MakeRaw(int(os.Stdin.Fd()))
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, term.Restore(int(os.Stdin.Fd()), saved)) }()
	if _, err := io.WriteString(os.Stdout, "\x1b[?1000h\x1b[?1006hREADY\r\nName: \r\nSelected: Red\r\n"); err != nil {
		return err
	}
	name := ""
	var pending string
	for {
		var data [256]byte
		count, err := os.Stdin.Read(data[:])
		if err != nil {
			return err
		}
		pending += string(data[:count])
		if len(pending) > 65536 {
			return fmt.Errorf("synthetic input exceeded its bound")
		}
		for len(pending) != 0 {
			value := pending[0]
			if value == '\x1b' {
				if len(pending) < 3 {
					break
				}
				if strings.HasPrefix(pending, "\x1b[<") {
					end := strings.IndexAny(pending, "Mm")
					if end < 0 {
						break
					}
					pending = pending[end+1:]
					if _, err := io.WriteString(os.Stdout, "Clicked\r\n"); err != nil {
						return err
					}
					continue
				}
				if pending[2] == 'B' {
					if _, err := io.WriteString(os.Stdout, "Selected: Blue\r\n"); err != nil {
						return err
					}
				}
				pending = pending[3:]
				continue
			}
			pending = pending[1:]
			message := ""
			switch value {
			case '\x03':
				message = "Cancelled"
			case '\r', '\n':
				message = "Submitted"
			case '\t':
				message = "Focus: choice"
			default:
				if value >= 'a' && value <= 'z' || value >= 'A' && value <= 'Z' {
					name += string(value)
					message = "Name: " + name
				}
			}
			if message != "" {
				if _, err := fmt.Fprintln(os.Stdout, message+"\r"); err != nil {
					return err
				}
			}
			if value == '?' {
				columns, rows, err := term.GetSize(int(os.Stdin.Fd()))
				if err != nil {
					return err
				}
				if _, err := fmt.Fprintf(os.Stdout, "SIZE:%dx%d\r\n", columns, rows); err != nil {
					return err
				}
			}
		}
	}
}
