package installer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/cli/cli/v2/api"
	"github.com/cli/cli/v2/git"
	"github.com/cli/cli/v2/internal/safepaths"
	"github.com/cli/cli/v2/internal/skills/discovery"
	"github.com/cli/cli/v2/internal/skills/frontmatter"
	"github.com/cli/cli/v2/internal/skills/lockfile"
	"github.com/cli/cli/v2/internal/skills/registry"
)

const (
	// maxTreeConcurrency limits parallel subtree requests when skill file lists
	// were not already populated during discovery.
	maxTreeConcurrency = 10

	// maxWriteConcurrency limits parallel local filesystem writes.
	maxWriteConcurrency = 16
)

// Options configures an installation.
type Options struct {
	Host       string // GitHub API hostname
	Owner      string
	Repo       string
	RepoID     int64  // immutable GitHub repository ID (0 if unknown)
	Ref        string // resolved ref name
	SHA        string // resolved commit SHA
	PinnedRef  string // user-supplied --pin value (empty if unpinned)
	Skills     []discovery.Skill
	AgentHost  *registry.AgentHost
	Scope      registry.Scope
	Dir        string // explicit target directory (overrides AgentHost+Scope)
	GitRoot    string // git repository root (for project scope)
	HomeDir    string // user home directory (for user scope)
	Client     *api.Client
	BlobCache  *discovery.BlobCache  // optional shared cache of verified raw blobs
	OnProgress func(done, total int) // called after each skill is installed
}

// Result tracks what was installed.
type Result struct {
	Installed []string
	Dir       string
	Warnings  []string
}

type skillResult struct {
	name string
	err  error
}

