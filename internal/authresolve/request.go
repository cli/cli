package authresolve

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sort"
	"strings"
)

const maxOwnerLen = 64

// NormalizeOwner validates and lowercases a GitHub repository owner or
// organization login (`[A-Za-z0-9](?:[A-Za-z0-9_-]*[A-Za-z0-9])?`, max 64 chars,
// including Enterprise Managed User logins with underscores).
func NormalizeOwner(owner string) (string, error) {
	if owner == "" {
		return "", errors.New("owner cannot be empty")
	}
	if len(owner) > maxOwnerLen {
		return "", fmt.Errorf("owner %q must be at most %d characters", owner, maxOwnerLen)
	}
	isASCIIAlphaNum := func(c byte) bool {
		return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
	}
	if !isASCIIAlphaNum(owner[0]) || !isASCIIAlphaNum(owner[len(owner)-1]) {
		return "", fmt.Errorf("invalid owner %q: must start and end with an ASCII letter or digit", owner)
	}
	for i := 0; i < len(owner); i++ {
		c := owner[i]
		if !isASCIIAlphaNum(c) && c != '-' && c != '_' {
			return "", fmt.Errorf("invalid owner %q: may contain only ASCII letters, digits, '-', and '_'", owner)
		}
	}
	return strings.ToLower(owner), nil
}

// maxGraphQLInspectBytes caps how much of a GraphQL POST body RequestOwners
// reads via req.GetBody() so large mutations or uploads are never buffered
// unboundedly.
const maxGraphQLInspectBytes = 256 * 1024

var graphQLOwnerVariableKeys = []string{
	"owner",
	"ownerName",
	"repositoryOwner",
	"repoOwner",
}

// RequestOwners extracts the unique sorted normalized repository or
// organization owners referenced by an outgoing GitHub REST or GraphQL HTTP
// request without consuming req.Body. Non-EOF read errors while inspecting a
// GraphQL request body are propagated.
//
// Callers must gate invocation behind a fast path checking that owner bindings
// actually exist for the request's host (and no higher-precedence env token or
// invocation override applies).
func RequestOwners(req *http.Request) ([]string, error) {
	if req == nil || req.URL == nil {
		return nil, nil
	}

	rawPath := req.URL.EscapedPath()
	if rawPath == "" {
		rawPath = req.URL.Path
	}

	if owner, ok := extractRESTOwner(rawPath); ok {
		return []string{owner}, nil
	}

	if isGraphQLEndpoint(rawPath) && strings.EqualFold(req.Method, http.MethodPost) && (req.GetBody != nil || (req.Body != nil && req.Body != http.NoBody)) {
		return extractGraphQLOwners(req)
	}

	return nil, nil
}

func extractRESTOwner(rawPath string) (string, bool) {
	trimmed := strings.TrimPrefix(rawPath, "/")
	if trimmed == "" {
		return "", false
	}
	segs := strings.Split(trimmed, "/")
	// Strip GHES REST (/api/v3/...) and upload (/api/uploads/...) prefixes when present.
	if len(segs) >= 2 && segs[0] == "api" && (segs[1] == "v3" || segs[1] == "uploads") {
		segs = segs[2:]
	}
	if len(segs) < 2 {
		return "", false
	}
	switch segs[0] {
	case "repos":
		// Require /repos/{owner}/{repo}... with a non-empty repo segment.
		if len(segs) < 3 || segs[2] == "" {
			return "", false
		}
		norm, err := NormalizeOwner(segs[1])
		if err != nil {
			return "", false
		}
		return norm, true
	case "orgs":
		norm, err := NormalizeOwner(segs[1])
		if err != nil {
			return "", false
		}
		return norm, true
	default:
		return "", false
	}
}

func isGraphQLEndpoint(rawPath string) bool {
	p := strings.TrimRight(rawPath, "/")
	return p == "/graphql" || p == "/api/graphql"
}

type restoredReadCloser struct {
	io.Reader
	io.Closer
}

type errReader struct {
	err error
}

func (e errReader) Read(_ []byte) (int, error) {
	return 0, e.err
}

