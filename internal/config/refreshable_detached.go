package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/cli/cli/v2/internal/detach"
	"github.com/cli/cli/v2/internal/gh"
)

// DetachedRefreshCommand is the name of the hidden gh auth subcommand that refreshes a token on behalf of another gh
// process.
const DetachedRefreshCommand = "refresh-token"

// inProcessRefreshEnv forces token refreshes to run in the gh process that needs the token rather than in a detached
// refresher. It is an escape hatch for debugging, and the refresher itself is started with it so it never spawns
// another refresher.
const inProcessRefreshEnv = "GH_INTERNAL_IN_PROCESS_TOKEN_REFRESH"

// detachedRefreshReport is what the detached refresher writes to its standard output for the gh process that started
// it. It never carries a token: the caller reads the refreshed credential from storage instead.
type detachedRefreshReport struct {
	Status              gh.RefreshStatus `json:"status"`
	Error               string           `json:"error,omitempty"`
	RefreshTokenInvalid bool             `json:"refresh_token_invalid,omitempty"`
	Warnings            []string         `json:"warnings,omitempty"`
}

// WriteDetachedRefreshReport writes the outcome of a refresh run by DetachedRefreshCommand to w, for the gh process
// that started the refresher to read.
func WriteDetachedRefreshReport(w io.Writer, status gh.RefreshStatus, err error, warnings []string) error {
	report := detachedRefreshReport{Status: status, Warnings: warnings}
	if err != nil {
		report.Error = err.Error()
		report.RefreshTokenInvalid = errors.Is(err, gh.ErrRefreshTokenInvalid)
	}
	return json.NewEncoder(w).Encode(report)
}

// parseDetachedRefreshReport decodes the last non-empty line of output as a report, so stray output that precedes the
// report cannot hide it.
func parseDetachedRefreshReport(output []byte) (detachedRefreshReport, bool) {
	lines := bytes.Split(bytes.TrimSpace(output), []byte("\n"))
	var report detachedRefreshReport
	if err := json.Unmarshal(lines[len(lines)-1], &report); err != nil || report.Status == "" {
		return detachedRefreshReport{}, false
	}
	return report, true
}

// detachedRefreshError carries an error reported by the detached refresher, keeping it recognizable as
// gh.ErrRefreshTokenInvalid when the refresher reported a rejected refresh token.
type detachedRefreshError struct {
	message             string
	refreshTokenInvalid bool
}

func (e *detachedRefreshError) Error() string {
	return e.message
}

func (e *detachedRefreshError) Is(target error) bool {
	return e.refreshTokenInvalid && target == gh.ErrRefreshTokenInvalid
}

func (r detachedRefreshReport) err() error {
	if r.Error == "" {
		return nil
	}
	return &detachedRefreshError{message: r.Error, refreshTokenInvalid: r.RefreshTokenInvalid}
}

// detachedRefreshEnabled reports whether refreshes should run in a detached refresher process.
func (c *AuthConfig) detachedRefreshEnabled() bool {
	if c.detachedRefresher == "" && c.runRefresher == nil {
		return false
	}
	getenv := c.getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	// !! that internal env var, should be read through the internal/debug package, so the production binary builds never read it.
	inProcess, _ := strconv.ParseBool(getenv(inProcessRefreshEnv))
	return !inProcess
}

// refreshDetached runs the refresh of the given user's credential in a detached refresher process, so the refresh
// completes and the rotated credential is stored even if this process is killed while it waits. It then reads the
// credential the refresher left in storage. started is false when the refresher could not be started, in which case
// nothing was attempted and the caller should refresh in-process.
//
// The in-process mutex is held while waiting, so goroutines of this process do not start refreshers of their own. The
// refresher takes the cross-process lock itself.
func (c *AuthConfig) refreshDetached(hostname, username string, credential gh.Credential) (started bool, result gh.Credential, status gh.RefreshStatus, err error) {
	c.refreshMu.Lock()
	defer c.refreshMu.Unlock()

	run := c.runRefresher
	if run == nil {
		run = c.runDetachedRefresher
	}
	stdout, stderr, started, runErr := run(hostname, username)
	if !started {
		return false, credential, gh.RefreshStatusFailed, runErr
	}
	// The refresher does not print its own auth warnings, which travel in the report, so anything on its standard
	// error, such as a configuration or command error, is surfaced as is.
	if msg := strings.TrimSpace(string(stderr)); msg != "" {
		c.addWarning(msg)
	}
	report, reported := parseDetachedRefreshReport(stdout)
	if reported {
		for _, warning := range report.Warnings {
			c.addWarning(warning)
		}
		if report.Status == gh.RefreshStatusExpired {
			return true, gh.Credential{}, report.Status, report.err()
		}
	}

	current, readErr := c.reloadRefreshable(hostname, username)
	if !reported {
		// The refresher died before reporting, for example because it was killed. Whatever it managed to store is the
		// best we have, so use a stored credential that no longer needs a refresh as if a peer had renewed it.
		if readErr == nil && !accessTokenNeedsRefresh(current, timeNow()) {
			return true, current, gh.RefreshStatusUnnecessary, nil
		}
		err := errors.New("the token refresher exited without reporting a result")
		if runErr != nil {
			err = fmt.Errorf("%w: %w", err, runErr)
		}
		c.warnRefreshFailed(hostname, username, err)
		return true, credential, gh.RefreshStatusFailed, err
	}
	if readErr != nil {
		err := fmt.Errorf("could not read the token after refreshing it: %w", readErr)
		c.warnRefreshFailed(hostname, username, err)
		return true, credential, gh.RefreshStatusFailed, err
	}
	return true, current, report.Status, report.err()
}

// reloadRefreshable reloads the configuration and reads the user's refreshable credential from storage.
func (c *AuthConfig) reloadRefreshable(hostname, username string) (gh.Credential, error) {
	if err := c.reload(); err != nil {
		return gh.Credential{}, fmt.Errorf("could not reload configuration: %w", err)
	}
	credential, _, err := c.refreshableForUser(hostname, username)
	return credential, err
}

// runDetachedRefresher starts DetachedRefreshCommand detached from this process, waits for it to exit, and returns what
// it wrote to its standard output and error. Both are pipes that only this process reads, so the refresher never holds
// on to this process's own output, which a calling harness may be waiting on.
func (c *AuthConfig) runDetachedRefresher(hostname, username string) (stdout, stderr []byte, started bool, err error) {
	cmd := detach.Command(c.detachedRefresher,
		"auth",
		DetachedRefreshCommand,
		"--hostname="+hostname,
		"--user="+username,
		"--command="+c.refreshTelemetryCommand(),
	)
	cmd.Env = append(os.Environ(), inProcessRefreshEnv+"=1", "GH_NO_UPDATE_NOTIFIER=1")
	var stderrBuf bytes.Buffer
	cmd.Stderr = &stderrBuf
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, false, err
	}
	if err := cmd.Start(); err != nil {
		return nil, nil, false, err
	}
	stdout, readErr := io.ReadAll(stdoutPipe)
	waitErr := cmd.Wait()
	return stdout, stderrBuf.Bytes(), true, errors.Join(readErr, waitErr)
}
