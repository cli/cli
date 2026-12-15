package discovery

import (
	"crypto/sha1" //nolint:gosec // Git blob object IDs use SHA-1 by specification.
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/cli/cli/v2/api"
	"github.com/cli/cli/v2/internal/safeurl"
	"github.com/cli/cli/v2/internal/skills/frontmatter"
)

const (
	// gqlMaxBlobSize is safely below GitHub GraphQL Blob.text's 512,000-byte
	// truncation limit so large files go straight to REST without a wasted round trip.
	gqlMaxBlobSize = 450 * 1024

	// gqlMaxBlobsPerBatch caps the number of blob aliases in one GraphQL query.
	// A batch of 80 blobs costs 1 GraphQL rate-limit point while keeping per-query
	// server latency low.
	gqlMaxBlobsPerBatch = 80

	// gqlMaxBytesPerBatch bounds the estimated raw payload per GraphQL batch so
	// balanced batches finish in a single HTTP/2 wave without stragglers.
	gqlMaxBytesPerBatch = 768 * 1024

	// gqlUnknownBlobSizeEstimate is GitHub GraphQL's Blob.text truncation
	// ceiling (512,000 bytes, rounded up to 512 KiB). Used when a blob's size
	// is unknown (0) so GraphQL batches and in-flight byte reservations do not
	// underestimate buffered response text.
	gqlUnknownBlobSizeEstimate = 512 * 1024

	// gqlMaxConcurrency limits parallel GraphQL batch requests over HTTP/2.
	gqlMaxConcurrency = 16

	// restMaxConcurrency limits parallel REST blob requests over HTTP/2.
	restMaxConcurrency = 16

	// defaultBlobCacheMaxBytes bounds in-memory BlobCache retention so large
	// installations cannot exhaust memory.
	defaultBlobCacheMaxBytes = 16 * 1024 * 1024

	// maxBufferedBlobBytes bounds total estimated in-flight blob bytes across
	// concurrent download workers during streaming installs.
	maxBufferedBlobBytes = 16 * 1024 * 1024
)

// knownBinaryExts are file extensions whose Git blobs are almost certainly
// binary (so GraphQL Blob.text would return null). Routing them directly to
// REST lets them download in parallel with GraphQL batches instead of waiting
// for a fallback round trip.
var knownBinaryExts = map[string]struct{}{
	".png": {}, ".jpg": {}, ".jpeg": {}, ".gif": {}, ".webp": {}, ".ico": {},
	".bmp": {}, ".tif": {}, ".tiff": {}, ".pdf": {}, ".zip": {}, ".gz": {},
	".tgz": {}, ".tar": {}, ".bz2": {}, ".xz": {}, ".7z": {}, ".woff": {},
	".woff2": {}, ".ttf": {}, ".otf": {}, ".eot": {}, ".exe": {}, ".dll": {},
	".so": {}, ".dylib": {}, ".wasm": {}, ".mp4": {}, ".mov": {}, ".webm": {},
	".mp3": {}, ".wav": {}, ".ogg": {}, ".pyc": {}, ".class": {}, ".jar": {},
}

// BlobCache stores SHA-verified raw Git blob bytes keyed by blob SHA so files
// fetched during discovery, description loading, provenance checks, or
// multi-host installation are downloaded at most once.
//
// In-memory retention is bounded by maxBytes. When disk spilling is enabled
// via EnableDiskSpill, overflow entries are written to a private temporary
// directory that is removed when Close is called.
type BlobCache struct {
	mu         sync.RWMutex
	maxBytes   int
	usedBytes  int
	blobs      map[string][]byte
	diskSpill  bool
	spillDir   string
	spillPaths map[string]string
}

// NewBlobCache creates an empty BlobCache with the default in-memory byte cap.
func NewBlobCache() *BlobCache {
	return NewBlobCacheWithLimit(defaultBlobCacheMaxBytes)
}

// NewBlobCacheWithLimit creates an empty BlobCache capped at maxBytes in RAM.
func NewBlobCacheWithLimit(maxBytes int) *BlobCache {
	if maxBytes < 0 {
		maxBytes = 0
	}
	return &BlobCache{
		maxBytes: maxBytes,
		blobs:    make(map[string][]byte),
	}
}

// EnableDiskSpill allows entries that would exceed the in-memory cap to spill
// to a temporary directory on disk, preserving cross-plan deduplication without
// growing memory. Callers should defer Close to remove any spilled files.
func (c *BlobCache) EnableDiskSpill() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.diskSpill = true
	if c.spillPaths == nil {
		c.spillPaths = make(map[string]string)
	}
	c.mu.Unlock()
}

// Close releases cached references and deletes any disk-spilled files.
func (c *BlobCache) Close() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	dir := c.spillDir
	c.blobs = make(map[string][]byte)
	c.usedBytes = 0
	c.spillDir = ""
	c.spillPaths = nil
	c.diskSpill = false
	c.mu.Unlock()

	if dir != "" {
		return os.RemoveAll(dir)
	}
	return nil
}

// Get returns the cached raw bytes for sha, if present in memory or on disk.
func (c *BlobCache) Get(sha string) ([]byte, bool) {
	if c == nil || sha == "" {
		return nil, false
	}
	c.mu.RLock()
	if data, ok := c.blobs[sha]; ok {
		c.mu.RUnlock()
		return data, true
	}
	spillPath := c.spillPaths[sha]
	c.mu.RUnlock()

	if spillPath == "" {
		return nil, false
	}
	data, err := os.ReadFile(spillPath)
	if err != nil {
		return nil, false
	}
	return data, true
}

// Set stores verified raw bytes for sha within the in-memory byte budget,
// spilling to disk if EnableDiskSpill was called or skipping retention if full.
func (c *BlobCache) Set(sha string, data []byte) {
	if c == nil || sha == "" {
		return
	}

	c.mu.Lock()
	if _, ok := c.blobs[sha]; ok {
		c.mu.Unlock()
		return
	}
	if _, ok := c.spillPaths[sha]; ok {
		c.mu.Unlock()
		return
	}
	if len(data) <= c.maxBytes && c.usedBytes+len(data) <= c.maxBytes {
		c.blobs[sha] = data
		c.usedBytes += len(data)
		c.mu.Unlock()
		return
	}
	if !c.diskSpill {
		c.mu.Unlock()
		return
	}
	dir := c.spillDir
	if dir == "" {
		var err error
		dir, err = os.MkdirTemp("", "gh-skill-blobs-")
		if err != nil {
			c.mu.Unlock()
			return
		}
		c.spillDir = dir
	}
	c.mu.Unlock()

	// Hash the cache key to produce a safe fixed-length filename regardless of
	// key format (for example, non-hex test SHAs).
	keyHash := sha256.Sum256([]byte(sha))
	target := filepath.Join(dir, hex.EncodeToString(keyHash[:]))
	if err := os.WriteFile(target, data, 0o600); err != nil {
		return
	}

	c.mu.Lock()
	if c.spillDir == dir && c.spillPaths != nil {
		c.spillPaths[sha] = target
	} else {
		_ = os.Remove(target)
	}
	c.mu.Unlock()
}

