package preflight

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cli/cli/v2/cli-exercise/internal/cliutil"
	"github.com/cli/cli/v2/cli-exercise/internal/terminal"
	"github.com/stretchr/testify/require"
)

type fakeRunner struct {
	nativeFailure, missingScreen, encoderFailure, presentationFailure bool
	calls                                                             [][]string
}

func (runner *fakeRunner) Run(_ context.Context, args []string, cwd string, env []string, _ time.Duration) ([]byte, error) {
	runner.calls = append(runner.calls, slices.Clone(args))
	for _, value := range env {
		for _, forbidden := range []string{"GH_TOKEN=", "GITHUB_TOKEN=", "NODE_OPTIONS=", "HTTP_PROXY="} {
			if strings.HasPrefix(value, forbidden) {
				return nil, fmt.Errorf("probe inherited unapproved environment")
			}
		}
	}
	name := filepath.Base(args[0])
	switch {
	case slices.Contains(args, "-version"):
		return []byte(name + " version 9.0.1\n"), nil
	case name == "ffmpeg":
		if runner.encoderFailure {
			return nil, errors.New("synthetic encoder failure")
		}
		if runner.presentationFailure && strings.Contains(strings.Join(args, " "), "overlay=") {
			return nil, errors.New("synthetic presentation filter failure")
		}
		if args[len(args)-1] != "-" {
			output := args[len(args)-1]
			if !filepath.IsAbs(output) {
				output = filepath.Join(cwd, output)
			}
			if !cliutil.Inside(cwd, output) {
				return nil, errors.New("fake media output escaped its workspace")
			}
			return nil, os.WriteFile(output, []byte("encoded fixture"), 0o600)
		}
		return nil, nil
	case name == "ffprobe":
		codec := "h264"
		if filepath.Ext(args[len(args)-1]) == ".gif" {
			codec = "gif"
		}
		return json.Marshal(map[string]any{"streams": []any{map[string]any{
			"codec_name": codec, "width": 16, "height": 16, "nb_read_frames": "2",
		}}})
	default:
		return nil, fmt.Errorf("unexpected fake command")
	}
}

type testSetup struct {
	root, skill, modulePath string
	options                 options
	runner                  *fakeRunner
	factory                 func(string, options) (*service, error)
}

