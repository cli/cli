package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/cli/cli/v2/internal/build"
)

// refreshLogFile names the file gh creates for the refresh log when the configured log path is an existing directory.
// The refresh log holds the steps of token refresh attempts as JSON lines. Successful attempts are kept too, since the
// last one that worked helps explain a later failure. It is never sent anywhere; it is there for users to share when
// they report a problem. It never contains tokens or account names. The log is opt-in; see refreshLogFilePath.
const refreshLogFile = "refresh.log"

// refreshLogPathEnv names the environment variable that sets the refresh log path, taking precedence over the
// refresh_log_path configuration.
const refreshLogPathEnv = "GH_REFRESH_LOG_PATH"

// Values of the event field of refresh log entries.
const (
	refreshLogEventStart         = "start"
	refreshLogEventPreflight     = "preflight"
	refreshLogEventExchangeStart = "exchange_start"
	refreshLogEventExchange      = "exchange"
	refreshLogEventPersistStart  = "persist_start"
	refreshLogEventPersist       = "persist"
	refreshLogEventEnd           = "end"
)

// refreshLogEntry is one line of the refresh log. Durations are in milliseconds; a nil duration was not measured.
type refreshLogEntry struct {
	Time  time.Time `json:"time"`
	PID   int       `json:"pid"`
	Event string    `json:"event"`

	Version string `json:"version,omitempty"`
	Command string `json:"command,omitempty"`
	Lock    string `json:"lock,omitempty"`
	// ExpiresIn is how long until the access token being refreshed expires; it is negative once expired.
	ExpiresIn *int64 `json:"expires_in_ms,omitempty"`
	LockWait  *int64 `json:"lock_wait_ms,omitempty"`

	Duration     *int64 `json:"duration_ms,omitempty"`
	WallDuration *int64 `json:"wall_duration_ms,omitempty"`

	Outcome string `json:"outcome,omitempty"`
	Storage string `json:"storage,omitempty"`
	Error   string `json:"error,omitempty"`
}

func refreshLogMillis(d time.Duration) *int64 {
	ms := d.Milliseconds()
	return &ms
}

func refreshLogError(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// refreshLogFilePath returns the path of the refresh log, or an empty string when the log is disabled. The user turns
// the log on by setting refreshLogPathEnv or, when that is empty, the refresh_log_path configuration. An existing
// directory holds the log in a refreshLogFile inside it; any other path is used as the log file itself.
func (c *AuthConfig) refreshLogFilePath() string {
	getenv := c.getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	path := getenv(refreshLogPathEnv)
	if path == "" {
		path, _ = c.cfg.Get([]string{refreshLogPathKey})
	}
	if path == "" {
		return ""
	}
	if info, err := os.Stat(path); err == nil && info.IsDir() {
		return filepath.Join(path, refreshLogFile)
	}
	return path
}

// appendRefreshLog appends entry to the refresh log, filling in its time and process ID. Failures are ignored because
// the log only helps diagnose problems and must never break a refresh.
func (c *AuthConfig) appendRefreshLog(entry refreshLogEntry) {
	path := c.refreshLogFilePath()
	if path == "" {
		return
	}
	entry.Time = time.Now().UTC()
	entry.PID = os.Getpid()
	data, err := json.Marshal(entry)
	if err != nil {
		return
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(append(data, '\n'))
}

// startRefreshLog logs the start of a refresh attempt for the credential expiring at expiresAt, once the refresh lock
// was tried.
func (c *AuthConfig) startRefreshLog(expiresAt *time.Time, lockErr error, lockWait time.Duration) {
	entry := refreshLogEntry{
		Event:    refreshLogEventStart,
		Version:  build.Version,
		Command:  c.refreshTelemetryCommand(),
		Lock:     refreshLockState(lockErr),
		LockWait: refreshLogMillis(lockWait),
	}
	if expiresAt != nil {
		entry.ExpiresIn = refreshLogMillis(time.Until(*expiresAt))
	}
	c.appendRefreshLog(entry)
}

// endRefreshLog logs the end of a refresh attempt with its outcome.
func (c *AuthConfig) endRefreshLog(attempt refreshAttempt, err error) {
	c.appendRefreshLog(refreshLogEntry{
		Event:   refreshLogEventEnd,
		Outcome: attempt.outcome,
		Storage: attempt.storage,
		Error:   refreshLogError(err),
	})
}