// byteBudget bounds total estimated in-flight blob bytes across concurrent
// download workers. Unknown-size (<= 0) and oversized (> capacity) requests
// reserve the full capacity so they run one at a time without exceeding the
// memory cap or deadlocking.
type byteBudget struct {
	mu       sync.Mutex
	cond     *sync.Cond
	capacity int
	used     int
}

func newByteBudget(capacity int) *byteBudget {
	b := &byteBudget{capacity: max(capacity, 1)}
	b.cond = sync.NewCond(&b.mu)
	return b
}

func (b *byteBudget) acquire(bytes int) int {
	cost := bytes
	if cost <= 0 || cost > b.capacity {
		cost = b.capacity
	}
	b.mu.Lock()
	for b.used+cost > b.capacity {
		b.cond.Wait()
	}
	b.used += cost
	b.mu.Unlock()
	return cost
}

func gqlBlobSizeEstimate(size int) int {
	if size <= 0 {
		return gqlUnknownBlobSizeEstimate
	}
	return min(size, gqlUnknownBlobSizeEstimate)
}

func (b *byteBudget) release(cost int) {
	b.mu.Lock()
	b.used -= cost
	if b.used < 0 {
		b.used = 0
	}
	b.cond.Broadcast()
	b.mu.Unlock()
}

// RepoLookupError reports a failure to fetch repository metadata itself, as
// distinct from failing to resolve a git ref inside an accessible repository.
type RepoLookupError struct {
	Owner string
	Repo  string
	Err   error
}

func (e *RepoLookupError) Error() string {
	return fmt.Sprintf("could not look up repository %s/%s: %v", e.Owner, e.Repo, e.Err)
}

func (e *RepoLookupError) Unwrap() error {
	return e.Err
}

// PrefetchOptions controls what ResolveRepoAndRef piggybacks onto its initial
// GraphQL round trip.
type PrefetchOptions struct {
	// SkillPath is the repo-relative skill directory (e.g. "skills/git-commit").
	// When non-empty, "<SkillPath>/SKILL.md" is prefetched and cached.
	SkillPath string
	// IncludeTree also fetches the skill directory's 1-level tree entries so
	// path-based installs of flat skills complete in a single HTTP request.
	// Leave false for by-name installs, which always fetch the repository's
	// recursive tree next.
	IncludeTree bool
}

// ResolvedRepoRef combines repository metadata, the resolved git reference,
// and an optional prefetched skill when IncludeTree was requested and resolved
// on the winning commit in the same GraphQL round trip.
type ResolvedRepoRef struct {
	Repository      *Repository
	Ref             *ResolvedRef
	HeadOID         string // default branch HEAD commit SHA when known
	HeadTreeOID     string // default branch HEAD commit root tree SHA when known
	PrefetchedSkill *Skill
	PrefetchedFound bool
	PrefetchedErr   error
}

type gqlBlob struct {
	Text        *string `json:"text"`
	ByteSize    int     `json:"byteSize"`
	IsBinary    bool    `json:"isBinary"`
	IsTruncated bool    `json:"isTruncated"`
}

type gqlTreeEntry struct {
	Name string `json:"name"`
	Path string `json:"path"`
	Type string `json:"type"`
	OID  string `json:"oid"`
}

type gqlSkillObject struct {
	TypeName string         `json:"__typename"`
	OID      string         `json:"oid"`
	Entries  []gqlTreeEntry `json:"entries"`
}

type gqlSkillMDBlob struct {
	OID         string  `json:"oid"`
	Text        *string `json:"text"`
	ByteSize    int     `json:"byteSize"`
	IsBinary    bool    `json:"isBinary"`
	IsTruncated bool    `json:"isTruncated"`
}

type gqlTagTarget struct {
	TypeName string        `json:"__typename"`
	OID      string        `json:"oid"`
	Target   *gqlTagTarget `json:"target"`
}

type gqlObjectOID struct {
	OID string `json:"oid"`
}

type gqlCommitTarget struct {
	OID  string        `json:"oid"`
	Tree *gqlObjectOID `json:"tree"`
}

type gqlRefWithCommit struct {
	Name   string          `json:"name"`
	Target gqlCommitTarget `json:"target"`
}

type gqlRefWithTag struct {
	Target *gqlTagTarget `json:"target"`
}

type gqlLatestRelease struct {
	TagName   string           `json:"tagName"`
	TagCommit *gqlCommitTarget `json:"tagCommit"`
}

// gqlSkillTreeFragment fetches only the direct 1-level entries of a skill
// directory without TreeEntry.size or nested tree expansions. Reading one Git
// tree object adds only a few milliseconds, whereas expanding subdirectories
// and entry sizes forces per-entry Git object lookups in GraphQL and can add
// seconds on large skills. Skills with subdirectories fall through to a single
// fast recursive REST tree request (which returns exact sizes for all files).
const gqlSkillTreeFragment = `
	__typename
	oid
	... on Tree {
		entries {
			name
			path
			type
			oid
		}
	}
`

const gqlSkillMDFragment = `
	... on Blob {
		oid
		text
		byteSize
		isBinary
		isTruncated
	}
`

// ResolveRepoAndRef fetches the repository's ID and visibility and resolves
// the requested version (or latest release / default branch when version is
// empty) in a single GraphQL request.
//
// When prefetch.SkillPath is non-empty, the same GraphQL query also prefetches
// SKILL.md (and, if prefetch.IncludeTree is true, the skill directory's 1-level
// tree). PrefetchedFound is true only when IncludeTree was requested and the
// prefetched tree is guaranteed to belong to the winning commit.
func ResolveRepoAndRef(client *api.Client, host, owner, repo, version string, prefetch PrefetchOptions, cache *BlobCache) (*ResolvedRepoRef, error) {
	prefetch.SkillPath = normalizeSkillPath(prefetch.SkillPath)
	if prefetch.SkillPath != "" && !validateName(path.Base(prefetch.SkillPath)) {
		prefetch = PrefetchOptions{}
	}

	switch {
	case version == "":
		return resolveRepoLatestGraphQL(client, host, owner, repo, prefetch, cache)
	case strings.HasPrefix(version, "refs/tags/"):
		return resolveRepoQualifiedTagGraphQL(client, host, owner, repo, version, prefetch, cache)
	case strings.HasPrefix(version, "refs/heads/"):
		return resolveRepoQualifiedBranchGraphQL(client, host, owner, repo, version, prefetch, cache)
	default:
		return resolveRepoExplicitRefGraphQL(client, host, owner, repo, version, prefetch, cache)
	}
}

