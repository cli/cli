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
	CacheBlobs bool                  // retain newly downloaded blobs in BlobCache (for subsequent install plans)
	OnProgress func(done, total int) // called after each skill is installed
}

// Result tracks what was installed.
type Result struct {
	Installed []string
	Dir       string
	Warnings  []string
}

type fileWriteTarget struct {
	skillIdx  int
	filePath  string
	relPath   string
	destPath  string
	pathErr   error
	isSkillMD bool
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

	if opts.OnProgress != nil {
		opts.OnProgress(0, total)
	}

	// Phase 1: Ensure every skill's file list is populated. Skills discovered
	// via recursive repository tree or 1-level GraphQL path lookup already carry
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

	// Phase 2: Stream unique blobs through a byte-bounded download/write
	// pipeline so each blob is written to every destination referencing its SHA
	// as soon as it arrives and released without retaining all blobs in memory.
	if total == 1 {
		if opts.OnProgress != nil {
			defer opts.OnProgress(1, 1)
		}
		skill := opts.Skills[0]
		if skillErrs[0] == nil {
			streamInstallSkills(opts, opts.Skills, skillFiles, skillErrs, targetDir, nil)
		}
		if skillErrs[0] != nil {
			return nil, fmt.Errorf("failed to install skill %q: %w", skill.InstallName(), skillErrs[0])
		}
		var warnings []string
		if err := lockfile.RecordInstall(opts.Host, skill.InstallName(), opts.Owner, opts.Repo, skill.Path+"/SKILL.md", skill.TreeSHA, opts.PinnedRef); err != nil {
			warnings = append(warnings, fmt.Sprintf("could not record install for %s: %v", skill.InstallName(), err))
		}
		return &Result{Installed: []string{skill.InstallName()}, Dir: targetDir, Warnings: warnings}, nil
	}

	var done atomic.Int32
	onSkillDone := func() {
		if opts.OnProgress != nil {
			opts.OnProgress(int(done.Add(1)), total)
		}
	}
	streamInstallSkills(opts, opts.Skills, skillFiles, skillErrs, targetDir, onSkillDone)

	var installed []string
	var records []lockfile.InstallRecord
	var warnings []string
	var firstErr error
	for i, skill := range opts.Skills {
		if skillErrs[i] != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("failed to install skill %q: %w", skill.InstallName(), skillErrs[i])
			}
			continue
		}
		installed = append(installed, skill.InstallName())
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

	// Phase 3: Record all installed skills in a single lockfile transaction.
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

	skillErrs := make([]error, 1)
	streamInstallSkills(opts, []discovery.Skill{skill}, [][]discovery.SkillFile{files}, skillErrs, baseDir, nil)
	return skillErrs[0]
}

