package identity

import (
	"github.com/cli/cli/v2/internal/gh"
	idstore "github.com/cli/cli/v2/internal/identity"
	authshared "github.com/cli/cli/v2/pkg/cmd/auth/shared"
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
	"gitEmail",
	"gitName",
	"host",
	"loggedIn",
	"name",
	"sshHost",
}

type identityBindingExport struct {
	Kind string `json:"kind"`
	Path string `json:"path"`
}

type identityExport struct {
	Name       string                  `json:"name"`
	Host       string                  `json:"host"`
	Account    string                  `json:"account"`
	GitName    string                  `json:"gitName"`
	GitEmail   string                  `json:"gitEmail"`
	SSHHost    string                  `json:"sshHost"`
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
		GitName:    id.GitName,
		GitEmail:   id.GitEmail,
		SSHHost:    id.SSHHost,
		LoggedIn:   loggedIn,
		ConfigPath: store.IdentityPath(id.Name),
		Bindings:   exportedBindings,
	}
}

func loggedInUsersForHost(authCfg gh.AuthConfig, host string) []string {
	return authshared.LoggedInUsersForHost(authCfg, host)
}

func activeUserForHost(authCfg gh.AuthConfig, host string) string {
	return authshared.ActiveUserForHost(authCfg, host)
}

func matchLoggedInUser(users []string, candidate string) (string, bool) {
	return authshared.MatchLoggedInUser(users, candidate)
}

func isAccountLoggedIn(authCfg gh.AuthConfig, host, account string) bool {
	return authshared.IsAccountLoggedIn(authCfg, host, account)
}

func pluralize(n int, singular, plural string) string {
	if n == 1 {
		return singular
	}
	return plural
}
