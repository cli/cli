package identity

import (
	"slices"
	"strings"

	"github.com/cli/cli/v2/internal/gh"
	idstore "github.com/cli/cli/v2/internal/identity"
	"github.com/cli/cli/v2/pkg/cmdutil"
)

const (
	statusLoggedIn  = "logged in"
	statusLoggedOut = "logged out"
)

var identityJSONFields = []string{
	"account",
	"bindings",
	"configPath",
	"host",
	"loggedIn",
	"name",
}

type identityBindingExport struct {
	Kind string `json:"kind"`
	Path string `json:"path"`
}

type identityExport struct {
	Name       string                  `json:"name"`
	Host       string                  `json:"host"`
	Account    string                  `json:"account"`
	LoggedIn   bool                    `json:"loggedIn"`
	ConfigPath string                  `json:"configPath"`
	Bindings   []identityBindingExport `json:"bindings"`
}

func (e identityExport) ExportData(fields []string) map[string]any {
	return cmdutil.StructExportData(e, fields)
}

func defaultStoreFunc(f *cmdutil.Factory) func() *idstore.Store {
	return func() *idstore.Store {
		return idstore.NewStore(idstore.StoreOptions{
			GhPath:    f.ExecutablePath,
			GitClient: f.GitClient,
		})
	}
}

func buildIdentityExport(store *idstore.Store, id idstore.Identity, bindings []idstore.Binding, loggedIn bool) identityExport {
	exportedBindings := make([]identityBindingExport, 0, len(bindings))
	for _, b := range bindings {
		exportedBindings = append(exportedBindings, identityBindingExport{
			Kind: string(b.Kind),
			Path: b.Path,
		})
	}
	return identityExport{
		Name:       id.Name,
		Host:       id.Host,
		Account:    id.Account,
		LoggedIn:   loggedIn,
		ConfigPath: store.IdentityPath(id.Name),
		Bindings:   exportedBindings,
	}
}

// matchingHostKeys returns host followed by any distinct known host keys in
// authCfg that match host case-insensitively, sorted deterministically.
func matchingHostKeys(authCfg gh.AuthConfig, host string) []string {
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

// loggedInUsersForHost returns all saved account logins across host and any
// case-equivalent host keys in authCfg, deduplicated case-insensitively
// (preferring the normalized host key's entries first) and sorted
// alphabetically.
func loggedInUsersForHost(authCfg gh.AuthConfig, host string) []string {
	seen := map[string]struct{}{}
	var merged []string
	for _, key := range matchingHostKeys(authCfg, host) {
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

// activeUserForHost returns the active user for host or its first matching
// case-equivalent host key.
func activeUserForHost(authCfg gh.AuthConfig, host string) string {
	for _, key := range matchingHostKeys(authCfg, host) {
		if activeUser, err := authCfg.ActiveUser(key); err == nil && activeUser != "" {
			return activeUser
		}
	}
	return ""
}

func matchLoggedInUser(users []string, candidate string) (string, bool) {
	for _, u := range users {
		if strings.EqualFold(u, candidate) {
			return u, true
		}
	}
	return "", false
}

func isAccountLoggedIn(authCfg gh.AuthConfig, host, account string) bool {
	_, ok := matchLoggedInUser(loggedInUsersForHost(authCfg, host), account)
	return ok
}

func pluralize(n int, singular, plural string) string {
	if n == 1 {
		return singular
	}
	return plural
}