func readGraphQLRequestBody(req *http.Request) ([]byte, error) {
	if req.GetBody != nil {
		body, err := req.GetBody()
		if err != nil {
			return nil, err
		}
		if body == nil {
			return nil, nil
		}
		defer body.Close()

		data, err := io.ReadAll(io.LimitReader(body, maxGraphQLInspectBytes+1))
		if err != nil {
			return nil, err
		}
		if len(data) == 0 || len(data) > maxGraphQLInspectBytes {
			return nil, nil
		}
		return data, nil
	}

	if req.Body == nil || req.Body == http.NoBody {
		return nil, nil
	}
	origBody := req.Body
	data, err := io.ReadAll(io.LimitReader(origBody, maxGraphQLInspectBytes+1))
	if err != nil {
		req.Body = &restoredReadCloser{
			Reader: io.MultiReader(bytes.NewReader(data), errReader{err: err}),
			Closer: origBody,
		}
		return nil, err
	}
	if len(data) > maxGraphQLInspectBytes {
		req.Body = &restoredReadCloser{
			Reader: io.MultiReader(bytes.NewReader(data), origBody),
			Closer: origBody,
		}
		return nil, nil
	}
	_ = origBody.Close()
	req.Body = io.NopCloser(bytes.NewReader(data))
	req.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(data)), nil
	}
	if len(data) == 0 {
		return nil, nil
	}
	return data, nil
}

