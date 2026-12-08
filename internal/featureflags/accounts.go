package featureflags

import (
	"cmp"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"slices"
	"strings"

	"github.com/cli/cli/v2/internal/ci"
	"github.com/cli/cli/v2/internal/gh"
	"github.com/cli/cli/v2/internal/ghinstance"
	ghauth "github.com/cli/go-gh/v2/pkg/auth"
)

// ServerURLEnvVar optionally overrides the base URL used for remote feature
// flag requests in development and testing. When set, cache writes are isolated
// in a separate override cache file.
const ServerURLEnvVar = "GH_FEATURE_FLAG_SERVER_URL"

const rpcPath = "/twirp/clientappsfe.identity.v1.ViewerAPI/GetFeatureFlags"

// ActiveEnvTokenVars returns the environment variable names that supply an
// active token for GitHub.com and tenancy hosts.
func ActiveEnvTokenVars() []string {
	return []string{"GH_TOKEN", "GITHUB_TOKEN"}
}

// IsSupportedHost reports whether host supports remote client-side feature flags.
// GitHub.com and GitHub Enterprise Cloud with data residency (*.ghe.com) are supported.
func IsSupportedHost(host string) bool {
	_, ok := normalizeSupportedHost(host)
	return ok
}

func normalizeSupportedHost(host string) (string, bool) {
	trimmed := strings.ToLower(strings.TrimSpace(host))
	if !isValidDNSHostname(trimmed) {
		return "", false
	}
	if trimmed == ghinstance.Default() {
		return ghinstance.Default(), true
	}
	if ghauth.IsTenancy(trimmed) {
		tenant, ok := ghinstance.TenantName(trimmed)
		if !ok || !isValidDNSLabel(tenant) {
			return "", false
		}
		return tenant + ".ghe.com", true
	}
	return "", false
}

// isValidDNSHostname enforces strict RFC 1123 lowercase DNS hostname syntax so
// malformed strings containing paths, whitespace, control characters, or
// invalid labels cannot bypass suffix-based host checks.
func isValidDNSHostname(host string) bool {
	if host == "" || len(host) > 253 {
		return false
	}
	labels := strings.SplitSeq(host, ".")
	for label := range labels {
		if !isValidDNSLabel(label) {
			return false
		}
	}
	return true
}

