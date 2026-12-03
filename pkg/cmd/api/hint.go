package api

import (
	"net/url"
	"regexp"
	"strings"
	"time"

	fd "github.com/cli/cli/v2/internal/featuredetection"
	"github.com/cli/cli/v2/internal/ghrepo"
	eventShared "github.com/cli/cli/v2/pkg/cmd/event/shared"
	ghauth "github.com/cli/go-gh/v2/pkg/auth"
)

var pullRequestPathRE = regexp.MustCompile(`^/?repos/([^/?#]+)/([^/?#]+)/pulls/(\d+)(?:[/?#].*)?$`)

// printEventListenHint points agents at `gh event listen` after a successful read of a pull request REST endpoint,
// because agents tend to poll such endpoints when asked to wait for a pull request to change.
func printEventListenHint(opts *ApiOptions, host, method, requestPath string) {
	if opts.InvokingAgent == "" || !strings.EqualFold(method, "GET") {
		return
	}
	if strings.Contains(requestPath, "://") {
		// An absolute URL, such as the api_url of an event, decides the host on its own.
		u, err := url.Parse(requestPath)
		if err != nil {
			return
		}
		host, requestPath = ghauth.NormalizeHostname(u.Hostname()), strings.TrimPrefix(u.Path, "/api/v3")
	}
	m := pullRequestPathRE.FindStringSubmatch(requestPath)
	if m == nil {
		return
	}
	if opts.Detector == nil {
		client, err := opts.FactoryHttpClient()
		if err != nil {
			return
		}
		opts.Detector = fd.NewCachedDetector(client, host, time.Hour*24)
	}
	repo := ghrepo.NewWithHost(m[1], m[2], host)
	eventShared.PrintListenHint(opts.IO.ErrOut, opts.Detector, ghrepo.GenerateRepoURL(repo, "pull/%s", m[3]))
}