func extractGraphQLOwners(req *http.Request) ([]string, error) {
	data, err := readGraphQLRequestBody(req)
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, nil
	}

	var payload struct {
		Query         string         `json:"query"`
		OperationName string         `json:"operationName"`
		Variables     map[string]any `json:"variables"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		// Malformed or non-JSON payloads simply yield no extracted owner.
		return nil, nil //nolint:nilerr
	}

	var owners []string
	addOwner := func(raw string) {
		norm, normErr := NormalizeOwner(raw)
		if normErr != nil {
			return
		}
		if !slices.Contains(owners, norm) {
			owners = append(owners, norm)
		}
	}

	var sawInlineOwnerArg bool
	if payload.Query != "" {
		queryOwners, sawInline := scanGraphQLQueryOwners(payload.Query, payload.OperationName, payload.Variables)
		sawInlineOwnerArg = sawInline
		for _, o := range queryOwners {
			addOwner(o)
		}
	}

	// Only fall back to well-known variable names when no inline owner argument
	// appeared in the selected operation (preventing false positives such as
	// `repository(owner: "acme", name: $owner)` with `$owner="beta"`).
	if !sawInlineOwnerArg {
		for _, key := range graphQLOwnerVariableKeys {
			if val, ok := payload.Variables[key].(string); ok {
				addOwner(val)
			}
		}
	}

	sort.Strings(owners)
	return owners, nil
}

type gqlTokenKind int

const (
	gqlTokName gqlTokenKind = iota
	gqlTokString
	gqlTokPunct
)

type gqlToken struct {
	kind  gqlTokenKind
	value string
}

// selectGraphQLOperationTokens filters tokens to the selected operationName
// (plus all fragment definitions) when operationName is non-empty.
func selectGraphQLOperationTokens(tokens []gqlToken, operationName string) []gqlToken {
	if operationName == "" {
		return tokens
	}

	selected := make([]gqlToken, 0, len(tokens))
	n := len(tokens)
	i := 0
	for i < n {
		tok := tokens[i]
		if tok.kind == gqlTokName && (tok.value == "query" || tok.value == "mutation" || tok.value == "subscription" || tok.value == "fragment") {
			isFragment := tok.value == "fragment"
			opName := ""
			if !isFragment && i+1 < n && tokens[i+1].kind == gqlTokName {
				opName = tokens[i+1].value
			}
			keep := isFragment || opName == operationName

			// Advance to the end of this top-level definition's selection set.
			start := i
			i++
			braceDepth := 0
			sawBrace := false
			for i < n {
				if tokens[i].kind == gqlTokPunct {
					if tokens[i].value == "{" {
						braceDepth++
						sawBrace = true
					} else if tokens[i].value == "}" {
						braceDepth--
						if sawBrace && braceDepth == 0 {
							i++
							break
						}
					}
				}
				i++
			}
			if keep {
				selected = append(selected, tokens[start:i]...)
			}
			continue
		}
		// Shorthand anonymous query `{ ... }`: skipped when operationName is set.
		if tok.kind == gqlTokPunct && tok.value == "{" {
			braceDepth := 1
			i++
			for i < n && braceDepth > 0 {
				if tokens[i].kind == gqlTokPunct {
					if tokens[i].value == "{" {
						braceDepth++
					} else if tokens[i].value == "}" {
						braceDepth--
					}
				}
				i++
			}
			continue
		}
		i++
	}
	return selected
}

// scanGraphQLQueryOwners tokenizes a GraphQL query (skipping # line comments,
// quoted strings, and triple-quoted block strings), scopes to operationName
// when specified, and extracts owner values from `owner: "..."`, `owner: $var`,
// `organization(login: "..." | $var)`, and `repositoryOwner(login: "..." | $var)`
// arguments.
func scanGraphQLQueryOwners(query, operationName string, vars map[string]any) ([]string, bool) {
	tokens := selectGraphQLOperationTokens(lexGraphQL(query), operationName)
	var owners []string
	sawInline := false

	resolveValue := func(idx int) (string, bool) {
		if idx >= len(tokens) {
			return "", false
		}
		tok := tokens[idx]
		if tok.kind == gqlTokString {
			return tok.value, true
		}
		if tok.kind == gqlTokPunct && tok.value == "$" && idx+1 < len(tokens) && tokens[idx+1].kind == gqlTokName {
			if val, ok := vars[tokens[idx+1].value].(string); ok {
				return val, true
			}
		}
		return "", false
	}

	for i := range tokens {
		tok := tokens[i]
		if tok.kind != gqlTokName {
			continue
		}

		// Match `owner: "..."` or `owner: $var` (skipping `$owner: Type` declarations).
		if tok.value == "owner" && i+2 < len(tokens) && tokens[i+1].kind == gqlTokPunct && tokens[i+1].value == ":" {
			if i > 0 && tokens[i-1].kind == gqlTokPunct && tokens[i-1].value == "$" {
				continue
			}
			if val, ok := resolveValue(i + 2); ok {
				sawInline = true
				owners = append(owners, val)
			}
			continue
		}

		// Match `organization(login: "..." | $var)` and `repositoryOwner(login: "..." | $var)`.
		if (tok.value == "organization" || tok.value == "repositoryOwner") &&
			i+1 < len(tokens) && tokens[i+1].kind == gqlTokPunct && tokens[i+1].value == "(" {
			depth := 1
			for j := i + 2; j < len(tokens) && depth > 0; j++ {
				if tokens[j].kind == gqlTokPunct {
					if tokens[j].value == "(" {
						depth++
					} else if tokens[j].value == ")" {
						depth--
					}
					continue
				}
				if depth == 1 && tokens[j].kind == gqlTokName && tokens[j].value == "login" &&
					j+2 < len(tokens) && tokens[j+1].kind == gqlTokPunct && tokens[j+1].value == ":" {
					if val, ok := resolveValue(j + 2); ok {
						sawInline = true
						owners = append(owners, val)
					}
				}
			}
		}
	}

	return owners, sawInline
}

func lexGraphQL(src string) []gqlToken {
	var tokens []gqlToken
	n := len(src)
	i := 0
	for i < n {
		c := src[i]
		// Whitespace and insignificant commas.
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == ',' {
			i++
			continue
		}
		// Line comment: skip until newline.
		if c == '#' {
			for i < n && src[i] != '\n' && src[i] != '\r' {
				i++
			}
			continue
		}
		// Block string: """..."""
		if c == '"' && i+2 < n && src[i+1] == '"' && src[i+2] == '"' {
			i += 3
			var b strings.Builder
			for i < n {
				if src[i] == '\\' && i+3 < n && src[i+1] == '"' && src[i+2] == '"' && src[i+3] == '"' {
					b.WriteString(`"""`)
					i += 4
					continue
				}
				if src[i] == '"' && i+2 < n && src[i+1] == '"' && src[i+2] == '"' {
					i += 3
					break
				}
				b.WriteByte(src[i])
				i++
			}
			tokens = append(tokens, gqlToken{kind: gqlTokString, value: b.String()})
			continue
		}
		// Quoted string: "..."
		if c == '"' {
			i++
			var b strings.Builder
			for i < n {
				if src[i] == '\\' && i+1 < n {
					i++
					b.WriteByte(src[i])
					i++
					continue
				}
				if src[i] == '"' {
					i++
					break
				}
				if src[i] == '\n' || src[i] == '\r' {
					break
				}
				b.WriteByte(src[i])
				i++
			}
			tokens = append(tokens, gqlToken{kind: gqlTokString, value: b.String()})
			continue
		}
		// Identifier / name.
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' {
			start := i
			i++
			for i < n && ((src[i] >= 'a' && src[i] <= 'z') || (src[i] >= 'A' && src[i] <= 'Z') || (src[i] >= '0' && src[i] <= '9') || src[i] == '_') {
				i++
			}
			tokens = append(tokens, gqlToken{kind: gqlTokName, value: src[start:i]})
			continue
		}
		// Single-byte punctuation (including :, $, (, )).
		tokens = append(tokens, gqlToken{kind: gqlTokPunct, value: string(c)})
		i++
	}
	return tokens
}