// streamInstallSkills downloads each unique blob through a byte-bounded
// pipeline and writes all destination files referencing that SHA immediately
// upon arrival so downloaded bytes are released instead of buffered in full.
func streamInstallSkills(opts *Options, skills []discovery.Skill, skillFiles [][]discovery.SkillFile, skillErrs []error, baseDir string, onSkillDone func()) {
	total := len(skills)
	remaining := make([]atomic.Int32, total)
	targetsBySHA := make(map[string][]fileWriteTarget)
	createdDirs := make(map[string]bool, total)
	var allFiles []discovery.SkillFile

	for i, skill := range skills {
		if skillErrs[i] != nil {
			if onSkillDone != nil {
				onSkillDone()
			}
			continue
		}

		// Use skill.Name (not InstallName) for a flat directory layout.
		skillDir := filepath.Join(baseDir, skill.Name)
		if err := os.MkdirAll(skillDir, 0o755); err != nil {
			skillErrs[i] = fmt.Errorf("could not create directory %s: %w", skillDir, err)
			if onSkillDone != nil {
				onSkillDone()
			}
			continue
		}
		createdDirs[skillDir] = true

		safeSkillDir, err := safepaths.ParseAbsolute(skillDir)
		if err != nil {
			skillErrs[i] = fmt.Errorf("could not resolve skill directory path: %w", err)
			if onSkillDone != nil {
				onSkillDone()
			}
			continue
		}

		files := skillFiles[i]
		if len(files) == 0 {
			if onSkillDone != nil {
				onSkillDone()
			}
			continue
		}

		var pendingCount int32
		for _, file := range files {
			if file.SHA == "" {
				if skillErrs[i] == nil {
					skillErrs[i] = fmt.Errorf("could not fetch %s: missing blob %s", file.Path, file.SHA)
				}
				continue
			}

			relPath := strings.TrimPrefix(file.Path, skill.Path+"/")
			var destPath string
			var pathErr error
			safeDest, joinErr := safeSkillDir.Join(relPath)
			if joinErr != nil {
				if _, ok := errors.AsType[safepaths.PathTraversalError](joinErr); ok {
					pathErr = fmt.Errorf("blocked path traversal in %q", relPath)
				} else {
					pathErr = fmt.Errorf("could not resolve destination path: %w", joinErr)
				}
			} else {
				destPath = safeDest.String()
			}

			targetsBySHA[file.SHA] = append(targetsBySHA[file.SHA], fileWriteTarget{
				skillIdx:  i,
				filePath:  file.Path,
				relPath:   relPath,
				destPath:  destPath,
				pathErr:   pathErr,
				isSkillMD: filepath.Base(relPath) == "SKILL.md",
			})
			allFiles = append(allFiles, file)
			pendingCount++
		}

		if pendingCount == 0 {
			if onSkillDone != nil {
				onSkillDone()
			}
			continue
		}
		remaining[i].Store(pendingCount)
	}

	if len(allFiles) == 0 {
		return
	}

	var dirMu sync.Mutex
	var errMu sync.Mutex

	recordSkillErr := func(idx int, err error) {
		errMu.Lock()
		if skillErrs[idx] == nil {
			skillErrs[idx] = err
		}
		errMu.Unlock()
	}

	ensureDir := func(dir string) error {
		dirMu.Lock()
		if createdDirs[dir] {
			dirMu.Unlock()
			return nil
		}
		dirMu.Unlock()

		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("could not create directory: %w", err)
		}

		dirMu.Lock()
		createdDirs[dir] = true
		dirMu.Unlock()
		return nil
	}

	discovery.FetchBlobsFunc(opts.Client, opts.Host, opts.Owner, opts.Repo, allFiles, opts.BlobCache, opts.CacheBlobs, func(sha string, rawBytes []byte, fetchErr error) {
		targets := targetsBySHA[sha]
		for _, t := range targets {
			var writeErr error
			switch {
			case fetchErr != nil:
				writeErr = fmt.Errorf("could not fetch %s: %w", t.filePath, fetchErr)
			case t.pathErr != nil:
				writeErr = t.pathErr
			default:
				if err := ensureDir(filepath.Dir(t.destPath)); err != nil {
					writeErr = err
				} else {
					// Install path: the blob is written to disk verbatim, so the
					// raw bytes must be preserved.
					data := rawBytes
					if t.isSkillMD {
						skill := skills[t.skillIdx]
						injected, err := frontmatter.InjectGitHubMetadata(string(rawBytes), opts.Host, opts.Owner, opts.Repo, opts.RepoID, opts.Ref, skill.TreeSHA, opts.PinnedRef, skill.Path)
						if err != nil {
							writeErr = fmt.Errorf("could not inject metadata: %w", err)
						} else {
							data = []byte(injected)
						}
					}
					if writeErr == nil {
						if err := os.WriteFile(t.destPath, data, 0o644); err != nil {
							writeErr = fmt.Errorf("could not write %s: %w", t.destPath, err)
						}
					}
				}
			}
			if writeErr != nil {
				recordSkillErr(t.skillIdx, writeErr)
			}
			if remaining[t.skillIdx].Add(-1) == 0 && onSkillDone != nil {
				onSkillDone()
			}
		}
	})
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
