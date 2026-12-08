// Package featureflags evaluates client-side, per-user feature flags for `gh`.
//
// Startup evaluates registered flags once from local state into an immutable
// Snapshot stored on cmdutil.Factory before root command construction, so help
// text, command registration, and flags observe consistent values with zero
// network wait. This package is separate from internal/featuredetection, which
// probes host API capabilities.
//
// Remote values are cached in a dedicated JSON file under `gh`'s cache directory
// rather than `go-gh`'s HTTP cache because:
//   - `go-gh`'s HTTP cache only stores GET, HEAD, and GraphQL POST responses,
//     so it does not cache Twirp POST requests.
//   - `go-gh`'s HTTP cache blocks synchronously on TTL expiry instead of serving
//     stale values while refreshing asynchronously.
//   - `go-gh`'s HTTP cache keys entries using request headers (including
//     Authorization), which can force an OS keyring read on every foreground
//     startup just to compute a cache key.
//   - Per-account 401/403 negative caching, upgrade checks across registered
//     flag lists, logged-out account pruning, and 1-minute failure backoff live
//     outside HTTP response caching.
package featureflags

import "maps"

// Snapshot holds client-side feature flag values fixed for one `gh` invocation.
// The zero value disables every flag, keeping direct command constructors,
// ordinary unit tests, and documentation generation completely offline.
type Snapshot struct {
	values map[string]bool
}

// NewSnapshot copies values into an immutable Snapshot without doing any I/O.
func NewSnapshot(values map[string]bool) Snapshot {
	return Snapshot{values: maps.Clone(values)}
}

// Enabled reports whether the named flag is enabled. Unknown flags return false.
func (s Snapshot) Enabled(name string) bool {
	return s.values[name]
}