func buildPrefetchQueryParts(refPrefix string, prefetch PrefetchOptions, vars map[string]any) (extraVarDecl, prefFields string) {
	if prefetch.SkillPath == "" {
		return "", ""
	}
	vars["prefSkillMDExpr"] = refPrefix + ":" + prefetch.SkillPath + "/SKILL.md"
	if prefetch.IncludeTree {
		vars["prefExpr"] = refPrefix + ":" + prefetch.SkillPath
		return ", $prefExpr: String!, $prefSkillMDExpr: String!",
			`prefetched: object(expression: $prefExpr) {` + gqlSkillTreeFragment + `}
			prefetchedSkillMD: object(expression: $prefSkillMDExpr) {` + gqlSkillMDFragment + `}`
	}
	return ", $prefSkillMDExpr: String!",
		`prefetchedSkillMD: object(expression: $prefSkillMDExpr) {` + gqlSkillMDFragment + `}`
}

func resolveRepoLatestGraphQL(client *api.Client, host, owner, repo string, prefetch PrefetchOptions, cache *BlobCache) (*ResolvedRepoRef, error) {
	vars := map[string]any{
		"owner": owner,
		"repo":  repo,
	}
	extraVarDecl, prefFields := buildPrefetchQueryParts("HEAD", prefetch, vars)
	query := `query SkillResolveLatest($owner: String!, $repo: String!` + extraVarDecl + `) {
		repository(owner: $owner, name: $repo) {
			databaseId
			visibility
			latestRelease {
				tagName
				tagCommit { oid }
			}
			defaultBranchRef {
				name
				target {
					... on Commit {
						oid
						tree { oid }
					}
				}
			}
			` + prefFields + `
		}
	}`

	var resp struct {
		Repository *struct {
			DatabaseID        int64             `json:"databaseId"`
			Visibility        string            `json:"visibility"`
			LatestRelease     *gqlLatestRelease `json:"latestRelease"`
			DefaultBranchRef  *gqlRefWithCommit `json:"defaultBranchRef"`
			Prefetched        *gqlSkillObject   `json:"prefetched"`
			PrefetchedSkillMD *gqlSkillMDBlob   `json:"prefetchedSkillMD"`
		} `json:"repository"`
	}
	if err := client.GraphQL(host, query, vars, &resp); err != nil {
		return nil, &RepoLookupError{Owner: owner, Repo: repo, Err: err}
	}
	if resp.Repository == nil {
		return nil, &RepoLookupError{Owner: owner, Repo: repo, Err: fmt.Errorf("repository %s/%s not found", owner, repo)}
	}
	repository, err := buildRepository(owner, repo, resp.Repository.DatabaseID, resp.Repository.Visibility)
	if err != nil {
		return nil, &RepoLookupError{Owner: owner, Repo: repo, Err: err}
	}

	// Cache any SHA-verified SKILL.md blob regardless of whether HEAD is the
	// winning commit: Git blob OIDs are content-addressed and immutable.
	cachePrefetchedSkillMD(resp.Repository.PrefetchedSkillMD, cache)

	var resolved *ResolvedRef
	if lr := resp.Repository.LatestRelease; lr != nil && lr.TagName != "" {
		if lr.TagCommit != nil && lr.TagCommit.OID != "" {
			resolved = &ResolvedRef{Ref: "refs/tags/" + lr.TagName, SHA: lr.TagCommit.OID}
		} else {
			resolved, err = resolveTagRef(client, host, owner, repo, lr.TagName)
			if err != nil {
				return nil, err
			}
		}
	} else {
		db := resp.Repository.DefaultBranchRef
		if db == nil || db.Name == "" || db.Target.OID == "" {
			return nil, fmt.Errorf("could not determine default branch for %s/%s", owner, repo)
		}
		resolved = &ResolvedRef{Ref: "refs/heads/" + db.Name, SHA: db.Target.OID}
	}

	headOID := ""
	headTreeOID := ""
	if resp.Repository.DefaultBranchRef != nil {
		headOID = resp.Repository.DefaultBranchRef.Target.OID
		if resp.Repository.DefaultBranchRef.Target.Tree != nil {
			headTreeOID = resp.Repository.DefaultBranchRef.Target.Tree.OID
		}
	}
	out := &ResolvedRepoRef{
		Repository:  repository,
		Ref:         resolved,
		HeadOID:     headOID,
		HeadTreeOID: headTreeOID,
	}
	if prefetch.IncludeTree && prefetch.SkillPath != "" && headOID != "" && resolved.SHA == headOID {
		out.PrefetchedFound = true
		out.PrefetchedSkill, out.PrefetchedErr = parseGraphQLSkillTree(resp.Repository.Prefetched, owner, repo, prefetch.SkillPath)
	}
	return out, nil
}

