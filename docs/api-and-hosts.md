# API and hosts

[Development guides](README.md)

Conventions for changing and reviewing HTTP requests, host selection,
authentication, and GitHub Enterprise Server (GHES) capability checks.

## Choose the host the operation actually targets

| Operation | Host source |
| --- | --- |
| Repository-scoped operation | Resolve the repository with the command's existing selection path, then use `repo.RepoHost()` |
| Explicit host flag or URL | Respect the command's existing validation and precedence; do not replace it with a default |
| Operation that needs a configured default | Use `cfg.Authentication().DefaultHost()` |

`ghinstance.Default()` always returns `github.com`; it is not user-selected
host resolution. Do not mechanically replace it with `DefaultHost()` either:
first determine whether the operation already has an explicit or repository
host. A default must not override a repository selected by `-R` or `GH_REPO`.

See `listRun`, `issueList`, and `milestoneByNumber` in
[issue/list](../pkg/cmd/issue/list/list.go) for resolved-repository host use,
and `AuthConfig.DefaultHost` in [config.go](../internal/config/config.go)
for configured default behavior. Preserve delayed Factory binding described in
[Command development](command-development.md#structure-and-lifecycle).

## Reuse clients, authentication, and request handling

Obtain the command's configured HTTP client from its existing dependency.
[`factory.New` and `HttpClientFunc`](../pkg/cmd/factory/default.go) wire
configuration, authentication, I/O, and transport behavior. Do not substitute a
bare client, copy token lookup, or hand-build an API endpoint for a normal
GitHub API operation.

[`api.NewClientFromHTTP`](../api/client.go) wraps that client. Reuse its
`GraphQL`/`Query`/`Mutate` and `REST` methods, or the existing request surface
appropriate to the response. Pass the chosen host and a relative API path.
Preserve endpoint-specific headers, scopes, redirect policy, error handling,
and pagination through the shared abstractions. Avoid extra round trips and
request only fields the command needs, including requested JSON export fields.

When changing API routing or constructing a client/request, also read
[`api_host`](api-host.md); consult its
[test harness](api-host-test-harness.md) when exercising routing changes.
The logical GitHub host still owns authentication, Git remotes, and web URLs;
an API gateway is not a replacement repository host. Do not assume every
command or service is already migrated or should use the gateway.

## Client-side feature flags

[`internal/featureflags`](../internal/featureflags/snapshot.go) provides
per-user client-side feature flags for `gh`. It is separate from
[`internal/featuredetection`](../internal/featuredetection/feature_detection.go),
which probes host API capabilities.

`ghcmd.Main` evaluates registered flags synchronously from local state into
`Factory.FeatureFlags` before calling `root.NewCmdRoot`, so help text, command
registration, flags, and completions observe consistent values with zero
network wait and zero foreground OS keyring access. `FeatureFlags` is an
immutable value; its zero value disables every flag, keeping direct command
constructors, ordinary unit tests, and documentation generation offline. Tests
can inject values with `featureflags.NewSnapshot`.

Each registered `Definition` chooses its remote evaluation scope
(`ScopeActiveAccount` by default, or `ScopeAnyAccount` for machine-wide flags)
and optional local overrides (`EnvVar` and `ConfigKey`). Evaluation precedence
is `env > user-provided config > remote > DefaultValue`. Only config entries
with `gh.ConfigUserProvided` override remote values so registered config
defaults do not shadow rollouts.

Remote flag refreshes call `POST /twirp/clientappsfe.identity.v1.ViewerAPI/GetFeatureFlags`
on `https://cafe.github.com` for `github.com` and `https://cafe.<tenant>.ghe.com`
for GitHub Enterprise Cloud with data residency (`*.ghe.com`). For development
and local testing, `GH_FEATURE_FLAG_SERVER_URL` overrides the base URL (HTTPS is
required for non-loopback hosts; plain HTTP is permitted only on loopback hosts
and bypasses proxies) and isolates cache writes in `override-v1.json`. Refresh
sends stored credentials for eligible accounts without client-side token prefix
filtering and caches HTTP 401/403 rejections (`auth_rejected`) for one hour.
CI environments (`CI`, `GITHUB_ACTIONS`, `BUILD_NUMBER`, `RUN_ID`), active-account
lookups under `GH_TOKEN`/`GITHUB_TOKEN`, and GitHub Enterprise Server hosts are
skipped.

Cached values live in a dedicated JSON file under `go-gh`'s cache directory
(`feature-flags/v1.json`, or `override-v1.json` when overridden) rather than in
`go-gh`'s HTTP cache:

- `go-gh`'s HTTP cache only stores `GET`, `HEAD`, and GraphQL `POST` responses,
  so it does not cache Twirp `POST` requests.
- `go-gh`'s HTTP cache blocks synchronously on TTL expiry instead of serving
  stale values while refreshing in the background.
- `go-gh`'s HTTP cache keys entries using request headers (including
  `Authorization`), which can trigger an OS keyring read on every foreground
  startup just to compute a cache key.