// Install fetches and writes skills to the target directory.
func Install(opts *Options) (*Result, error) {
	targetDir := opts.Dir
	if targetDir == "" {
		if opts.AgentHost == nil {
			return nil, fmt.Errorf("either Dir or AgentHost must be specified")
		}
		var err error
		targetDir, err = opts.AgentHost.InstallDir(opts.Scope, opts.GitRoot, opts.HomeDir)
		if err != nil {
			return nil, err
		}
	}

	total := len(opts.Skills)
	if total == 0 {
		return &Result{Dir: targetDir}, nil
	}

	cache := opts.BlobCache
	if cache == nil {
		cache = discovery.NewBlobCache()
	}

	if opts.OnProgress != nil {
		opts.OnProgress(0, total)
	}

	// Phase 1: Ensure every skill's file list is populated. Skills discovered
	// via recursive repository tree or 2-level GraphQL path lookup already carry
	// Files and require zero additional tree requests.
	skillFiles := make([][]discovery.SkillFile, total)
	skillErrs := make([]error, total)
	var needTree []int
	for i, skill := range opts.Skills {
		if len(skill.Files) > 0 {
			skillFiles[i] = skill.Files
		} else {
			needTree = append(needTree, i)
		}
	}

	if len(needTree) == 1 {
		i := needTree[0]
		files, err := discovery.DiscoverSkillFiles(opts.Client, opts.Host, opts.Owner, opts.Repo, opts.Skills[i].TreeSHA, opts.Skills[i].Path)
		if err != nil {
			skillErrs[i] = fmt.Errorf("could not list skill files: %w", err)
		} else {
			skillFiles[i] = files
		}
	} else if len(needTree) > 1 {
		treeJobs := make(chan int, len(needTree))
		for _, idx := range needTree {
			treeJobs <- idx
		}
		close(treeJobs)

		var treeWG sync.WaitGroup
		workers := min(maxTreeConcurrency, len(needTree))
		for range workers {
			treeWG.Go(func() {
				for i := range treeJobs {
					s := opts.Skills[i]
					files, err := discovery.DiscoverSkillFiles(opts.Client, opts.Host, opts.Owner, opts.Repo, s.TreeSHA, s.Path)
					if err != nil {
						skillErrs[i] = fmt.Errorf("could not list skill files: %w", err)
					} else {
						skillFiles[i] = files
					}
				}
			})
		}
		treeWG.Wait()
	}

	// Phase 2: Batch-fetch all unique blobs across all skills in one pass.
	var allFiles []discovery.SkillFile
	for i, files := range skillFiles {
		if skillErrs[i] == nil {
			allFiles = append(allFiles, files...)
		}
	}
	blobs, blobErrs := discovery.FetchBlobs(opts.Client, opts.Host, opts.Owner, opts.Repo, allFiles, cache)

	// Phase 3: Write skill files to disk.
	if total == 1 {
		if opts.OnProgress != nil {
			defer opts.OnProgress(1, 1)
		}
		skill := opts.Skills[0]
		err := skillErrs[0]
		if err == nil {
			err = writeSkillFiles(opts, skill, skillFiles[0], blobs, blobErrs, targetDir)
		}
		if err != nil {
			return nil, fmt.Errorf("failed to install skill %q: %w", skill.InstallName(), err)
		}
		var warnings []string
		if err := lockfile.RecordInstall(opts.Host, skill.InstallName(), opts.Owner, opts.Repo, skill.Path+"/SKILL.md", skill.TreeSHA, opts.PinnedRef); err != nil {
			warnings = append(warnings, fmt.Sprintf("could not record install for %s: %v", skill.InstallName(), err))
		}
		return &Result{Installed: []string{skill.InstallName()}, Dir: targetDir, Warnings: warnings}, nil
	}

	results := make([]skillResult, total)
	writeJobs := make(chan int, total)
	for i := range total {
		writeJobs <- i
	}
	close(writeJobs)

	var writeWG sync.WaitGroup
	var done atomic.Int32
	workers := min(maxWriteConcurrency, total)
	for range workers {
		writeWG.Go(func() {
			for i := range writeJobs {
				s := opts.Skills[i]
				err := skillErrs[i]
				if err == nil {
					err = writeSkillFiles(opts, s, skillFiles[i], blobs, blobErrs, targetDir)
				}
				results[i] = skillResult{name: s.InstallName(), err: err}
				if opts.OnProgress != nil {
					opts.OnProgress(int(done.Add(1)), total)
				}
			}
		})
	}
	writeWG.Wait()

	var installed []string
	var records []lockfile.InstallRecord
	var warnings []string
	var firstErr error
	for i, r := range results {
		if r.err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("failed to install skill %q: %w", r.name, r.err)
			}
			continue
		}
		installed = append(installed, r.name)
		skill := opts.Skills[i]
		records = append(records, lockfile.InstallRecord{
			Host:      opts.Host,
			SkillName: skill.InstallName(),
			Owner:     opts.Owner,
			Repo:      opts.Repo,
			SkillPath: skill.Path + "/SKILL.md",
			TreeSHA:   skill.TreeSHA,
			PinnedRef: opts.PinnedRef,
		})
	}

	// Phase 4: Record all installed skills in a single lockfile transaction.
	if len(records) > 0 {
		if err := lockfile.RecordInstalls(records); err != nil {
			for _, rec := range records {
				warnings = append(warnings, fmt.Sprintf("could not record install for %s: %v", rec.SkillName, err))
			}
		}
	}

	if firstErr != nil {
		return &Result{Installed: installed, Dir: targetDir, Warnings: warnings}, firstErr
	}

	return &Result{Installed: installed, Dir: targetDir, Warnings: warnings}, nil
}

// LocalOptions configures a local directory installation.
type LocalOptions struct {
	SourceDir string
	Skills    []discovery.Skill
	AgentHost *registry.AgentHost
	Scope     registry.Scope
	Dir       string
	GitRoot   string
	HomeDir   string
}