func resolveRepoQualifiedTagGraphQL(client *api.Client, host, owner, repo, version string, prefetch PrefetchOptions, cache *BlobCache) (*ResolvedRepoRef, error) {
	tag := strings.TrimPrefix(version, "refs/tags/")
	vars := map[string]any{
		"owner": owner,
		"repo":  repo,
		"ref":   version,
	}
	extraVarDecl, prefFields := buildPrefetchQueryParts(version, prefetch, vars)
	query := `query SkillResolveTag($owner: String!, $repo: String!, $ref: String!` + extraVarDecl + `) {
		repository(owner: $owner, name: $repo) {
			databaseId
			visibility
			ref(qualifiedName: $ref) {
				target {
					__typename
					oid
					... on Tag {
						target {
							__typename
							oid
							... on Tag {
								target {
									__typename
									oid
								}
							}
						}
					}
				}
			}
			` + prefFields + `
		}
	}`

	var resp struct {
		Repository *struct {
			DatabaseID        int64           `json:"databaseId"`
			Visibility        string          `json:"visibility"`
			Ref               *gqlRefWithTag  `json:"ref"`
			Prefetched        *gqlSkillObject `json:"prefetched"`
			PrefetchedSkillMD *gqlSkillMDBlob `json:"prefetchedSkillMD"`
		} `json:"repository"`
	}
	if err := client.GraphQL(host, query, vars, &resp); err != nil {
		return nil, &RepoLookupError{Owner: owner, Repo: repo, Err: err}
	}
	if resp.Repository == nil {
		return nil, &RepoLookupError{Owner: owner, Repo: repo, Err: fmt.Errorf("repository %s/%s not found", owner, repo)}
	}
	repository, err := buildRepository(owner, repo, resp.Repository.DatabaseID, resp.Repository.Visibility)
	if err != nil {
		return nil, &RepoLookupError{Owner: owner, Repo: repo, Err: err}
	}

	cachePrefetchedSkillMD(resp.Repository.PrefetchedSkillMD, cache)

	sha, needRESTDeref := derefGraphQLTagTarget(resp.Repository.Ref)
	if needRESTDeref {
		resolved, err := resolveTagRef(client, host, owner, repo, tag)
		if err != nil {
			return nil, err
		}
		sha = resolved.SHA
	}
	if sha == "" {
		return nil, fmt.Errorf("tag %q not found in %s/%s", tag, owner, repo)
	}

	out := &ResolvedRepoRef{
		Repository: repository,
		Ref:        &ResolvedRef{Ref: "refs/tags/" + tag, SHA: sha},
	}
	if prefetch.IncludeTree && prefetch.SkillPath != "" {
		out.PrefetchedFound = true
		out.PrefetchedSkill, out.PrefetchedErr = parseGraphQLSkillTree(resp.Repository.Prefetched, owner, repo, prefetch.SkillPath)
	}
	return out, nil
}

func resolveRepoQualifiedBranchGraphQL(client *api.Client, host, owner, repo, version string, prefetch PrefetchOptions, cache *BlobCache) (*ResolvedRepoRef, error) {
	branch := strings.TrimPrefix(version, "refs/heads/")
	vars := map[string]any{
		"owner": owner,
		"repo":  repo,
		"ref":   version,
	}
	extraVarDecl, prefFields := buildPrefetchQueryParts(version, prefetch, vars)
	query := `query SkillResolveBranch($owner: String!, $repo: String!, $ref: String!` + extraVarDecl + `) {
		repository(owner: $owner, name: $repo) {
			databaseId
			visibility
			ref(qualifiedName: $ref) {
				target { ... on Commit { oid } }
			}
			` + prefFields + `
		}
	}`

	var resp struct {
		Repository *struct {
			DatabaseID        int64             `json:"databaseId"`
			Visibility        string            `json:"visibility"`
			Ref               *gqlRefWithCommit `json:"ref"`
			Prefetched        *gqlSkillObject   `json:"prefetched"`
			PrefetchedSkillMD *gqlSkillMDBlob   `json:"prefetchedSkillMD"`
		} `json:"repository"`
	}
	if err := client.GraphQL(host, query, vars, &resp); err != nil {
		return nil, &RepoLookupError{Owner: owner, Repo: repo, Err: err}
	}
	if resp.Repository == nil {
		return nil, &RepoLookupError{Owner: owner, Repo: repo, Err: fmt.Errorf("repository %s/%s not found", owner, repo)}
	}
	repository, err := buildRepository(owner, repo, resp.Repository.DatabaseID, resp.Repository.Visibility)
	if err != nil {
		return nil, &RepoLookupError{Owner: owner, Repo: repo, Err: err}
	}

	cachePrefetchedSkillMD(resp.Repository.PrefetchedSkillMD, cache)

	if resp.Repository.Ref == nil || resp.Repository.Ref.Target.OID == "" {
		return nil, fmt.Errorf("branch %q not found in %s/%s", branch, owner, repo)
	}

	out := &ResolvedRepoRef{
		Repository: repository,
		Ref:        &ResolvedRef{Ref: "refs/heads/" + branch, SHA: resp.Repository.Ref.Target.OID},
	}
	if prefetch.IncludeTree && prefetch.SkillPath != "" {
		out.PrefetchedFound = true
		out.PrefetchedSkill, out.PrefetchedErr = parseGraphQLSkillTree(resp.Repository.Prefetched, owner, repo, prefetch.SkillPath)
	}
	return out, nil
}

func resolveRepoExplicitRefGraphQL(client *api.Client, host, owner, repo, version string, prefetch PrefetchOptions, cache *BlobCache) (*ResolvedRepoRef, error) {
	vars := map[string]any{
		"owner":     owner,
		"repo":      repo,
		"branchRef": "refs/heads/" + version,
		"tagRef":    "refs/tags/" + version,
		"expr":      version,
	}
	extraVarDecl, prefFields := buildPrefetchQueryParts(version, prefetch, vars)
	query := `query SkillResolveRef($owner: String!, $repo: String!, $branchRef: String!, $tagRef: String!, $expr: String!` + extraVarDecl + `) {
		repository(owner: $owner, name: $repo) {
			databaseId
			visibility
			branch: ref(qualifiedName: $branchRef) {
				target { ... on Commit { oid } }
			}
			tag: ref(qualifiedName: $tagRef) {
				target {
					__typename
					oid
					... on Tag {
						target {
							__typename
							oid
							... on Tag {
								target {
									__typename
									oid
								}
							}
						}
					}
				}
			}
			commit: object(expression: $expr) {
				... on Commit { oid }
			}
			` + prefFields + `
		}
	}`

	var resp struct {
		Repository *struct {
			DatabaseID        int64             `json:"databaseId"`
			Visibility        string            `json:"visibility"`
			Branch            *gqlRefWithCommit `json:"branch"`
			Tag               *gqlRefWithTag    `json:"tag"`
			Commit            *gqlCommitTarget  `json:"commit"`
			Prefetched        *gqlSkillObject   `json:"prefetched"`
			PrefetchedSkillMD *gqlSkillMDBlob   `json:"prefetchedSkillMD"`
		} `json:"repository"`
	}
	if err := client.GraphQL(host, query, vars, &resp); err != nil {
		return nil, &RepoLookupError{Owner: owner, Repo: repo, Err: err}
	}
	if resp.Repository == nil {
		return nil, &RepoLookupError{Owner: owner, Repo: repo, Err: fmt.Errorf("repository %s/%s not found", owner, repo)}
	}
	repository, err := buildRepository(owner, repo, resp.Repository.DatabaseID, resp.Repository.Visibility)
	if err != nil {
		return nil, &RepoLookupError{Owner: owner, Repo: repo, Err: err}
	}

	cachePrefetchedSkillMD(resp.Repository.PrefetchedSkillMD, cache)

	hasBranch := resp.Repository.Branch != nil && resp.Repository.Branch.Target.OID != ""
	hasTag := resp.Repository.Tag != nil && resp.Repository.Tag.Target != nil

	var resolved *ResolvedRef
	switch {
	case hasBranch:
		resolved = &ResolvedRef{Ref: "refs/heads/" + version, SHA: resp.Repository.Branch.Target.OID}
	case hasTag:
		sha, needRESTDeref := derefGraphQLTagTarget(resp.Repository.Tag)
		if needRESTDeref {
			r, err := resolveTagRef(client, host, owner, repo, version)
			if err != nil {
				return nil, err
			}
			sha = r.SHA
		}
		if sha == "" {
			return nil, fmt.Errorf("ref %q not found as branch, tag, or commit in %s/%s", version, owner, repo)
		}
		resolved = &ResolvedRef{Ref: "refs/tags/" + version, SHA: sha}
	case resp.Repository.Commit != nil && resp.Repository.Commit.OID != "":
		resolved = &ResolvedRef{Ref: resp.Repository.Commit.OID, SHA: resp.Repository.Commit.OID}
	default:
		return nil, fmt.Errorf("ref %q not found as branch, tag, or commit in %s/%s", version, owner, repo)
	}

	out := &ResolvedRepoRef{
		Repository: repository,
		Ref:        resolved,
	}
	// When both a branch and tag share the exact same name, bare "<version>:<path>"
	// could resolve to the tag while our precedence picks the branch, so skip
	// trusting the prefetched tree structure in that ambiguous case.
	if prefetch.IncludeTree && prefetch.SkillPath != "" && !(hasBranch && hasTag) {
		out.PrefetchedFound = true
		out.PrefetchedSkill, out.PrefetchedErr = parseGraphQLSkillTree(resp.Repository.Prefetched, owner, repo, prefetch.SkillPath)
	}
	return out, nil
}