func isValidDNSLabel(label string) bool {
	if len(label) == 0 || len(label) > 63 {
		return false
	}
	for i := range len(label) {
		c := label[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
		if isAlphaNum {
			continue
		}
		if c == '-' && i > 0 && i < len(label)-1 {
			continue
		}
		return false
	}
	return true
}

// ValidateServerURL validates an override base URL and returns it without
// trailing slashes. Only absolute URLs without embedded credentials, query
// strings, or fragments are accepted. Non-loopback hosts require https; plain
// http is permitted only for loopback hosts (localhost, 127.0.0.0/8, ::1).
func ValidateServerURL(serverURL string) (string, error) {
	baseURL, err := url.Parse(serverURL)
	if err != nil {
		return "", errors.New("feature flag server URL must be an absolute HTTP(S) URL without credentials, query, or fragment")
	}
	isHTTPOrHTTPS := baseURL.Scheme == "http" || baseURL.Scheme == "https"
	hasDisallowedParts := baseURL.User != nil || baseURL.RawQuery != "" || baseURL.ForceQuery || baseURL.Fragment != ""
	if !isHTTPOrHTTPS || baseURL.Hostname() == "" || hasDisallowedParts {
		return "", errors.New("feature flag server URL must be an absolute HTTP(S) URL without credentials, query, or fragment")
	}
	if baseURL.Scheme == "http" && !isLoopbackHost(baseURL.Hostname()) {
		return "", errors.New("feature flag server URL must use https for non-loopback hosts")
	}
	return strings.TrimRight(baseURL.String(), "/"), nil
}

func isLoopbackHost(hostname string) bool {
	if strings.EqualFold(hostname, "localhost") {
		return true
	}
	addr, err := netip.ParseAddr(hostname)
	return err == nil && addr.IsLoopback()
}

// EndpointURL returns the Twirp GetFeatureFlags endpoint URL for host, or for
// serverURLOverride when provided.
func EndpointURL(host, serverURLOverride string) (string, error) {
	if serverURLOverride != "" {
		base, err := ValidateServerURL(serverURLOverride)
		if err != nil {
			return "", err
		}
		return base + rpcPath, nil
	}

	normalized, ok := normalizeSupportedHost(host)
	if !ok {
		return "", fmt.Errorf("host %q does not support remote feature flags", host)
	}
	if normalized == ghinstance.Default() {
		return "https://cafe.github.com" + rpcPath, nil
	}
	tenant, _ := ghinstance.TenantName(normalized)
	return fmt.Sprintf("https://cafe.%s.ghe.com%s", tenant, rpcPath), nil
}

// IsCI reports whether the environment indicates a CI/CD execution context
// where remote feature flag lookups should be skipped.
func IsCI(lookupEnv func(string) (string, bool)) bool {
	return ci.IsCIWithEnv(lookupEnv) || ci.IsGitHubActionsWithEnv(lookupEnv)
}

// HasActiveEnvToken reports whether an environment variable supplies a token
// for GitHub.com or tenancy hosts, which excludes active-account remote lookup.
func HasActiveEnvToken(lookupEnv func(string) (string, bool)) bool {
	for _, key := range ActiveEnvTokenVars() {
		if v, ok := lookupEnv(key); ok && v != "" {
			return true
		}
	}
	return false
}

// ResolvedAccounts describes eligible accounts discovered solely from in-memory
// configuration and environment variables, without touching the OS keyring.
type ResolvedAccounts struct {
	ActiveHost string
	// ActiveConfigHost is the exact hostname key used for host-scoped `gh`
	// config lookups (for example, api.acme.ghe.com when hosts.yml is keyed
	// under that hostname), avoiding bypass of host-level overrides when
	// ActiveHost is normalized.
	ActiveConfigHost string
	ActiveAccount    *AccountKey
	AnyAccounts      []AccountKey
	// RawHosts maps each normalized AccountKey back to the exact hostname key
	// stored in hosts.yml so background credential lookup matches non-normalized
	// host entries as well as canonical ones.
	RawHosts map[AccountKey]string
}

// RawHostFor returns the original hosts.yml hostname key for acct, falling back
// to acct.Host when no separate raw host was recorded.
func (r ResolvedAccounts) RawHostFor(acct AccountKey) string {
	if raw := r.RawHosts[acct]; raw != "" {
		return raw
	}
	return acct.Host
}

// ResolveAccounts discovers eligible GitHub.com and tenancy accounts from cfg
// without reading credentials from the OS keyring.
func ResolveAccounts(cfg gh.Config, lookupEnv func(string) (string, bool)) ResolvedAccounts {
	if cfg == nil {
		return ResolvedAccounts{}
	}

	authCfg := cfg.Authentication()
	rawDefaultHost, _ := authCfg.DefaultHost()
	trimmedDefaultHost := strings.TrimSpace(rawDefaultHost)
	activeHost := strings.ToLower(trimmedDefaultHost)
	if normalizedDefault, ok := normalizeSupportedHost(rawDefaultHost); ok {
		activeHost = normalizedDefault
	}

	result := ResolvedAccounts{
		ActiveHost:       activeHost,
		ActiveConfigHost: trimmedDefaultHost,
		RawHosts:         make(map[AccountKey]string),
	}

	seen := make(map[AccountKey]struct{})
	addAccount := func(host, rawHost, user string) {
		user = strings.TrimSpace(user)
		if host == "" || user == "" {
			return
		}
		key := AccountKey{Host: host, User: user}
		if _, exists := seen[key]; exists {
			return
		}
		seen[key] = struct{}{}
		result.AnyAccounts = append(result.AnyAccounts, key)
		if rawHost != "" {
			result.RawHosts[key] = rawHost
		}
	}

	if !HasActiveEnvToken(lookupEnv) {
		if normalizedActive, ok := normalizeSupportedHost(rawDefaultHost); ok {
			// Check the exact raw default host key first so non-normalized hosts.yml
			// entries (such as api.acme.ghe.com) preserve their exact config key.
			resolvedRawHost := trimmedDefaultHost
			user, err := authCfg.ActiveUser(trimmedDefaultHost)
			if (err != nil || strings.TrimSpace(user) == "") && trimmedDefaultHost != normalizedActive {
				user, err = authCfg.ActiveUser(normalizedActive)
				if err == nil && strings.TrimSpace(user) != "" {
					resolvedRawHost = normalizedActive
				}
			}
			if err == nil && strings.TrimSpace(user) != "" {
				acct := AccountKey{Host: normalizedActive, User: strings.TrimSpace(user)}
				result.ActiveAccount = &acct
				result.ActiveConfigHost = resolvedRawHost
				addAccount(acct.Host, resolvedRawHost, acct.User)
			}
		}
	}

	for _, rawHost := range authCfg.Hosts() {
		normalized, ok := normalizeSupportedHost(rawHost)
		if !ok {
			continue
		}
		lookupHost := rawHost
		users := authCfg.UsersForHost(rawHost)
		if len(users) == 0 && rawHost != normalized {
			users = authCfg.UsersForHost(normalized)
			if len(users) > 0 {
				lookupHost = normalized
			}
		}
		if len(users) > 0 {
			for _, user := range users {
				addAccount(normalized, lookupHost, user)
			}
			continue
		}
		// Fall back to the host-level active user for single-user configs without a users map.
		if user, err := authCfg.ActiveUser(rawHost); err == nil && strings.TrimSpace(user) != "" {
			addAccount(normalized, rawHost, user)
		} else if rawHost != normalized {
			if user, err := authCfg.ActiveUser(normalized); err == nil && strings.TrimSpace(user) != "" {
				addAccount(normalized, normalized, user)
			}
		}
	}

	slices.SortFunc(result.AnyAccounts, func(a, b AccountKey) int {
		if c := cmp.Compare(a.Host, b.Host); c != 0 {
			return c
		}
		return cmp.Compare(a.User, b.User)
	})

	return result
}
