# Prerequisites and installation consent

The helper is a Go program with the pinned tui-test Go binding. Go owns the
font/image pipeline, prerequisite checks, and execution policy.
The native engine is loaded in an isolated worker, not a shared daemon.

The published tui-test v0.1.2 engine has a cell-reading crash fixed by
[microsoft/tui-test#335](https://github.com/microsoft/tui-test/pull/335).
Until a compatible fixed release is available, explicitly select a local native
library containing commit `c15614cc95a202b48945befd0fd82e061e84e221`.
The helper rejects an omitted selection rather than using the affected bundled
engine. Go binding v0.1.2 requires native ABI 8.

## Contents

- [Build the Go helper without silent downloads](#build-the-go-helper-without-silent-downloads)
- [Check existing capabilities](#check-existing-capabilities)
- [Receipts and compact output](#receipts)
- [Agent-led setup](#agent-led-setup)
- [Offline regression tests](#offline-regression-tests)

## Build the Go helper without silent downloads

Locate an installed Go 1.27+ toolchain. On the initial version check, disable
automatic toolchain downloads with `GOTOOLCHAIN=local` and ignore saved Go
configuration with `GOENV=off`. If the selected toolchain is too old, use an
explicitly selected existing compatible toolchain or ask before installing one.
Do not let the repository's toolchain directive silently download it.

Build from the bundled [Go module](../tool/go.mod) into the private task
workspace. The following is POSIX shell syntax; use equivalent per-process
environment settings on other platforms:

```sh
GOENV=off GOFLAGS= GOTOOLCHAIN=local GOWORK=off GOPROXY=off GOSUMDB=off \
  <selected-go> -C <package-root>/tool build \
  -mod=readonly -trimpath -buildvcs=false -o <workspace>/cli-exercise .
```

This may use already cached locked modules and the Go build cache, but it cannot
download modules or change the dependency manifests. Keep the resulting binary
outside the skill and repository. Rebuild once per task unless a caller supplied
a binary whose current source identity has already been established.

If the build fails because a locked module is absent, do not retry online yet.
Read `tool/go.mod` and `tool/go.sum`, then present the exact pinned modules,
public Go proxy/checksum sources, selected module-cache destination, and build
command. Ask the caller to approve that specific dependency fetch and build.
After approval, the same read-only build may use the reviewed
`GOPROXY=https://proxy.golang.org` and `GOSUMDB=sum.golang.org`, with
`GOPRIVATE`, `GONOPROXY`, and `GONOSUMDB` explicitly cleared and no inherited
proxy/index credentials. Do not update module versions or run `go mod tidy` as
part of normal skill execution. Declined approval, unavailable Go, missing
checksums, or compilation failures are blocked, not a successful preflight.

The font/image pipeline and Go binding are compiled into the helper. No
font-rendering service or separate scripting environment is needed.
Building a fixed native library remains a separate, explicitly approved setup
operation. Normal checks never compile or download that library.

## Check existing capabilities

```sh
<helper> --skill-root <package-root> preflight check \
  --native-library /absolute/dependencies/libtui_test_ffi.dylib \
  --output /absolute/workspace/preflight.json
```

Use the platform's shared-library filename (`.dylib`, `.so`, or `.dll`).
Locate a suitable existing library before proposing a build or download.
`--native-library` is explicit and fingerprinted; an inherited
`TUI_TEST_NATIVE_LIBRARY` variable is not a selection.

`check` never installs, updates, downloads packages, or starts a shared daemon.
It creates a private, short-lived probe workspace, runs bounded local fixtures,
cleans them up, and writes the requested receipt. It does not use the operator's
home, account variables, or application configuration for the
fixtures. Existing executable shims that require a personal profile may fail;
select their underlying executable explicitly instead.

Optional selections:

| Flag | Meaning |
| --- | --- |
| `--native-library PATH` | Existing tui-test shared library containing the upstream crash fix |
| `--ffmpeg PATH` | Existing ffmpeg executable |
| `--ffprobe PATH` | Existing ffprobe executable |
| `--format gif` / `--format mp4` | Repeat for requested formats; both are checked by default |
| `--probe-timeout SECONDS` | Per-process bound, 5-120 seconds; default 20 |

For example, to check explicitly supplied dependencies without modifying them:

```sh
<helper> --skill-root <package-root> preflight check \
  --native-library /absolute/dependencies/libtui_test_ffi.dylib \
  --output /absolute/workspace/preflight.json
```

Readiness requires more than version output:

- The **v0.1.2 Go binding** and selected native library must work through the
  production terminal worker. Go runs the helper's private `probe-fixture`
  command and checks visible cells, quiet resize snapshots, text and key
  delivery, the final screen, actual exit status, and owned cleanup.
  The worker and target have isolated environments. The native library selection
  is removed from the worker environment after loading, before the target starts.
  The Go fixture has a four-second deadline, and cleanup has a separate
  five-second bound.
- Go font checks load and draw with the actual TTF/OTF/TTC file and verify equal
  advances for all printable ASCII characters.
  This is not a promise of coverage for every Unicode glyph.
- MP4 checks encode two real frames with `libx264` and `yuv420p`, exercise looped
  PNG input for overview pages, and check the `drawbox`, `color`, and `overlay`
  filters used for whole-video progress. GIF checks use per-frame `palettegen`,
  `paletteuse`, and the GIF encoder so rendering need not
  buffer a whole live session. ffprobe must decode the outputs
  and confirm their dimensions, codec, and frame count. Request only formats
  needed by the case, and do not use a receipt to claim unprobed formats.
  Normal session delivery needs MP4 chapter intermediates, including a single
  case or a GIF-only final session. Probe MP4 and any requested GIF format;
  only standalone per-invocation GIF clips can omit MP4 capability.
  A native sample also exercises `select`, passthrough frame timing, and RGB
  decoding for inspection of the actual encoded media.

Known font locations are checked on macOS, Linux, and Windows. `fc-match` is not
required. Missing fonts or unsupported native PTY libraries are reported, not
replaced with another recorder or guessed compatible configuration.
Go 1.27 and ffmpeg 9 are development examples, not a blanket platform
compatibility claim. The actual capability probes decide readiness.

## Receipts

With `--output`, stdout contains status, the saved report path, problem
descriptions, and the next permitted step.
Load the saved JSON when tool paths, installation details, or full diagnostics
are needed. Do not load helper source during normal execution; inspect it only
when debugging the helper itself.

A ready receipt has `schemaVersion: 2`, `status: "ready"`, `manifestSha256`,
and these `tools` entries:

```json
{
  "tuiTest": {"path": "/absolute/cli-exercise", "version": "v0.1.2", "sha256": "<helper hash>"},
  "nativeLibrary": {"path": "/absolute/libtui_test_ffi.dylib", "sha256": "<library hash>"},
  "ffmpeg": {"path": "/absolute/ffmpeg", "version": "observed version"},
  "ffprobe": {"path": "/absolute/ffprobe", "version": "observed version"}
}
```

Checks and itemized failures accompany the receipt. Missing pinned packages can
produce `needs-install`; missing system tools, unusable native capabilities, or
unverified safety conditions produce `blocked`. Failed receipts contain only
the tool details that could be observed. Argument failures may not
have tool observations at all. Exit codes are 0 for ready, 1 for needs-install,
and 2 for blocked or invalid input.

`manifestSha256` hashes `tool/go.mod` then `tool/go.sum`.
For each, the hash input is its base
UTF-8 filename, a zero byte, its byte length as an eight-byte big-endian integer,
and its exact contents. Executable hashes are additional provenance, not an OS
trust or permission mechanism.

## Agent-led setup

Use the appropriate package manager for setup, keeping it separate from
capability checking:

1. Use the selected platform and pinned manifests to propose exact commands.
   State the versions, trusted sources, destination, and any global changes.
2. Ask the caller to approve those commands before downloading or installing.
3. Execute the approved setup, then rerun `preflight check` with the actual paths.

For tui-test, use the pinned Go manifests and a compatible fixed native engine.
A source build needs a Rust toolchain and its locked Cargo dependencies.
Keep that source checkout and build products outside the skill and repository.
The helper uses only the Alacritty backend; a reduced Alacritty-only native build
is sufficient. Record the source revision and any build-feature changes.
Do not replace an existing library or change dependency versions implicitly.

Go, the native engine, FFmpeg, fonts, and platform-specific repairs may need different setup
commands. The agent determines those from the environment rather than a custom
installation framework. Preserve any partial-install facts and do not claim
readiness until the real capability checks pass.

Terminal execution requires Unix process-group cleanup and ownership checks.
Platforms where these are not implemented remain blocked even if their
dependencies are installed; installing more packages does not resolve that
limitation.

## Offline regression tests

```sh
GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off \
  <selected-go> -C .github/skills/cli-exercise/tool test -mod=readonly ./internal/preflight
```

The constructor/CLI and run-behavior tables use test-owned files and process
fakes. They never contact GitHub, package registries, an operator's account, or
the real dependency cache. Native local validation is separate and must use
explicitly selected existing dependencies when no installation was approved.