// DiscoverSkillByPathGraphQL looks up a single skill by its exact path at
// commitSHA using one GraphQL query, populating its 2-level file list (when
// no deeper subdirectories exist) and caching SKILL.md in cache.
func DiscoverSkillByPathGraphQL(client *api.Client, host, owner, repo, commitSHA, skillPath string, cache *BlobCache) (*Skill, error) {
	skillPath = normalizeSkillPath(skillPath)
	skillName := path.Base(skillPath)
	if !validateName(skillName) {
		return nil, fmt.Errorf("invalid skill name %q", skillName)
	}

	query := `query SkillByPath($owner: String!, $repo: String!, $expr: String!, $skillMDExpr: String!) {
		repository(owner: $owner, name: $repo) {
			skillObj: object(expression: $expr) {` + gqlSkillTreeFragment + `}
			skillMD: object(expression: $skillMDExpr) {` + gqlSkillMDFragment + `}
		}
	}`
	vars := map[string]any{
		"owner":       owner,
		"repo":        repo,
		"expr":        commitSHA + ":" + skillPath,
		"skillMDExpr": commitSHA + ":" + skillPath + "/SKILL.md",
	}

	var resp struct {
		Repository *struct {
			SkillObj *gqlSkillObject `json:"skillObj"`
			SkillMD  *gqlSkillMDBlob `json:"skillMD"`
		} `json:"repository"`
	}
	if err := client.GraphQL(host, query, vars, &resp); err != nil {
		return nil, fmt.Errorf("path %q not found in %s/%s: %w", skillPath, owner, repo, err)
	}
	if resp.Repository == nil {
		return nil, fmt.Errorf("skill directory %q not found in %s/%s", skillPath, owner, repo)
	}

	cachePrefetchedSkillMD(resp.Repository.SkillMD, cache)
	return parseGraphQLSkillTree(resp.Repository.SkillObj, owner, repo, skillPath)
}

type blobReq struct {
	sha  string
	size int
	path string
}

// FetchBlobs retrieves the exact raw bytes for all requested files, deduplicated
// by SHA. Blobs already present in cache are returned immediately. Text blobs
// below gqlMaxBlobSize are fetched in parallel size-budgeted GraphQL batches and
// verified against their Git blob SHA. Binary, oversized, truncated, or
// SHA-mismatched blobs are fetched concurrently via the REST git blobs endpoint.
func FetchBlobs(client *api.Client, host, owner, repo string, files []SkillFile, cache *BlobCache) (map[string][]byte, map[string]error) {
	results := make(map[string][]byte, len(files))
	errs := make(map[string]error)
	var mu sync.Mutex
	FetchBlobsFunc(client, host, owner, repo, files, cache, true, func(sha string, data []byte, err error) {
		mu.Lock()
		if err != nil {
			errs[sha] = err
		} else {
			results[sha] = data
		}
		mu.Unlock()
	})
	return results, errs
}

// FetchBlobsFunc streams the exact raw bytes for all requested files,
// deduplicated by SHA, invoking onBlob once per unique non-empty SHA as each
// blob becomes available. In-flight buffered bytes are capped to avoid memory
// exhaustion on large installations.
//
// Blobs already present in cache are delivered without a network call. When
// cacheBlobs is true, newly downloaded blobs are stored in cache (subject to
// its memory budget and optional disk spill); when false, bytes are passed to
// onBlob and not retained in cache.
//
// onBlob may be called concurrently from multiple worker goroutines.
func FetchBlobsFunc(client *api.Client, host, owner, repo string, files []SkillFile, cache *BlobCache, cacheBlobs bool, onBlob func(sha string, data []byte, err error)) {
	fetchBlobsFuncWithBudget(client, host, owner, repo, files, cache, cacheBlobs, maxBufferedBlobBytes, onBlob)
}

