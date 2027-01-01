package identity

import (
	idstore "github.com/cli/cli/v2/internal/identity"
	"github.com/cli/cli/v2/pkg/cmdutil"
)

const (
	statusLoggedIn  = idstore.StatusLoggedIn
	statusLoggedOut = idstore.StatusLoggedOut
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
