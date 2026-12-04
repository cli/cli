package extensions

import (
	"io"

	"github.com/cli/cli/v2/internal/ghrepo"
)

type ExtTemplateType int

const (
	GitTemplateType      ExtTemplateType = 0
	GoBinTemplateType    ExtTemplateType = 1
	OtherBinTemplateType ExtTemplateType = 2
)

// CreateOptions holds the optional settings for ExtensionManager.Create.
type CreateOptions struct {
	// HashAlgorithm is the Git object hash algorithm of the extension repository (e.g. "sha1" or "sha256").
	// When empty, git's default is used.
	HashAlgorithm string
}

// CreateOption sets an optional setting for ExtensionManager.Create.
type CreateOption func(*CreateOptions)

// WithHashAlgorithm sets the Git object hash algorithm of the extension repository.
func WithHashAlgorithm(algorithm string) CreateOption {
	return func(o *CreateOptions) {
		o.HashAlgorithm = algorithm
	}
}

//go:generate moq -rm -out extension_mock.go . Extension
type Extension interface {
	Name() string // Extension Name without gh-
	Path() string // Path to executable
	URL() string
	CurrentVersion() string
	LatestVersion() string
	IsPinned() bool
	UpdateAvailable() bool
	IsBinary() bool
	IsLocal() bool
	Owner() string
}

//go:generate moq -rm -out manager_mock.go . ExtensionManager
type ExtensionManager interface {
	List() []Extension
	Install(ghrepo.Interface, string) error
	InstallLocal(dir string) error
	Upgrade(name string, force bool) error
	Remove(name string) error
	Dispatch(args []string, stdin io.Reader, stdout, stderr io.Writer) (bool, error)
	Create(name string, tmplType ExtTemplateType, opts ...CreateOption) error
	EnableDryRunMode()
	UpdateDir(name string) string
}