func fetchBlobsFuncWithBudget(client *api.Client, host, owner, repo string, files []SkillFile, cache *BlobCache, cacheBlobs bool, maxBufferedBytes int, onBlob func(sha string, data []byte, err error)) {
	if len(files) == 0 || onBlob == nil {
		return
	}

	seen := make(map[string]int, len(files))
	var unique []blobReq
	for _, f := range files {
		if f.SHA == "" {
			continue
		}
		if idx, ok := seen[f.SHA]; ok {
			if idx >= 0 && f.Size > unique[idx].size {
				unique[idx].size = f.Size
			}
			continue
		}
		if data, ok := cache.Get(f.SHA); ok {
			seen[f.SHA] = -1
			onBlob(f.SHA, data, nil)
			continue
		}
		seen[f.SHA] = len(unique)
		unique = append(unique, blobReq{sha: f.SHA, size: f.Size, path: f.Path})
	}

	if len(unique) == 0 {
		return
	}

	var gqlEligible []blobReq
	var restDirect []blobReq
	for _, req := range unique {
		if !isHexOID(req.sha) || req.size >= gqlMaxBlobSize || isKnownBinaryPath(req.path) {
			restDirect = append(restDirect, req)
		} else {
			gqlEligible = append(gqlEligible, req)
		}
	}

	// For a single remaining blob, REST is already 1 round trip with no risk of
	// needing a second round trip if the blob is binary or non-UTF8.
	if len(gqlEligible) == 1 {
		restDirect = append(restDirect, gqlEligible[0])
		gqlEligible = nil
	}

	budget := newByteBudget(maxBufferedBytes)

	// Start a shared REST worker pool so REST-direct blobs (large/binary) and
	// any blobs discovered to need REST fallback by completed GraphQL batches
	// stream immediately without waiting for all GraphQL waves to finish.
	restJobs := make(chan blobReq, len(unique))
	var restWG sync.WaitGroup
	var restStarted sync.Once
	startRESTWorkers := func() {
		restStarted.Do(func() {
			workers := min(restMaxConcurrency, len(unique))
			for range workers {
				restWG.Go(func() {
					for req := range restJobs {
						cost := budget.acquire(req.size)
						raw, err := fetchBlobRaw(client, host, owner, repo, req.sha)
						if err == nil && cacheBlobs {
							cache.Set(req.sha, raw)
						}
						onBlob(req.sha, raw, err)
						budget.release(cost)
					}
				})
			}
		})
	}

	if len(restDirect) > 0 {
		startRESTWorkers()
		for _, r := range restDirect {
			restJobs <- r
		}
	}

	var gqlWG sync.WaitGroup
	if len(gqlEligible) > 0 {
		batches := buildBlobBatches(gqlEligible)
		jobs := make(chan []blobReq, len(batches))
		for _, b := range batches {
			jobs <- b
		}
		close(jobs)

		workers := min(gqlMaxConcurrency, len(batches))
		for range workers {
			gqlWG.Go(func() {
				for batch := range jobs {
					batchSize := 0
					for _, item := range batch {
						batchSize += gqlBlobSizeEstimate(item.size)
					}
					cost := budget.acquire(batchSize)
					needFallback := streamBlobBatchGraphQL(client, host, owner, repo, batch, cache, cacheBlobs, onBlob)
					budget.release(cost)
					if len(needFallback) > 0 {
						startRESTWorkers()
						for _, req := range needFallback {
							restJobs <- req
						}
					}
				}
			})
		}
	}

	gqlWG.Wait()
	close(restJobs)
	restWG.Wait()
}

func buildBlobBatches(items []blobReq) [][]blobReq {
	if len(items) == 0 {
		return nil
	}
	// Balance batches using First-Fit Decreasing (heaviest blobs first, placed
	// into the lightest batch that fits) so parallel GraphQL waves finish at
	// roughly the same time without a single overloaded straggler batch.
	sorted := slices.Clone(items)
	slices.SortStableFunc(sorted, func(a, b blobReq) int {
		return gqlBlobSizeEstimate(b.size) - gqlBlobSizeEstimate(a.size)
	})

	type bin struct {
		items []blobReq
		bytes int
	}
	var bins []bin
	for _, item := range sorted {
		sz := gqlBlobSizeEstimate(item.size)
		best := -1
		for i := range bins {
			if len(bins[i].items) >= gqlMaxBlobsPerBatch || bins[i].bytes+sz > gqlMaxBytesPerBatch {
				continue
			}
			if best == -1 || bins[i].bytes < bins[best].bytes {
				best = i
			}
		}
		if best == -1 {
			bins = append(bins, bin{items: []blobReq{item}, bytes: sz})
		} else {
			bins[best].items = append(bins[best].items, item)
			bins[best].bytes += sz
		}
	}

	batches := make([][]blobReq, len(bins))
	for i := range bins {
		batches[i] = bins[i].items
	}
	return batches
}

func streamBlobBatchGraphQL(client *api.Client, host, owner, repo string, batch []blobReq, cache *BlobCache, cacheBlobs bool, onBlob func(sha string, data []byte, err error)) []blobReq {
	shas := make([]string, len(batch))
	for i, item := range batch {
		shas[i] = item.sha
	}

	rawBlobs, err := queryBlobsGraphQL(client, host, owner, repo, shas)
	if err != nil {
		return batch
	}

	var fallback []blobReq
	for i, item := range batch {
		alias := "b" + strconv.Itoa(i)
		blob := rawBlobs[alias]
		delete(rawBlobs, alias)
		if raw, ok := validGraphQLBlob(blob, item.sha); ok {
			if cacheBlobs {
				cache.Set(item.sha, raw)
			}
			onBlob(item.sha, raw, nil)
		} else {
			if blob != nil && blob.ByteSize > 0 {
				item.size = blob.ByteSize
			}
			fallback = append(fallback, item)
		}
	}
	return fallback
}

func queryBlobsGraphQL(client *api.Client, host, owner, repo string, shas []string) (map[string]*gqlBlob, error) {
	var decls strings.Builder
	var fields strings.Builder
	vars := make(map[string]any, len(shas)+2)
	vars["owner"] = owner
	vars["repo"] = repo

	for i, sha := range shas {
		varName := "o" + strconv.Itoa(i)
		alias := "b" + strconv.Itoa(i)
		vars[varName] = sha
		decls.WriteString(", $")
		decls.WriteString(varName)
		decls.WriteString(": GitObjectID!")
		fields.WriteString(alias)
		fields.WriteString(": object(oid: $")
		fields.WriteString(varName)
		fields.WriteString(") { ... on Blob { text byteSize isBinary isTruncated } }\n")
	}

	query := "query SkillFetchBlobs($owner: String!, $repo: String!" + decls.String() + ") {\n" +
		"  repository(owner: $owner, name: $repo) {\n" +
		fields.String() +
		"  }\n}"

	var resp struct {
		Repository map[string]*gqlBlob `json:"repository"`
	}
	if err := client.GraphQL(host, query, vars, &resp); err != nil {
		return nil, err
	}
	if resp.Repository == nil {
		return nil, fmt.Errorf("repository %s/%s not found", owner, repo)
	}
	return resp.Repository, nil
}

