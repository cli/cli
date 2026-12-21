package frontmatter

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"

	"github.com/cli/cli/v2/internal/skills/source"
	"go.yaml.in/yaml/v3"
)

const delimiter = "---"

// Metadata represents the parsed YAML frontmatter of a SKILL.md file.
type Metadata struct {
	Name        string         `yaml:"name"`
	Description string         `yaml:"description"`
	License     string         `yaml:"license,omitempty"`
	Meta        map[string]any `yaml:"metadata,omitempty"`
}

// ParseResult contains the parsed frontmatter and remaining body.
type ParseResult struct {
	Metadata Metadata
	Body     string
	RawYAML  map[string]any
}

// extractFrontmatter splits SKILL.md content into the raw YAML frontmatter
// section, the remaining body, and whether a valid frontmatter block was found.
func extractFrontmatter(content string) (yamlContent, body string, found bool) {
	trimmed := strings.TrimLeft(content, "\r\n")
	if !strings.HasPrefix(trimmed, delimiter) {
		return "", content, false
	}

	rest := trimmed[len(delimiter):]
	rest = strings.TrimLeft(rest, "\r\n")
	before, after, ok := strings.Cut(rest, "\n"+delimiter)
	if !ok {
		return "", content, false
	}

	return before, strings.TrimLeft(after, "\r\n"), true
}

// Parse extracts YAML frontmatter from a SKILL.md file.
// Frontmatter is delimited by --- on its own lines.
func Parse(content string) (*ParseResult, error) {
	yamlContent, body, ok := extractFrontmatter(content)
	if !ok {
		return &ParseResult{Body: content}, nil
	}

	// Parse YAML once into an AST, then decode both the raw map and typed
	// Metadata from the same node to avoid parsing the YAML text twice.
	var node yaml.Node
	if err := yaml.Unmarshal([]byte(yamlContent), &node); err != nil {
		return nil, fmt.Errorf("invalid frontmatter YAML: %w", err)
	}

	var rawYAML map[string]any
	var meta Metadata
	if node.Kind != 0 {
		if err := node.Decode(&rawYAML); err != nil {
			return nil, fmt.Errorf("invalid frontmatter YAML: %w", err)
		}
		if err := node.Decode(&meta); err != nil {
			return nil, fmt.Errorf("invalid frontmatter YAML: %w", err)
		}
	}

	return &ParseResult{
		Metadata: meta,
		Body:     body,
		RawYAML:  rawYAML,
	}, nil
}

// ParseMetadata extracts only the typed frontmatter Metadata from a SKILL.md
// file, avoiding the extra map allocation of Parse when callers do not need
// RawYAML or Body.
func ParseMetadata(content string) (Metadata, error) {
	yamlContent, _, ok := extractFrontmatter(content)
	if !ok {
		return Metadata{}, nil
	}

	var meta Metadata
	if err := yaml.Unmarshal([]byte(yamlContent), &meta); err != nil {
		return Metadata{}, fmt.Errorf("invalid frontmatter YAML: %w", err)
	}
	return meta, nil
}

// InjectGitHubMetadata adds GitHub tracking metadata to the spec-defined
// "metadata" map in frontmatter. Keys are prefixed with "github-" to avoid
// collisions with other tools' metadata.
// repoID is the repository's immutable GitHub ID; 0 means unknown.
// pinnedRef is the user's explicit --pin value; empty string means unpinned.
// skillPath is the skill's source path in the repo (e.g. "skills/author/my-skill").
func InjectGitHubMetadata(content string, host, owner, repo string, repoID int64, ref, treeSHA, pinnedRef, skillPath string) (string, error) {
	result, err := Parse(content)
	if err != nil {
		return "", err
	}

	if result.RawYAML == nil {
		result.RawYAML = make(map[string]any)
	}

	meta, _ := result.RawYAML["metadata"].(map[string]any)
	if meta == nil {
		meta = make(map[string]any)
	}
	delete(meta, "github-owner")
	meta["github-repo"] = source.BuildRepoURL(host, owner, repo)
	if repoID != 0 {
		meta["github-repo-id"] = strconv.FormatInt(repoID, 10)
	} else {
		delete(meta, "github-repo-id")
	}
	meta["github-ref"] = ref
	delete(meta, "github-sha")
	meta["github-tree-sha"] = treeSHA
	meta["github-path"] = skillPath
	if pinnedRef != "" {
		meta["github-pinned"] = pinnedRef
	} else {
		delete(meta, "github-pinned")
	}
	result.RawYAML["metadata"] = meta

	return Serialize(result.RawYAML, result.Body)
}

// InjectLocalMetadata adds local-source tracking metadata to frontmatter.
// sourcePath is the absolute path to the source skill directory.
func InjectLocalMetadata(content string, sourcePath string) (string, error) {
	result, err := Parse(content)
	if err != nil {
		return "", err
	}

	if result.RawYAML == nil {
		result.RawYAML = make(map[string]any)
	}

	meta, _ := result.RawYAML["metadata"].(map[string]any)
	if meta == nil {
		meta = make(map[string]any)
	}
	delete(meta, "github-owner")
	delete(meta, "github-repo")
	delete(meta, "github-repo-id")
	delete(meta, "github-ref")
	delete(meta, "github-sha")
	delete(meta, "github-tree-sha")
	delete(meta, "github-pinned")
	delete(meta, "github-path")
	meta["local-path"] = sourcePath
	result.RawYAML["metadata"] = meta

	return Serialize(result.RawYAML, result.Body)
}

// Serialize writes a frontmatter map and body back to a SKILL.md string.
func Serialize(frontmatter map[string]any, body string) (string, error) {
	var buf bytes.Buffer

	yamlBytes, err := yaml.Marshal(frontmatter)
	if err != nil {
		return "", fmt.Errorf("failed to serialize frontmatter: %w", err)
	}

	buf.WriteString(delimiter + "\n")
	buf.Write(yamlBytes)
	buf.WriteString(delimiter + "\n")
	if body != "" {
		buf.WriteString(body)
		if !strings.HasSuffix(body, "\n") {
			buf.WriteString("\n")
		}
	}

	return buf.String(), nil
}