// InstallLocal copies skills from a local directory to the target install location.
func InstallLocal(opts *LocalOptions) (*Result, error) {
	targetDir := opts.Dir
	if targetDir == "" {
		if opts.AgentHost == nil {
			return nil, fmt.Errorf("either Dir or AgentHost must be specified")
		}
		var err error
		targetDir, err = opts.AgentHost.InstallDir(opts.Scope, opts.GitRoot, opts.HomeDir)
		if err != nil {
			return nil, err
		}
	}

	if len(opts.Skills) <= 1 {
		var installed []string
		for _, skill := range opts.Skills {
			if err := installLocalSkill(opts.SourceDir, skill, targetDir); err != nil {
				return nil, fmt.Errorf("failed to install skill %q: %w", skill.InstallName(), err)
			}
			installed = append(installed, skill.InstallName())
		}
		return &Result{Installed: installed, Dir: targetDir}, nil
	}

	errs := make([]error, len(opts.Skills))
	jobs := make(chan int, len(opts.Skills))
	for i := range opts.Skills {
		jobs <- i
	}
	close(jobs)

	var wg sync.WaitGroup
	workers := min(maxWriteConcurrency, len(opts.Skills))
	for range workers {
		wg.Go(func() {
			for i := range jobs {
				errs[i] = installLocalSkill(opts.SourceDir, opts.Skills[i], targetDir)
			}
		})
	}
	wg.Wait()

	installed := make([]string, 0, len(opts.Skills))
	for i, skill := range opts.Skills {
		if errs[i] != nil {
			return nil, fmt.Errorf("failed to install skill %q: %w", skill.InstallName(), errs[i])
		}
		installed = append(installed, skill.InstallName())
	}

	return &Result{Installed: installed, Dir: targetDir}, nil
}

func installLocalSkill(sourceRoot string, skill discovery.Skill, baseDir string) error {
	// Use skill.Name (not InstallName) so skills are always installed flat.
	// Most agent clients only discover immediate subdirectories of their
	// skills folder and do not find skills nested under namespace directories.
	skillDir := filepath.Join(baseDir, skill.Name)
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		return fmt.Errorf("could not create directory %s: %w", skillDir, err)
	}

	srcDir := filepath.Join(sourceRoot, filepath.FromSlash(skill.Path))
	absSource, err := filepath.Abs(srcDir)
	if err != nil {
		return fmt.Errorf("could not resolve source path: %w", err)
	}

	safeSkillDir, err := safepaths.ParseAbsolute(skillDir)
	if err != nil {
		return fmt.Errorf("could not resolve target path: %w", err)
	}

	return filepath.WalkDir(srcDir, func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if d.IsDir() {
			return nil
		}

		relPath, err := filepath.Rel(srcDir, p)
		if err != nil {
			return err
		}

		// Defensive: filepath.WalkDir cannot produce traversal paths, but we
		// guard against it in case the walk input is ever changed.
		safeDest, err := safeSkillDir.Join(relPath)
		if err != nil {
			if _, ok := errors.AsType[safepaths.PathTraversalError](err); ok {
				return fmt.Errorf("blocked path traversal in %q", relPath)
			}
			return fmt.Errorf("could not resolve destination path: %w", err)
		}
		destPath := safeDest.String()

		if dir := filepath.Dir(destPath); dir != skillDir {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return fmt.Errorf("could not create directory: %w", err)
			}
		}

		content, err := os.ReadFile(p)
		if err != nil {
			return fmt.Errorf("could not read %s: %w", p, err)
		}

		if filepath.Base(relPath) == "SKILL.md" {
			injected, injectErr := frontmatter.InjectLocalMetadata(string(content), absSource)
			if injectErr != nil {
				return fmt.Errorf("could not inject metadata: %w", injectErr)
			}
			content = []byte(injected)
		}

		return os.WriteFile(destPath, content, 0o644)
	})
}

func installSkill(opts *Options, skill discovery.Skill, baseDir string) error {
	files := skill.Files
	if len(files) == 0 {
		var err error
		files, err = discovery.DiscoverSkillFiles(opts.Client, opts.Host, opts.Owner, opts.Repo, skill.TreeSHA, skill.Path)
		if err != nil {
			return fmt.Errorf("could not list skill files: %w", err)
		}
	}

	blobs, blobErrs := discovery.FetchBlobs(opts.Client, opts.Host, opts.Owner, opts.Repo, files, opts.BlobCache)
	return writeSkillFiles(opts, skill, files, blobs, blobErrs, baseDir)
}

