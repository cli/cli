// Package preflight checks existing capabilities without installing dependencies.
package preflight

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"maps"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/cli/cli/v2/cli-exercise/internal/cliutil"
	"github.com/cli/cli/v2/cli-exercise/internal/recording"
	"github.com/cli/cli/v2/cli-exercise/internal/terminal"
)

const version = terminal.Version

type options struct {
	NativeLibrary string   `json:"native_library,omitempty"`
	FFmpeg        string   `json:"ffmpeg,omitempty"`
	FFprobe       string   `json:"ffprobe,omitempty"`
	Formats       []string `json:"formats"`
	ProbeTimeout  float64  `json:"probe_timeout"`
}

type issue struct {
	Item         string `json:"item"`
	Kind         string `json:"kind,omitempty"`
	Detail       string `json:"detail"`
	NeedsInstall bool   `json:"needsInstall"`
	Remedy       string `json:"remedy,omitempty"`
	Source       string `json:"source,omitempty"`
}

type report struct {
	recording.Receipt
	Issues []issue `json:"issues"`
}

type runner interface {
	Run(context.Context, []string, string, []string, time.Duration) ([]byte, error)
}

type processRunner struct{}

func (processRunner) Run(ctx context.Context, args []string, cwd string, env []string, timeout time.Duration) ([]byte, error) {
	bounded, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	command := exec.CommandContext(bounded, args[0], args[1:]...)
	command.Dir, command.Env = cwd, env
	command.WaitDelay = 5 * time.Second
	cliutil.OwnProcessGroup(command)
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	if err := command.Run(); err != nil {
		detail := stderr.String()
		if detail == "" {
			detail = stdout.String()
		}
		if len(detail) > 4000 {
			detail = detail[len(detail)-4000:]
		}
		return nil, fmt.Errorf("%s failed: %w: %s", filepath.Base(args[0]), err, strings.TrimSpace(detail))
	}
	return stdout.Bytes(), nil
}

type service struct {
	options        options
	root, manifest string
	helper         string
	runner         runner
	lookup         func(string, string) (string, error)
	managed        bool
	nativeProbe    func(context.Context, terminal.Session, terminal.LaunchOptions) error
}

func executable(selection, fallback string) (string, error) {
	if selection == "" {
		selection = fallback
	}
	path, err := exec.LookPath(selection)
	if err != nil {
		return "", err
	}
	return filepath.Abs(path)
}

func newService(root string, selected options) (*service, error) {
	if len(selected.Formats) == 0 || selected.ProbeTimeout < 5 || selected.ProbeTimeout > 120 ||
		math.IsNaN(selected.ProbeTimeout) || math.IsInf(selected.ProbeTimeout, 0) {
		return nil, fmt.Errorf("invalid prerequisite selections or time budgets")
	}
	for _, format := range selected.Formats {
		if !slices.Contains([]string{"gif", "mp4"}, format) {
			return nil, fmt.Errorf("formats must be gif and/or mp4")
		}
	}
	selected.Formats = slices.Clone(selected.Formats)
	slices.Sort(selected.Formats)
	selected.Formats = slices.Compact(selected.Formats)
	root, err := cliutil.ResolvePath(root)
	if err != nil {
		return nil, err
	}
	manifest, err := cliutil.ManifestHash(root)
	if err != nil {
		return nil, err
	}
	helper, err := os.Executable()
	if err != nil {
		return nil, err
	}
	module, err := os.ReadFile(filepath.Join(root, "tool/go.mod"))
	if err != nil {
		return nil, err
	}
	pinned := regexp.MustCompile(`(?m)^\s*github\.com/microsoft/tui-test/bindings/go\s+` + regexp.QuoteMeta(version) + `\s*$`)
	if !pinned.Match(module) {
		return nil, fmt.Errorf("the helper manifest does not pin the supported tui-test version")
	}
	return &service{options: selected, root: root, manifest: manifest, helper: helper,
		runner: processRunner{}, lookup: executable, managed: cliutil.ManagedProcesses(),
		nativeProbe: checkTerminal}, nil
}