func setup(t *testing.T) testSetup {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	skill := filepath.Join(root, "skill")
	require.NoError(t, os.MkdirAll(filepath.Join(skill, "tool"), 0o700))
	modulePath := filepath.Join(skill, "tool/go.mod")
	require.NoError(t, os.WriteFile(modulePath,
		[]byte("module fixture\n\nrequire (\n github.com/microsoft/tui-test/bindings/go "+version+"\n)\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(skill, "tool/go.sum"), []byte("fixture checksums\n"), 0o600))
	binaries := map[string]string{}
	for _, name := range []string{"ffmpeg", "ffprobe"} {
		binaries[name] = filepath.Join(root, name)
		require.NoError(t, os.WriteFile(binaries[name], []byte(name+" fixture"), 0o700))
	}
	library := filepath.Join(root, "libtui_test_ffi")
	require.NoError(t, os.WriteFile(library, []byte("native fixture"), 0o600))
	settings := options{
		FFmpeg: binaries["ffmpeg"], FFprobe: binaries["ffprobe"],
		NativeLibrary: library,
		Formats:       []string{"gif", "mp4"}, ProbeTimeout: 5}
	runner := &fakeRunner{}
	factory := func(root string, options options) (*service, error) {
		service, err := newService(root, options)
		if err != nil {
			return nil, err
		}
		service.runner = runner
		service.nativeProbe = func(_ context.Context, _ terminal.Session, launch terminal.LaunchOptions) error {
			require.Equal(t, []string{"probe-fixture"}, launch.Args)
			require.Equal(t, "approved", launch.Env["CLI_EXERCISE_PROBE"])
			if runner.nativeFailure {
				return errors.New("synthetic native failure")
			}
			if runner.missingScreen {
				return errors.New("final fixture screen was missing")
			}
			return nil
		}
		service.lookup = func(selection, name string) (string, error) {
			path := selection
			if path == "" {
				path = binaries[name]
			}
			if _, err := os.Stat(path); err != nil {
				return "", err
			}
			return path, nil
		}
		return service, nil
	}
	return testSetup{root, skill, modulePath, settings, runner, factory}
}

func TestParseOptions(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		fail bool
	}{
		{name: "check", args: []string{"check", "--output", "receipt"}},
		{name: "selected format", args: []string{"check", "--output", "receipt", "--format", "mp4"}},
		{name: "selected native engine", args: []string{"check", "--output", "receipt", "--native-library", "/engine"}},
		{name: "plan is no longer a helper operation", args: []string{"plan", "--output", "plan"}, fail: true},
		{name: "installation is never a helper operation", args: []string{"install", "--plan", "plan", "--approve-plan", "id"}, fail: true},
		{name: "cache management flag removed", args: []string{"check", "--output", "receipt", "--cache-dir", "cache"}, fail: true},
		{name: "lock management flag removed", args: []string{"check", "--output", "receipt", "--lock-timeout", "1"}, fail: true},
		{name: "missing command", fail: true},
		{name: "missing output", args: []string{"check"}, fail: true},
		{name: "missing plan", args: []string{"install"}, fail: true},
		{name: "unknown format", args: []string{"check", "--output", "receipt", "--format", "webm"}, fail: true},
		{name: "blank explicit selection", args: []string{"check", "--output", "receipt", "--ffmpeg", ""}, fail: true},
		{name: "retired node selection", args: []string{"check", "--output", "receipt", "--node", "/node"}, fail: true},
		{name: "retired module selection", args: []string{"check", "--output", "receipt", "--module-root", "/modules"}, fail: true},
		{name: "font selection belongs to rendering", args: []string{"check", "--output", "receipt", "--font", "mono.ttf"}, fail: true},
		{name: "nonfinite timeout", args: []string{"check", "--output", "receipt", "--probe-timeout", "NaN"}, fail: true},
		{name: "old interpreter flag rejected", args: []string{"check", "--output", "receipt", "--python", "not-used"}, fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseOptions(tc.args)
			if tc.fail {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestRun(t *testing.T) {
	t.Run("shared adapter probe", sharedProbeCases)
	t.Run("Go probe requires owned terminal stdin", func(t *testing.T) {
		var diagnostic bytes.Buffer
		code := ProbeMain(context.Background(), nil, cliutil.Streams{
			In: &bytes.Buffer{}, Out: io.Discard, ErrOut: &diagnostic,
		})
		require.Equal(t, 1, code)
		require.Contains(t, diagnostic.String(), "probe_fixture_failed")
	})
	for _, name := range []string{
		"ready", "missing encoder", "native failure", "missing screen", "encoder failure", "presentation filter failure",
		"unsupported runtime", "stdout is not a file", "read only", "no fixed engine", "missing fixed engine",
	} {
		t.Run(name, func(t *testing.T) {
			fixture := setup(t)
			options := fixture.options
			switch name {
			case "native failure":
				fixture.runner.nativeFailure = true
			case "missing screen":
				fixture.runner.missingScreen = true
			case "encoder failure":
				fixture.runner.encoderFailure = true
			case "presentation filter failure":
				fixture.runner.presentationFailure = true
			case "missing encoder":
				require.NoError(t, os.Remove(options.FFmpeg))
			case "no fixed engine":
				options.NativeLibrary = ""
			case "missing fixed engine":
				require.NoError(t, os.Remove(options.NativeLibrary))
			}
			service, err := fixture.factory(fixture.skill, options)
			require.NoError(t, err)
			if name == "stdout is not a file" {
				work := t.TempDir()
				_, err := fixture.runner.Run(context.Background(), []string{options.FFmpeg, "-f", "null", "-"}, work, nil, time.Second)
				require.NoError(t, err)
				require.NoFileExists(t, filepath.Join(work, "-"))
				return
			}
			if name == "unsupported runtime" {
				service.managed = false
			}
			before := fixtureFiles(t, fixture.root)
			result, err := service.check(context.Background())
			require.NoError(t, err)
			want := "blocked"
			if name == "ready" || name == "read only" {
				want = "ready"
			}
			require.Equal(t, want, result.Status)
			require.Equal(t, before, fixtureFiles(t, fixture.root), "checking must not change installations or create management state")
			for _, call := range fixture.runner.calls {
				require.NotEqual(t, "npm", filepath.Base(call[0]))
			}
			require.Equal(t, version, result.Tools.TUITest.Version)
		})
	}
	t.Run("unpinned native dependency is rejected", func(t *testing.T) {
		fixture := setup(t)
		require.NoError(t, os.WriteFile(fixture.modulePath, []byte("module fixture\n"), 0o600))
		_, err := fixture.factory(fixture.skill, fixture.options)
		require.ErrorContains(t, err, "does not pin")
		require.Empty(t, fixture.runner.calls)
	})
	t.Run("install command cannot execute or write a plan", func(t *testing.T) {
		fixture := setup(t)
		var stdout, stderr bytes.Buffer
		before := fixtureFiles(t, fixture.root)
		code := Main(context.Background(), fixture.skill, []string{"install", "--approve-plan", "anything"}, cliutil.Streams{
			Out: &stdout, ErrOut: &stderr,
		})
		require.Equal(t, 2, code)
		require.Contains(t, stderr.String(), "check only")
		require.Empty(t, stdout.String())
		require.Equal(t, before, fixtureFiles(t, fixture.root))
	})
}

func fixtureFiles(t *testing.T, root string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		require.NoError(t, err)
		if !entry.IsDir() {
			hash, err := cliutil.SHA256File(path)
			require.NoError(t, err)
			files[path] = hash
		}
		return nil
	})
	require.NoError(t, err)
	return files
}