// fetchBlobRaw fetches a single Git blob over REST requesting the raw media
// type to avoid 33% base64 overhead and JSON decoding on large/binary files.
// When the server returns a standard JSON base64 payload (for example, in unit
// test HTTP mocks), it falls back transparently to JSON base64 decoding.
func fetchBlobRaw(client *api.Client, host, owner, repo, sha string) ([]byte, error) {
	apiPath, err := safeurl.JoinPath("repos", owner, repo, "git", "blobs", sha)
	if err != nil {
		return nil, err
	}
	resp, err := client.Request(host, "GET", apiPath.String(), nil, api.WithHeader("Accept", "application/vnd.github.raw+json"))
	if err != nil {
		return nil, fmt.Errorf("could not fetch blob: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("could not read blob response: %w", err)
	}

	if strings.Contains(resp.Header.Get("X-GitHub-Media-Type"), "param=raw") {
		return body, nil
	}

	var jsonResp struct {
		Content  string `json:"content"`
		Encoding string `json:"encoding"`
	}
	if err := json.Unmarshal(body, &jsonResp); err != nil {
		return nil, fmt.Errorf("could not decode blob response: %w", err)
	}
	if jsonResp.Encoding != "base64" {
		return nil, fmt.Errorf("unexpected blob encoding: %s", jsonResp.Encoding)
	}
	decoded, err := base64.StdEncoding.DecodeString(jsonResp.Content)
	if err != nil {
		return nil, fmt.Errorf("could not decode blob content: %w", err)
	}
	return decoded, nil
}

// FetchDescriptionsWithCache populates Description on skills that lack one,
// using parallel size-budgeted GraphQL batches with REST fallback, and stores
// SHA-verified SKILL.md bytes into cache for reuse during provenance checks
// and installation.
func FetchDescriptionsWithCache(client *api.Client, host, owner, repo string, skills []Skill, cache *BlobCache, onProgress func(done, total int)) {
	var pending []int
	for i := range skills {
		if skills[i].Description == "" {
			pending = append(pending, i)
		}
	}
	total := len(pending)
	if total == 0 {
		return
	}

	var done atomic.Int32
	markDone := func(n int) {
		d := int(done.Add(int32(n)))
		if onProgress != nil {
			onProgress(d, total)
		}
	}

	// Group pending skill indices by BlobSHA so identical blobs are fetched once.
	type descGroup struct {
		sha     string
		size    int
		indices []int
	}
	groupBySHA := make(map[string]int, len(pending))
	var groups []descGroup
	for _, idx := range pending {
		sha := skills[idx].BlobSHA
		if sha == "" {
			markDone(1)
			continue
		}
		if data, ok := cache.Get(sha); ok {
			skills[idx].Description = parseDescriptionBytes(data)
			markDone(1)
			continue
		}
		if gIdx, ok := groupBySHA[sha]; ok {
			groups[gIdx].indices = append(groups[gIdx].indices, idx)
		} else {
			groupBySHA[sha] = len(groups)
			groups = append(groups, descGroup{
				sha:     sha,
				size:    skills[idx].BlobSize,
				indices: []int{idx},
			})
		}
	}

	if len(groups) == 0 {
		return
	}

	var gqlGroups []descGroup
	var restGroups []descGroup
	for _, g := range groups {
		if isHexOID(g.sha) {
			gqlGroups = append(gqlGroups, g)
		} else {
			restGroups = append(restGroups, g)
		}
	}
	if len(gqlGroups) == 1 {
		restGroups = append(restGroups, gqlGroups[0])
		gqlGroups = nil
	}

	budget := newByteBudget(maxBufferedBlobBytes)

	restJobs := make(chan descGroup, len(groups))
	var restWG sync.WaitGroup
	var restStarted sync.Once
	startRESTWorkers := func() {
		restStarted.Do(func() {
			workers := min(restMaxConcurrency, len(groups))
			for range workers {
				restWG.Go(func() {
					for g := range restJobs {
						cost := budget.acquire(g.size)
						raw, err := fetchBlobRaw(client, host, owner, repo, g.sha)
						if err == nil {
							cache.Set(g.sha, raw)
							desc := parseDescriptionBytes(raw)
							for _, idx := range g.indices {
								skills[idx].Description = desc
							}
						}
						budget.release(cost)
						markDone(len(g.indices))
					}
				})
			}
		})
	}

	if len(restGroups) > 0 {
		startRESTWorkers()
		for _, g := range restGroups {
			restJobs <- g
		}
	}

	var gqlWG sync.WaitGroup
	if len(gqlGroups) > 0 {
		// Build size-budgeted batches for descriptions. Most truncated SKILL.md
		// blobs (>512 KB) still contain their YAML frontmatter in the leading
		// text, so we can extract Description without a REST round trip while
		// falling back to REST if truncated text cannot yield a description.
		var batches [][]descGroup
		var cur []descGroup
		curBytes := 0
		for _, g := range gqlGroups {
			sz := gqlBlobSizeEstimate(g.size)
			if len(cur) > 0 && (len(cur) >= gqlMaxBlobsPerBatch || curBytes+sz > gqlMaxBytesPerBatch) {
				batches = append(batches, cur)
				cur = nil
				curBytes = 0
			}
			cur = append(cur, g)
			curBytes += sz
		}
		if len(cur) > 0 {
			batches = append(batches, cur)
		}

		jobs := make(chan []descGroup, len(batches))
		for _, b := range batches {
			jobs <- b
		}
		close(jobs)

		workers := min(gqlMaxConcurrency, len(batches))
		for range workers {
			gqlWG.Go(func() {
				for batch := range jobs {
					batchSize := 0
					shas := make([]string, len(batch))
					for i, g := range batch {
						shas[i] = g.sha
						batchSize += gqlBlobSizeEstimate(g.size)
					}
					cost := budget.acquire(batchSize)
					rawBlobs, err := queryBlobsGraphQL(client, host, owner, repo, shas)
					if err != nil {
						budget.release(cost)
						startRESTWorkers()
						for _, g := range batch {
							restJobs <- g
						}
						continue
					}
					var fallback []descGroup
					for i, g := range batch {
						blob := rawBlobs[fmt.Sprintf("b%d", i)]
						if blob == nil || blob.Text == nil {
							if blob != nil && blob.ByteSize > 0 {
								g.size = blob.ByteSize
							}
							fallback = append(fallback, g)
							continue
						}
						if raw, ok := validGraphQLBlob(blob, g.sha); ok {
							cache.Set(g.sha, raw)
						}
						desc := parseDescriptionString(*blob.Text)
						// If GraphQL truncated SKILL.md before the closing frontmatter
						// delimiter (or mid-frontmatter), fall back to REST so the
						// complete blob can be parsed instead of losing the description.
						if blob.IsTruncated && desc == "" {
							if blob.ByteSize > 0 {
								g.size = blob.ByteSize
							}
							fallback = append(fallback, g)
							continue
						}
						for _, idx := range g.indices {
							skills[idx].Description = desc
						}
						markDone(len(g.indices))
					}
					budget.release(cost)
					if len(fallback) > 0 {
						startRESTWorkers()
						for _, g := range fallback {
							restJobs <- g
						}
					}
				}
			})
		}
	}

	gqlWG.Wait()
	close(restJobs)
	restWG.Wait()
}

func parseDescriptionBytes(data []byte) string {
	return parseDescriptionString(string(data))
}

func parseDescriptionString(content string) string {
	meta, err := frontmatter.ParseMetadata(content)
	if err != nil {
		return ""
	}
	return meta.Description
}

func buildRepository(owner, repo string, id int64, visibility string) (*Repository, error) {
	if id == 0 {
		return nil, fmt.Errorf("could not determine the ID of repository %s/%s", owner, repo)
	}
	vis, _ := parseRepoVisibility(strings.ToLower(visibility))
	return &Repository{ID: id, Visibility: vis}, nil
}

func derefGraphQLTagTarget(ref *gqlRefWithTag) (sha string, needRESTDeref bool) {
	if ref == nil || ref.Target == nil {
		return "", false
	}
	cur := ref.Target
	for cur != nil {
		if cur.TypeName == "Commit" || (cur.TypeName == "" && cur.Target == nil) {
			return cur.OID, false
		}
		if cur.TypeName == "Tag" {
			if cur.Target == nil {
				// Tag object was deeper than our GraphQL fragment depth.
				return "", true
			}
			cur = cur.Target
			continue
		}
		return "", false
	}
	return "", false
}

func cachePrefetchedSkillMD(blob *gqlSkillMDBlob, cache *BlobCache) {
	if blob == nil || cache == nil || blob.OID == "" {
		return
	}
	raw, ok := validGraphQLBlob(&gqlBlob{
		Text:        blob.Text,
		ByteSize:    blob.ByteSize,
		IsBinary:    blob.IsBinary,
		IsTruncated: blob.IsTruncated,
	}, blob.OID)
	if ok {
		cache.Set(blob.OID, raw)
	}
}

func parseGraphQLSkillTree(obj *gqlSkillObject, owner, repo, skillPath string) (*Skill, error) {
	if obj == nil || obj.TypeName != "Tree" || obj.OID == "" {
		return nil, fmt.Errorf("skill directory %q not found in %s/%s", skillPath, owner, repo)
	}

	var blobSHA string
	var files []SkillFile
	hasSubdir := false

	for _, entry := range obj.Entries {
		entryPath := entry.Path
		if entryPath == "" {
			entryPath = skillPath + "/" + entry.Name
		}
		switch entry.Type {
		case "blob":
			if entry.Name == "SKILL.md" {
				blobSHA = entry.OID
			}
			files = append(files, SkillFile{
				Path: entryPath,
				SHA:  entry.OID,
			})
		case "tree":
			hasSubdir = true
		}
	}

	if blobSHA == "" {
		return nil, fmt.Errorf("no SKILL.md found in %s", skillPath)
	}

	namespace, convention := parseSkillPathMeta(skillPath)
	skill := &Skill{
		Name:       path.Base(skillPath),
		Namespace:  namespace,
		Convention: convention,
		Path:       skillPath,
		BlobSHA:    blobSHA,
		TreeSHA:    obj.OID,
	}
	if !hasSubdir {
		skill.Files = files
	}
	return skill, nil
}

func normalizeSkillPath(skillPath string) string {
	skillPath = strings.TrimSuffix(skillPath, "/SKILL.md")
	skillPath = strings.TrimSuffix(skillPath, "/")
	skillPath = strings.TrimPrefix(skillPath, "/")
	return skillPath
}

func parseSkillPathMeta(skillPath string) (namespace, convention string) {
	parts := strings.Split(skillPath, "/")
	for i, p := range parts {
		if p != "skills" {
			continue
		}

		// Plugin convention: .../plugins/<ns>/skills/<name>
		if i >= 2 && parts[i-2] == "plugins" {
			return parts[i-1], "plugins"
		}

		// Namespaced skill convention: .../skills/<ns>/<name>
		afterSkills := parts[i+1:]
		if len(afterSkills) >= 2 {
			return afterSkills[0], ""
		}
		return "", ""
	}
	return "", ""
}

func isKnownBinaryPath(p string) bool {
	if p == "" {
		return false
	}
	_, ok := knownBinaryExts[strings.ToLower(path.Ext(p))]
	return ok
}

func isHexOID(sha string) bool {
	if len(sha) != 40 && len(sha) != 64 {
		return false
	}
	for i := range len(sha) {
		c := sha[i]
		isHex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
		if !isHex {
			return false
		}
	}
	return true
}

// verifyGitBlobSHA verifies that data hashes to expectedSHA using Git's exact
// blob object format ("blob <byte-length>\x00<data>"). This guarantees that
// GraphQL Blob.text matches the raw Git blob bit-for-bit.
func verifyGitBlobSHA(data []byte, expectedSHA string) bool {
	header := "blob " + strconv.Itoa(len(data)) + "\x00"
	switch len(expectedSHA) {
	case 40:
		h := sha1.New() //nolint:gosec // Git SHA-1 object ID verification.
		_, _ = h.Write([]byte(header))
		_, _ = h.Write(data)
		return strings.EqualFold(hex.EncodeToString(h.Sum(nil)), expectedSHA)
	case 64:
		h := sha256.New()
		_, _ = h.Write([]byte(header))
		_, _ = h.Write(data)
		return strings.EqualFold(hex.EncodeToString(h.Sum(nil)), expectedSHA)
	default:
		return false
	}
}

func validGraphQLBlob(blob *gqlBlob, sha string) ([]byte, bool) {
	if blob == nil || blob.IsBinary || blob.IsTruncated || blob.Text == nil {
		return nil, false
	}
	raw := []byte(*blob.Text)
	if len(raw) != blob.ByteSize {
		return nil, false
	}
	if !verifyGitBlobSHA(raw, sha) {
		return nil, false
	}
	return raw, true
}