func isolatedEnvironment(workspace string) (map[string]string, error) {
	values, err := cliutil.IsolatedEnvironment(workspace, "")
	if err != nil {
		return nil, err
	}
	values["LANG"], values["LC_ALL"] = "en_US.UTF-8", "en_US.UTF-8"
	values["TERM"], values["COLORTERM"] = "xterm-truecolor", "truecolor"
	values["GIT_CONFIG_NOSYSTEM"], values["GIT_CONFIG_GLOBAL"] = "1", os.DevNull
	paths := []string{"/usr/bin", "/bin"}
	for _, key := range []string{"SystemRoot", "WINDIR"} {
		if value := os.Getenv(key); value != "" {
			values[key] = value
			paths = append(paths, filepath.Join(value, "System32"))
		}
	}
	values["PATH"] = strings.Join(paths, string(os.PathListSeparator))
	return values, nil
}

func (service *service) check(ctx context.Context) (result report, err error) {
	result = report{SchemaVersion: 2, Manifest: service.manifest, Issues: []issue{}}
	result.Checks.Formats = map[string]bool{}
	problem := func(item, kind, detail string, needsInstall bool) {
		remedy := "Select a working existing capability and rerun check; system installation is a separate user decision."
		if needsInstall {
			remedy = "Propose setup commands using the pinned requirements, ask for approval, then rerun check."
		}
		result.Issues = append(result.Issues, issue{Item: item, Kind: kind, Detail: detail, NeedsInstall: needsInstall, Remedy: remedy})
	}
	if !service.managed {
		problem("runtime", "unsupported-platform", "Owned terminal process cleanup and private ownership checks are not implemented on this platform.", false)
	}
	work, err := os.MkdirTemp("", "cli-exercise-probe-")
	if err != nil {
		return result, err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(work)) }()
	env, err := isolatedEnvironment(work)
	if err != nil {
		return result, err
	}
	run := func(args []string) ([]byte, error) {
		output, err := service.runner.Run(ctx, args, work, cliutil.EnvironmentList(env), time.Duration(service.options.ProbeTimeout*float64(time.Second)))
		if err != nil {
			return nil, fmt.Errorf("%s", strings.ReplaceAll(err.Error(), work, "<probe-workspace>"))
		}
		return output, nil
	}
	for _, item := range []struct{ name, selection string }{
		{"ffmpeg", service.options.FFmpeg}, {"ffprobe", service.options.FFprobe},
	} {
		path, err := service.lookup(item.selection, item.name)
		if err != nil {
			problem(item.name, "missing", "No usable executable was selected.", false)
			continue
		}
		value, err := run([]string{path, "-version"})
		hash, hashErr := cliutil.SHA256File(path)
		if err != nil || hashErr != nil {
			problem(item.name, "unusable", fmt.Sprint(errors.Join(err, hashErr)), false)
			continue
		}
		observed, _, _ := strings.Cut(strings.TrimSpace(string(value)), "\n")
		if !strings.HasPrefix(observed, item.name+" version ") {
			problem(item.name, "unusable", "Executable returned an unrecognized version.", false)
			continue
		}
		selection := &recording.Executable{Path: path, Version: observed, SHA256: hash}
		switch item.name {
		case "ffmpeg":
			result.Tools.FFmpeg = selection
		case "ffprobe":
			result.Tools.FFprobe = selection
		}
	}
	hash, err := cliutil.SHA256File(service.helper)
	if err != nil {
		return result, err
	}
	result.Tools.TUITest = &recording.Executable{Path: service.helper, Version: version, SHA256: hash}
	library := ""
	if service.options.NativeLibrary == "" {
		problem("tuiTest", "fixed-engine-required",
			"The bundled v0.1.2 engine can crash while reading cells. Select an existing engine containing microsoft/tui-test#335 with --native-library.", false)
	} else {
		library, err = filepath.Abs(service.options.NativeLibrary)
		if err != nil {
			return result, err
		}
		hash, err := cliutil.SHA256File(library)
		if err != nil {
			problem("tuiTest", "native-library-unavailable", "The selected native engine must be a readable regular file.", false)
			library = ""
		} else {
			result.Tools.NativeLibrary = &recording.NativeLibrary{Path: library, SHA256: hash}
		}
	}
	if service.managed && library != "" {
		probeEnv := maps.Clone(env)
		probeEnv["CLI_EXERCISE_PROBE"] = "approved"
		bounded, cancel := context.WithTimeout(ctx, time.Duration(service.options.ProbeTimeout*float64(time.Second)))
		err = service.nativeProbe(bounded, terminal.New(service.helper, library), terminal.LaunchOptions{
			Executable: service.helper, Args: []string{"probe-fixture"}, Cwd: work, Env: probeEnv,
			Columns: 40, Rows: 10,
		})
		cancel()
		if err != nil {
			problem("tuiTest", "native-probe-failed", err.Error(), false)
		} else {
			result.Checks.NativePTY = true
		}
	}
	if result.Tools.FFmpeg != nil && result.Tools.FFprobe != nil {
		raw := filepath.Join(work, "frames.rgb")
		if err := os.WriteFile(raw, make([]byte, 16*16*3*2), 0o600); err != nil {
			return result, err
		}
		overview := filepath.Join(work, "overview.png")
		var pixels bytes.Buffer
		if err := png.Encode(&pixels, image.NewRGBA(image.Rect(0, 0, 16, 16))); err != nil {
			return result, err
		}
		if err := os.WriteFile(overview, pixels.Bytes(), 0o600); err != nil {
			return result, err
		}
		for _, kind := range service.options.Formats {
			output := filepath.Join(work, "encoder."+kind)
			args := []string{result.Tools.FFmpeg.Path, "-v", "error", "-nostdin", "-f", "rawvideo",
				"-pixel_format", "rgb24", "-video_size", "16x16", "-framerate", "5", "-i", raw, "-frames:v", "2", "-an"}
			if kind == "mp4" {
				args = []string{result.Tools.FFmpeg.Path, "-v", "error", "-nostdin", "-loop", "1", "-framerate", "5",
					"-i", overview, "-frames:v", "2", "-an", "-filter_complex",
					"[0:v]drawbox=x=0:y=ih-4:w=iw:h=4:color=0x30363d:t=fill[base];" +
						"color=c=0x79c0ff:s=16x4:r=5:d=0.4[progress];" +
						"[base][progress]overlay=x='-w+w*(n-1)':y=H-h:eval=frame:shortest=1[video]",
					"-map", "[video]", "-c:v", "libx264", "-pix_fmt", "yuv420p"}
			} else {
				args = append(args, "-filter_complex", "[0:v]split[a][b];[a]palettegen=stats_mode=single[p];[b][p]paletteuse=new=1", "-c:v", "gif")
			}
			_, err := run(append(args, output))
			if err == nil {
				_, err = run([]string{result.Tools.FFmpeg.Path, "-v", "error", "-nostdin", "-i", output,
					"-vf", "select=eq(n\\,0)", "-fps_mode", "passthrough", "-pix_fmt", "rgb24", "-c:v", "rawvideo", "-f", "null", "-"})
			}
			var observed struct {
				Streams []struct {
					Codec  string `json:"codec_name"`
					Width  int    `json:"width"`
					Height int    `json:"height"`
					Frames string `json:"nb_read_frames"`
				} `json:"streams"`
			}
			if err == nil {
				data, runErr := run([]string{result.Tools.FFprobe.Path, "-v", "error", "-select_streams", "v:0",
					"-count_frames", "-show_entries", "stream=codec_name,width,height,nb_read_frames", "-of", "json", output})
				err = runErr
				if err == nil {
					err = json.Unmarshal(data, &observed)
				}
			}
			codec := "gif"
			if kind == "mp4" {
				codec = "h264"
			}
			if err == nil && (len(observed.Streams) != 1 || observed.Streams[0].Codec != codec ||
				observed.Streams[0].Width != 16 || observed.Streams[0].Height != 16 || observed.Streams[0].Frames != "2") {
				err = fmt.Errorf("native encoder/decoder returned unexpected frames")
			}
			result.Checks.Formats[kind] = err == nil
			if err != nil {
				problem(kind, "encoder-probe-failed", err.Error(), false)
			}
		}
	}
	result.Status = "ready"
	for _, issue := range result.Issues {
		if !issue.NeedsInstall {
			result.Status = "blocked"
			break
		}
		result.Status = "needs-install"
	}
	return result, nil
}