- Per-account 1-hour 401/403 negative caching, `requested_flags` upgrade checks,
  least-recently-attempted fair scheduling, logged-out account pruning, and
  1-minute failure backoff live outside HTTP response caching.

Cached entries are fresh for one hour. On a miss, expiry, or newly registered
flag, startup serves disabled defaults or stale valid values immediately and
spawns the hidden detached `refresh-feature-flags` worker (see
[`internal/ghcmd/feature_flags.go`](../internal/ghcmd/feature_flags.go)). The
worker is intercepted at the top of `ghcmd.Main` (only when the internal
attempt marker is set, so user aliases or extensions named
`refresh-feature-flags` still reach normal command dispatch) before telemetry,
update checks, and command-tree construction. It strips raw auth token
environment variables, absolutizes relative config and cache directory paths
before changing to `os.TempDir()`, leaves `Stdin`/`Stdout`/`Stderr` `nil`
(connected directly to the OS null device to prevent Unix `SIGPIPE` after a
short-lived parent exits), uses an isolated HTTP/1.1 client that ignores
`http_unix_socket` and disables redirects, and reads stored credentials
read-only without rotating refresh tokens. Concurrent workers deduplicate with
non-blocking `flock.TryLock`, replace cache files via `atomicfile.Write`, skip
spawning when the cache directory is not writable, and record attempt-owned
failures in a 1-minute cooldown file. Feature-flag errors never fail a `gh`
command or alter stdout; diagnostics appear on stderr only when `GH_DEBUG` is
enabled.

## Feature detection and cleanup

Reuse [`featuredetection.Detector`](../internal/featuredetection/feature_detection.go)
and existing capability definitions instead of scattered version tests.
Construct the detector for the target host using the existing client/cache
pattern. Propagate detection errors rather than treating them as unsupported.

Use temporary feature detection when an API is not yet generally available on
all supported GitHub API servers, including GHES. Skip new gates for
long-established APIs already available everywhere supported. Check current
capability documentation and support requirements; do not infer readiness from
GitHub.com behavior alone.

For a temporary gate that will eventually disappear, put
`// TODO <cleanupIdentifier>` directly above the `if` statement. Use the same
identifier across related call sites and capability definitions so the fallback
can be removed consistently. `IssueFeatures.ApiActorsSupported` in the detector
is an example of a capability with a documented cleanup condition. This is a
repository convention, not a claim about a particular linter.

Permanent gates for features that will not be supported on GHES do **not** need
a cleanup comment. Do not remove a gate just because one host supports it;
verify its cleanup condition across the current supported server range.

Before changing tests, read [Testing](testing.md). Cover the relevant selected
and default-host paths (including a non-`github.com` host), and supported versus
unsupported capability behavior. Assert the actual destination, not merely that
a mocked response was consumed.