func writeSkillFiles(opts *Options, skill discovery.Skill, files []discovery.SkillFile, blobs map[string][]byte, blobErrs map[string]error, baseDir string) error {
	// Use skill.Name (not InstallName) for a flat directory layout.
	skillDir := filepath.Join(baseDir, skill.Name)
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		return fmt.Errorf("could not create directory %s: %w", skillDir, err)
	}

	safeSkillDir, err := safepaths.ParseAbsolute(skillDir)
	if err != nil {
		return fmt.Errorf("could not resolve skill directory path: %w", err)
	}

	type preparedWrite struct {
		destPath string
		relPath  string
		rawBytes []byte
	}
	prepared := make([]preparedWrite, 0, len(files))
	createdDirs := map[string]bool{skillDir: true}

	for _, file := range files {
		if fetchErr, ok := blobErrs[file.SHA]; ok {
			return fmt.Errorf("could not fetch %s: %w", file.Path, fetchErr)
		}
		rawBytes, ok := blobs[file.SHA]
		if !ok {
			return fmt.Errorf("could not fetch %s: missing blob %s", file.Path, file.SHA)
		}

		relPath := strings.TrimPrefix(file.Path, skill.Path+"/")

		safeDest, err := safeSkillDir.Join(relPath)
		if err != nil {
			if _, ok := errors.AsType[safepaths.PathTraversalError](err); ok {
				return fmt.Errorf("blocked path traversal in %q", relPath)
			}
			return fmt.Errorf("could not resolve destination path: %w", err)
		}
		destPath := safeDest.String()

		if dir := filepath.Dir(destPath); !createdDirs[dir] {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return fmt.Errorf("could not create directory: %w", err)
			}
			createdDirs[dir] = true
		}

		prepared = append(prepared, preparedWrite{
			destPath: destPath,
			relPath:  relPath,
			rawBytes: rawBytes,
		})
	}

	writeOne := func(pw preparedWrite) error {
		// Install path: the blob is written to disk verbatim, so the raw bytes
		// must be preserved.
		data := pw.rawBytes
		if filepath.Base(pw.relPath) == "SKILL.md" {
			injected, err := frontmatter.InjectGitHubMetadata(string(pw.rawBytes), opts.Host, opts.Owner, opts.Repo, opts.RepoID, opts.Ref, skill.TreeSHA, opts.PinnedRef, skill.Path)
			if err != nil {
				return fmt.Errorf("could not inject metadata: %w", err)
			}
			data = []byte(injected)
		}

		if err := os.WriteFile(pw.destPath, data, 0o644); err != nil {
			return fmt.Errorf("could not write %s: %w", pw.destPath, err)
		}
		return nil
	}

	if len(prepared) <= 8 {
		for _, pw := range prepared {
			if err := writeOne(pw); err != nil {
				return err
			}
		}
		return nil
	}

	writeErrs := make([]error, len(prepared))
	jobs := make(chan int, len(prepared))
	for i := range prepared {
		jobs <- i
	}
	close(jobs)

	var wg sync.WaitGroup
	workers := min(maxWriteConcurrency, len(prepared))
	for range workers {
		wg.Go(func() {
			for i := range jobs {
				writeErrs[i] = writeOne(prepared[i])
			}
		})
	}
	wg.Wait()

	for _, err := range writeErrs {
		if err != nil {
			return err
		}
	}

	return nil
}

// ResolveGitRoot returns the git repository root using the provided client,
// falling back to the current working directory on error.
func ResolveGitRoot(gc *git.Client) string {
	if gc != nil && gc.RepoDir != "" {
		return gc.RepoDir
	}
	if gc != nil {
		if root, err := gc.ToplevelDir(context.Background()); err == nil {
			return root
		}
	}
	if cwd, err := os.Getwd(); err == nil {
		return cwd
	}
	return ""
}

// ResolveHomeDir returns the user's home directory, or "" on error.
func ResolveHomeDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return home
}
