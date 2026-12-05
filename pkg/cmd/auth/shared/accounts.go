package shared

import (
	"slices"
	"strings"

	"github.com/cli/cli/v2/internal/gh"
)

// MatchingHostKeys returns host followed by any distinct known host keys in
// authCfg that match host case-insensitively, sorted deterministically.
func MatchingHostKeys(authCfg gh.AuthConfig, host string) []string {
	var extras []string
	seen := map[string]struct{}{host: {}}
	for _, known := range authCfg.Hosts() {
		if _, exists := seen[known]; exists {
			continue
		}
		if strings.EqualFold(known, host) {
			seen[known] = struct{}{}
			extras = append(extras, known)
		}
	}
	slices.Sort(extras)
	return append([]string{host}, extras...)
}

// LoggedInUsersForHost returns all saved account logins across host and any
// case-equivalent host keys in authCfg, deduplicated case-insensitively
// (preferring the normalized host key's entries first) and sorted
// alphabetically.
func LoggedInUsersForHost(authCfg gh.AuthConfig, host string) []string {
	seen := map[string]struct{}{}
	var merged []string
	for _, key := range MatchingHostKeys(authCfg, host) {
		users := slices.Clone(authCfg.UsersForHost(key))
		slices.Sort(users)
		for _, u := range users {
			lower := strings.ToLower(u)
			if _, exists := seen[lower]; exists {
				continue
			}
			seen[lower] = struct{}{}
			merged = append(merged, u)
		}
	}
	slices.Sort(merged)
	return merged
}

// ActiveUserForHost returns the active user for host or its first matching
// case-equivalent host key.
func ActiveUserForHost(authCfg gh.AuthConfig, host string) string {
	for _, key := range MatchingHostKeys(authCfg, host) {
		if activeUser, err := authCfg.ActiveUser(key); err == nil && activeUser != "" {
			return activeUser
		}
	}
	return ""
}

// MatchLoggedInUser finds candidate in users case-insensitively and returns
// the canonical stored login.
func MatchLoggedInUser(users []string, candidate string) (string, bool) {
	for _, u := range users {
		if strings.EqualFold(u, candidate) {
			return u, true
		}
	}
	return "", false
}

// IsAccountLoggedIn reports whether account is currently saved on host (or any
// case-equivalent host key in authCfg).
func IsAccountLoggedIn(authCfg gh.AuthConfig, host, account string) bool {
	_, ok := MatchLoggedInUser(LoggedInUsersForHost(authCfg, host), account)
	return ok
}
