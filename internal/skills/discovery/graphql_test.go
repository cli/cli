package discovery

import (
	"bytes"
	"crypto/sha1" //nolint:gosec // Git blob SHA-1 test helper.
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cli/cli/v2/api"
	"github.com/cli/cli/v2/pkg/httpmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testBlobSHA1(content string) string {
	h := sha1.New() //nolint:gosec // Git blob SHA-1 test helper.
	_, _ = fmt.Fprintf(h, "blob %d\x00%s", len(content), content)
	return hex.EncodeToString(h.Sum(nil))
}

func TestResolveRepoAndRef(t *testing.T) {
	skillContent := "---\nname: git-commit\ndescription: Writes commits\n---\n# Body\n"
	skillSHA := testBlobSHA1(skillContent)

	tests := []struct {
		name              string
		version           string
		prefetchPath      string
		stubs             func(*httpmock.Registry)
		wantRepoID        int64
		wantVis           RepoVisibility
		wantRef           string
		wantSHA           string
		wantHeadOID       string
		wantHeadTreeOID   string
		wantPrefetched    bool
		wantPrefetchedErr string
		wantCachedSHA     string
		wantErr           string
	}{
		{
			name: "latest release wins over default branch",
			stubs: func(reg *httpmock.Registry) {
				reg.Register(
					httpmock.GraphQL("query SkillResolveLatest"),
					httpmock.JSONResponse(map[string]any{
						"data": map[string]any{
							"repository": map[string]any{
								"databaseId": 100,
								"visibility": "PUBLIC",
								"latestRelease": map[string]any{
									"tagName":   "v2.0.0",
									"tagCommit": map[string]any{"oid": "rel-sha"},
								},
								"defaultBranchRef": map[string]any{
									"name": "main",
									"target": map[string]any{
										"oid":  "head-sha",
										"tree": map[string]any{"oid": "head-tree-sha"},
									},
								},
							},
						},
					}),
				)
			},
			wantRepoID:      100,
			wantVis:         RepoVisibilityPublic,
			wantRef:         "refs/tags/v2.0.0",
			wantSHA:         "rel-sha",
			wantHeadOID:     "head-sha",
			wantHeadTreeOID: "head-tree-sha",
		},
		{
			name:         "falls back to default branch and uses HEAD prefetch",
			prefetchPath: "skills/git-commit",
			stubs: func(reg *httpmock.Registry) {
				reg.Register(
					httpmock.GraphQL("query SkillResolveLatest"),
					httpmock.JSONResponse(map[string]any{
						"data": map[string]any{
							"repository": map[string]any{
								"databaseId":    200,
								"visibility":    "PRIVATE",
								"latestRelease": nil,
								"defaultBranchRef": map[string]any{
									"name": "main",
									"target": map[string]any{
										"oid":  "head-sha",
										"tree": map[string]any{"oid": "head-tree-sha"},
									},
								},
								"prefetched": map[string]any{
									"__typename": "Tree",
									"oid":        "tree-sha",
									"entries": []map[string]any{
										{
											"name": "SKILL.md",
											"path": "skills/git-commit/SKILL.md",
											"type": "blob",
											"oid":  skillSHA,
											"size": len(skillContent),
										},
									},
								},
								"prefetchedSkillMD": map[string]any{
									"oid":         skillSHA,
									"text":        skillContent,
									"byteSize":    len(skillContent),
									"isBinary":    false,
									"isTruncated": false,
								},
							},
						},
					}),
				)
			},
			wantRepoID:      200,
			wantVis:         RepoVisibilityPrivate,
			wantRef:         "refs/heads/main",
			wantSHA:         "head-sha",
			wantHeadOID:     "head-sha",
			wantHeadTreeOID: "head-tree-sha",
			wantPrefetched:  true,
			wantCachedSHA:   skillSHA,
		},
		{
			name:         "non-HEAD latest release still caches verified blobs by OID",
			prefetchPath: "skills/git-commit",
			stubs: func(reg *httpmock.Registry) {
				reg.Register(
					httpmock.GraphQL("query SkillResolveLatest"),
					httpmock.JSONResponse(map[string]any{
						"data": map[string]any{
							"repository": map[string]any{
								"databaseId": 201,
								"visibility": "PUBLIC",
								"latestRelease": map[string]any{
									"tagName":   "v1.0.0",
									"tagCommit": map[string]any{"oid": "release-sha"},
								},
								"defaultBranchRef": map[string]any{
									"name": "main",
									"target": map[string]any{
										"oid":  "different-head-sha",
										"tree": map[string]any{"oid": "different-head-tree-sha"},
									},
								},
								"prefetched": map[string]any{
									"__typename": "Tree",
									"oid":        "tree-sha",
									"entries": []map[string]any{
										{
											"name": "SKILL.md",
											"path": "skills/git-commit/SKILL.md",
											"type": "blob",
											"oid":  skillSHA,
											"size": len(skillContent),
										},
									},
								},
								"prefetchedSkillMD": map[string]any{
									"oid":         skillSHA,
									"text":        skillContent,
									"byteSize":    len(skillContent),
									"isBinary":    false,
									"isTruncated": false,
								},
							},
						},
					}),
				)
			},
			wantRepoID:      201,
			wantVis:         RepoVisibilityPublic,
			wantRef:         "refs/tags/v1.0.0",
			wantSHA:         "release-sha",
			wantHeadOID:     "different-head-sha",
			wantHeadTreeOID: "different-head-tree-sha",
			wantPrefetched:  false,
			wantCachedSHA:   skillSHA,
		},
		{
			name:    "explicit annotated tag via refs/tags/",
			version: "refs/tags/v1.2.3",
			stubs: func(reg *httpmock.Registry) {
				reg.Register(
					httpmock.GraphQL("query SkillResolveTag"),
					httpmock.JSONResponse(map[string]any{
						"data": map[string]any{
							"repository": map[string]any{
								"databaseId": 300,
								"visibility": "PUBLIC",
								"ref": map[string]any{
									"target": map[string]any{
										"__typename": "Tag",
										"oid":        "tag-obj-sha",
										"target": map[string]any{
											"__typename": "Commit",
											"oid":        "deref-commit-sha",
										},
									},
								},
							},
						},
					}),
				)
			},
			wantRepoID: 300,
			wantVis:    RepoVisibilityPublic,
			wantRef:    "refs/tags/v1.2.3",
			wantSHA:    "deref-commit-sha",
		},
		{
			name:    "explicit branch via refs/heads/",
			version: "refs/heads/feature/fast",
			stubs: func(reg *httpmock.Registry) {
				reg.Register(
					httpmock.GraphQL("query SkillResolveBranch"),
					httpmock.JSONResponse(map[string]any{
						"data": map[string]any{
							"repository": map[string]any{
								"databaseId": 301,
								"visibility": "INTERNAL",
								"ref": map[string]any{
									"target": map[string]any{"oid": "branch-sha"},
								},
							},
						},
					}),
				)
			},
			wantRepoID: 301,
			wantVis:    RepoVisibilityInternal,
			wantRef:    "refs/heads/feature/fast",
			wantSHA:    "branch-sha",
		},
		{
			name:    "short ref prefers branch over tag when both exist",
			version: "v1",
			stubs: func(reg *httpmock.Registry) {
				reg.Register(
					httpmock.GraphQL("query SkillResolveRef"),
					httpmock.JSONResponse(map[string]any{
						"data": map[string]any{
							"repository": map[string]any{
								"databaseId": 302,
								"visibility": "PUBLIC",
								"branch":     map[string]any{"target": map[string]any{"oid": "branch-oid"}},
								"tag":        map[string]any{"target": map[string]any{"__typename": "Commit", "oid": "tag-oid"}},
								"commit":     nil,
							},
						},
					}),
				)
			},
			wantRepoID: 302,
			wantVis:    RepoVisibilityPublic,
			wantRef:    "refs/heads/v1",
			wantSHA:    "branch-oid",
		},
		{
			name:    "short ref falls back to commit SHA",
			version: "deadbeef",
			stubs: func(reg *httpmock.Registry) {
				reg.Register(
					httpmock.GraphQL("query SkillResolveRef"),
					httpmock.JSONResponse(map[string]any{
						"data": map[string]any{
							"repository": map[string]any{
								"databaseId": 303,
								"visibility": "PUBLIC",
								"branch":     nil,
								"tag":        nil,
								"commit":     map[string]any{"oid": "deadbeef1234567890abcdef1234567890abcdef"},
							},
						},
					}),
				)
			},
			wantRepoID: 303,
			wantVis:    RepoVisibilityPublic,
			wantRef:    "deadbeef1234567890abcdef1234567890abcdef",
			wantSHA:    "deadbeef1234567890abcdef1234567890abcdef",
		},
		{
			name:    "unknown short ref returns error",
			version: "nope",
			stubs: func(reg *httpmock.Registry) {
				reg.Register(
					httpmock.GraphQL("query SkillResolveRef"),
					httpmock.JSONResponse(map[string]any{
						"data": map[string]any{
							"repository": map[string]any{
								"databaseId": 304,
								"visibility": "PUBLIC",
								"branch":     nil,
								"tag":        nil,
								"commit":     nil,
							},
						},
					}),
				)
			},
			wantErr: `ref "nope" not found`,
		},
		{
			name: "missing repository returns RepoLookupError",
			stubs: func(reg *httpmock.Registry) {
				reg.Register(
					httpmock.GraphQL("query SkillResolveLatest"),
					httpmock.StatusStringResponse(500, "boom"),
				)
			},
			wantErr: "could not look up repository monalisa/skills-repo",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reg := &httpmock.Registry{}
			defer reg.Verify(t)
			tt.stubs(reg)
			client := api.NewClientFromHTTP(&http.Client{Transport: reg})
			cache := NewBlobCache()

			got, err := ResolveRepoAndRef(client, "github.com", "monalisa", "skills-repo", tt.version, PrefetchOptions{SkillPath: tt.prefetchPath, IncludeTree: tt.prefetchPath != ""}, cache)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantRepoID, got.Repository.ID)
			assert.Equal(t, tt.wantVis, got.Repository.Visibility)
			assert.Equal(t, tt.wantRef, got.Ref.Ref)
			assert.Equal(t, tt.wantSHA, got.Ref.SHA)
			assert.Equal(t, tt.wantHeadOID, got.HeadOID)
			assert.Equal(t, tt.wantHeadTreeOID, got.HeadTreeOID)
			assert.Equal(t, tt.wantPrefetched, got.PrefetchedFound)
			if tt.wantPrefetched {
				require.NoError(t, got.PrefetchedErr)
				require.NotNil(t, got.PrefetchedSkill)
				assert.Len(t, got.PrefetchedSkill.Files, 1)
			}
			if tt.wantCachedSHA != "" {
				raw, ok := cache.Get(tt.wantCachedSHA)
				require.True(t, ok)
				assert.Equal(t, skillContent, string(raw))
			}
		})
	}
}

func TestDiscoverSkillByPathGraphQL(t *testing.T) {
	skillMD := "---\nname: my-skill\n---\n# Skill\n"
	skillSHA := testBlobSHA1(skillMD)
	refMD := "# Ref\n"
	refSHA := testBlobSHA1(refMD)

	tests := []struct {
		name      string
		skillPath string
		stubs     func(*httpmock.Registry)
		wantFiles int
		wantErr   string
	}{
		{
			name:      "flat skill populates Files and caches SKILL.md",
			skillPath: "skills/my-skill",
			stubs: func(reg *httpmock.Registry) {
				reg.Register(
					httpmock.GraphQL("query SkillByPath"),
					httpmock.JSONResponse(map[string]any{
						"data": map[string]any{
							"repository": map[string]any{
								"skillObj": map[string]any{
									"__typename": "Tree",
									"oid":        "tree-1",
									"entries": []map[string]any{
										{"name": "SKILL.md", "path": "skills/my-skill/SKILL.md", "type": "blob", "oid": skillSHA},
										{"name": "README.md", "path": "skills/my-skill/README.md", "type": "blob", "oid": refSHA},
									},
								},
								"skillMD": map[string]any{
									"oid": skillSHA, "text": skillMD, "byteSize": len(skillMD), "isBinary": false, "isTruncated": false,
								},
							},
						},
					}),
				)
			},
			wantFiles: 2,
		},
		{
			name:      "skill with subdirectories leaves Files empty so DiscoverSkillFiles enumerates all",
			skillPath: "skills/my-skill",
			stubs: func(reg *httpmock.Registry) {
				reg.Register(
					httpmock.GraphQL("query SkillByPath"),
					httpmock.JSONResponse(map[string]any{
						"data": map[string]any{
							"repository": map[string]any{
								"skillObj": map[string]any{
									"__typename": "Tree",
									"oid":        "tree-nested",
									"entries": []map[string]any{
										{"name": "SKILL.md", "path": "skills/my-skill/SKILL.md", "type": "blob", "oid": skillSHA},
										{"name": "references", "path": "skills/my-skill/references", "type": "tree", "oid": "tree-ref"},
									},
								},
								"skillMD": map[string]any{
									"oid": skillSHA, "text": skillMD, "byteSize": len(skillMD), "isBinary": false, "isTruncated": false,
								},
							},
						},
					}),
				)
			},
			wantFiles: 0,
		},
		{
			name:      "missing directory returns not found error",
			skillPath: "skills/missing",
			stubs: func(reg *httpmock.Registry) {
				reg.Register(
					httpmock.GraphQL("query SkillByPath"),
					httpmock.JSONResponse(map[string]any{
						"data": map[string]any{"repository": map[string]any{"skillObj": nil}},
					}),
				)
			},
			wantErr: `skill directory "skills/missing" not found`,
		},
		{
			name:      "invalid skill name fails without HTTP calls",
			skillPath: "skills/.bad",
			stubs:     func(_ *httpmock.Registry) {},
			wantErr:   `invalid skill name ".bad"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reg := &httpmock.Registry{}
			defer reg.Verify(t)
			tt.stubs(reg)
			client := api.NewClientFromHTTP(&http.Client{Transport: reg})
			cache := NewBlobCache()

			skill, err := DiscoverSkillByPathGraphQL(client, "github.com", "monalisa", "skills-repo", "abc123", tt.skillPath, cache)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Len(t, skill.Files, tt.wantFiles)
			_, ok := cache.Get(skillSHA)
			assert.True(t, ok, "SKILL.md should be cached")
		})
	}
}

func TestFetchBlobs(t *testing.T) {
	textA := "alpha content\n"
	shaA := testBlobSHA1(textA)
	textB := "beta content\n"
	shaB := testBlobSHA1(textB)
	mismatchedRaw := "raw\x00bytes"
	shaMismatch := testBlobSHA1(mismatchedRaw)
	binaryRaw := "\x89PNG\r\n"
	shaBin := testBlobSHA1(binaryRaw)

	t.Run("handles duplicate cached SHAs without panicking or issuing HTTP calls", func(t *testing.T) {
		reg := &httpmock.Registry{}
		defer reg.Verify(t)
		client := api.NewClientFromHTTP(&http.Client{Transport: reg})
		cache := NewBlobCache()
		cache.Set(shaA, []byte(textA))

		files := []SkillFile{
			{Path: "a1.txt", SHA: shaA, Size: len(textA)},
			{Path: "a2.txt", SHA: shaA, Size: len(textA)},
		}
		got, errs := FetchBlobs(client, "github.com", "monalisa", "skills-repo", files, cache)
		assert.Empty(t, errs)
		assert.Equal(t, []byte(textA), got[shaA])
	})

	t.Run("batches text blobs via GraphQL and falls back to REST for mismatch, binary, and large files", func(t *testing.T) {
		reg := &httpmock.Registry{}
		defer reg.Verify(t)
		reg.Register(
			httpmock.GraphQL("query SkillFetchBlobs"),
			httpmock.JSONResponse(map[string]any{
				"data": map[string]any{
					"repository": map[string]any{
						"b0": map[string]any{"text": textA, "byteSize": len(textA), "isBinary": false, "isTruncated": false},
						"b1": map[string]any{"text": "wrong text", "byteSize": len(mismatchedRaw), "isBinary": false, "isTruncated": false},
					},
				},
			}),
		)
		reg.Register(
			httpmock.REST("GET", fmt.Sprintf("repos/monalisa/skills-repo/git/blobs/%s", shaMismatch)),
			httpmock.JSONResponse(map[string]any{
				"sha": shaMismatch, "encoding": "base64",
				"content": base64.StdEncoding.EncodeToString([]byte(mismatchedRaw)),
			}),
		)
		reg.Register(
			httpmock.REST("GET", fmt.Sprintf("repos/monalisa/skills-repo/git/blobs/%s", shaBin)),
			httpmock.JSONResponse(map[string]any{
				"sha": shaBin, "encoding": "base64",
				"content": base64.StdEncoding.EncodeToString([]byte(binaryRaw)),
			}),
		)
		reg.Register(
			httpmock.REST("GET", fmt.Sprintf("repos/monalisa/skills-repo/git/blobs/%s", shaB)),
			httpmock.JSONResponse(map[string]any{
				"sha": shaB, "encoding": "base64",
				"content": base64.StdEncoding.EncodeToString([]byte(textB)),
			}),
		)

		client := api.NewClientFromHTTP(&http.Client{Transport: reg})
		cache := NewBlobCache()
		files := []SkillFile{
			{Path: "a.md", SHA: shaA, Size: len(textA)},
			{Path: "mismatched.md", SHA: shaMismatch, Size: len(mismatchedRaw)},
			{Path: "img.png", SHA: shaBin, Size: len(binaryRaw)},
			{Path: "huge.txt", SHA: shaB, Size: gqlMaxBlobSize},
		}

		got, errs := FetchBlobs(client, "github.com", "monalisa", "skills-repo", files, cache)
		assert.Empty(t, errs)
		assert.Equal(t, []byte(textA), got[shaA])
		assert.Equal(t, []byte(mismatchedRaw), got[shaMismatch])
		assert.Equal(t, []byte(binaryRaw), got[shaBin])
		assert.Equal(t, []byte(textB), got[shaB])
	})

	t.Run("falls back to REST when GraphQL batch returns an error", func(t *testing.T) {
		reg := &httpmock.Registry{}
		defer reg.Verify(t)
		reg.Register(
			httpmock.GraphQL("query SkillFetchBlobs"),
			httpmock.StatusStringResponse(502, "bad gateway"),
		)
		reg.Register(
			httpmock.REST("GET", fmt.Sprintf("repos/monalisa/skills-repo/git/blobs/%s", shaA)),
			httpmock.JSONResponse(map[string]any{
				"sha": shaA, "encoding": "base64",
				"content": base64.StdEncoding.EncodeToString([]byte(textA)),
			}),
		)
		reg.Register(
			httpmock.REST("GET", fmt.Sprintf("repos/monalisa/skills-repo/git/blobs/%s", shaB)),
			httpmock.JSONResponse(map[string]any{
				"sha": shaB, "encoding": "base64",
				"content": base64.StdEncoding.EncodeToString([]byte(textB)),
			}),
		)

		client := api.NewClientFromHTTP(&http.Client{Transport: reg})
		got, errs := FetchBlobs(client, "github.com", "monalisa", "skills-repo", []SkillFile{
			{Path: "a.md", SHA: shaA, Size: len(textA)},
			{Path: "b.md", SHA: shaB, Size: len(textB)},
		}, nil)
		assert.Empty(t, errs)
		assert.Equal(t, []byte(textA), got[shaA])
		assert.Equal(t, []byte(textB), got[shaB])
	})

	t.Run("reads raw bytes directly when REST responds with param=raw media type", func(t *testing.T) {
		reg := &httpmock.Registry{}
		defer reg.Verify(t)
		reg.Register(
			func(req *http.Request) bool {
				return req.Header.Get("Accept") == "application/vnd.github.raw+json" &&
					httpmock.REST("GET", fmt.Sprintf("repos/monalisa/skills-repo/git/blobs/%s", shaBin))(req)
			},
			httpmock.WithHeader(
				httpmock.StringResponse(binaryRaw),
				"X-GitHub-Media-Type", "github.v3; param=raw; format=json",
			),
		)

		client := api.NewClientFromHTTP(&http.Client{Transport: reg})
		got, errs := FetchBlobs(client, "github.com", "monalisa", "skills-repo", []SkillFile{
			{Path: "img.png", SHA: shaBin, Size: len(binaryRaw)},
		}, nil)
		assert.Empty(t, errs)
		assert.Equal(t, []byte(binaryRaw), got[shaBin])
	})

	// Helper to decode a GraphQL request's variables and return matching blobs.
	makeGraphQLBlobResponder := func(t *testing.T, contents map[string]string, failOnSHA string, mu *sync.Mutex, recorded *[]map[string]any) httpmock.Responder {
		t.Helper()
		return func(req *http.Request) (*http.Response, error) {
			var payload struct {
				Query     string         `json:"query"`
				Variables map[string]any `json:"variables"`
			}
			bodyBytes, err := io.ReadAll(req.Body)
			require.NoError(t, err)
			require.NoError(t, json.Unmarshal(bodyBytes, &payload))

			mu.Lock()
			*recorded = append(*recorded, payload.Variables)
			mu.Unlock()

			repoFields := make(map[string]any)
			for k, v := range payload.Variables {
				if !strings.HasPrefix(k, "o") || k == "owner" {
					continue
				}
				sha, _ := v.(string)
				if failOnSHA != "" && sha == failOnSHA {
					return &http.Response{
						StatusCode: http.StatusBadGateway,
						Body:       io.NopCloser(strings.NewReader("bad gateway")),
						Header:     make(http.Header),
						Request:    req,
					}, nil
				}
				txt := contents[sha]
				idxStr := strings.TrimPrefix(k, "o")
				repoFields["b"+idxStr] = map[string]any{
					"text":        txt,
					"byteSize":    len(txt),
					"isBinary":    false,
					"isTruncated": false,
				}
			}

			respBytes, err := json.Marshal(map[string]any{
				"data": map[string]any{"repository": repoFields},
			})
			require.NoError(t, err)
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(bytes.NewReader(respBytes)),
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Request:    req,
			}, nil
		}
	}

	t.Run("count boundary: gqlMaxBlobsPerBatch fits in 1 batch and +1 splits into 2 batches", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			count       int
			wantBatches int
		}{
			{name: "exact limit fits in 1 batch", count: gqlMaxBlobsPerBatch, wantBatches: 1},
			{name: "limit plus one splits into 2 batches", count: gqlMaxBlobsPerBatch + 1, wantBatches: 2},
		} {
			t.Run(tc.name, func(t *testing.T) {
				files := make([]SkillFile, tc.count)
				contents := make(map[string]string, tc.count)
				for i := range tc.count {
					txt := fmt.Sprintf("blob content #%03d\n", i)
					sha := testBlobSHA1(txt)
					contents[sha] = txt
					files[i] = SkillFile{Path: fmt.Sprintf("f%03d.md", i), SHA: sha, Size: len(txt)}
				}

				var mu sync.Mutex
				var recorded []map[string]any
				reg := &httpmock.Registry{}
				defer reg.Verify(t)
				for range tc.wantBatches {
					reg.Register(
						httpmock.GraphQL("query SkillFetchBlobs"),
						makeGraphQLBlobResponder(t, contents, "", &mu, &recorded),
					)
				}

				client := api.NewClientFromHTTP(&http.Client{Transport: reg})
				got, errs := FetchBlobs(client, "github.com", "monalisa", "skills-repo", files, nil)
				assert.Empty(t, errs)
				assert.Len(t, recorded, tc.wantBatches)

				seenVars := make(map[string]bool, tc.count)
				for _, vars := range recorded {
					assert.Equal(t, "monalisa", vars["owner"])
					assert.Equal(t, "skills-repo", vars["repo"])
					batchOIDs := 0
					for k, v := range vars {
						if strings.HasPrefix(k, "o") && k != "owner" {
							batchOIDs++
							sha, _ := v.(string)
							assert.False(t, seenVars[sha], "duplicate OID %s across batches", sha)
							seenVars[sha] = true
						}
					}
					assert.LessOrEqual(t, batchOIDs, gqlMaxBlobsPerBatch)
				}
				assert.Len(t, seenVars, tc.count)
				for sha, want := range contents {
					assert.Equal(t, []byte(want), got[sha])
				}
			})
		}
	})

	t.Run("byte-budget boundary splits blobs and supports per-batch REST fallback", func(t *testing.T) {
		// Three blobs each reporting 300 KiB: two fit in gqlMaxBytesPerBatch
		// (600 KiB <= 768 KiB) while the third overflows into a second batch.
		const reportedSize = 300 * 1024
		text1 := "large-blob-1\n"
		text2 := "large-blob-2\n"
		text3 := "large-blob-3\n"
		sha1 := testBlobSHA1(text1)
		sha2 := testBlobSHA1(text2)
		sha3 := testBlobSHA1(text3)
		contents := map[string]string{sha1: text1, sha2: text2, sha3: text3}

		var mu sync.Mutex
		var recorded []map[string]any
		reg := &httpmock.Registry{}
		defer reg.Verify(t)

		// Fail whichever batch carries sha3 (which is placed alone in the 2nd
		// bin by FFD bin packing since all three have identical size).
		for range 2 {
			reg.Register(
				httpmock.GraphQL("query SkillFetchBlobs"),
				makeGraphQLBlobResponder(t, contents, sha3, &mu, &recorded),
			)
		}
		// Only the failed batch's blob (sha3) should fall back to REST.
		reg.Register(
			httpmock.REST("GET", fmt.Sprintf("repos/monalisa/skills-repo/git/blobs/%s", sha3)),
			httpmock.JSONResponse(map[string]any{
				"sha": sha3, "encoding": "base64",
				"content": base64.StdEncoding.EncodeToString([]byte(text3)),
			}),
		)

		client := api.NewClientFromHTTP(&http.Client{Transport: reg})
		got, errs := FetchBlobs(client, "github.com", "monalisa", "skills-repo", []SkillFile{
			{Path: "one.md", SHA: sha1, Size: reportedSize},
			{Path: "two.md", SHA: sha2, Size: reportedSize},
			{Path: "three.md", SHA: sha3, Size: reportedSize},
		}, nil)
		assert.Empty(t, errs)
		require.Len(t, recorded, 2)

		var batchSizes []int
		seenVars := make(map[string]bool, 3)
		for _, vars := range recorded {
			assert.Equal(t, "monalisa", vars["owner"])
			assert.Equal(t, "skills-repo", vars["repo"])
			n := 0
			for k, v := range vars {
				if strings.HasPrefix(k, "o") && k != "owner" {
					n++
					seenVars[v.(string)] = true
				}
			}
			batchSizes = append(batchSizes, n)
		}
		assert.ElementsMatch(t, []int{2, 1}, batchSizes)
		assert.Equal(t, map[string]bool{sha1: true, sha2: true, sha3: true}, seenVars)
		assert.Equal(t, []byte(text1), got[sha1])
		assert.Equal(t, []byte(text2), got[sha2])
		assert.Equal(t, []byte(text3), got[sha3])
	})
}

func TestBlobCacheBoundsAndDiskSpill(t *testing.T) {
	t.Run("enforces in-memory byte cap when disk spill is disabled", func(t *testing.T) {
		cache := NewBlobCacheWithLimit(20)
		defer func() { _ = cache.Close() }()

		cache.Set("sha-small", []byte("0123456789")) // 10 bytes, fits
		cache.Set("sha-over", []byte("0123456789abcde"))

		got, ok := cache.Get("sha-small")
		require.True(t, ok)
		assert.Equal(t, "0123456789", string(got))

		_, ok = cache.Get("sha-over")
		assert.False(t, ok, "entry exceeding remaining RAM cap should not be cached in memory")
		assert.Equal(t, 10, cache.usedBytes)
	})

	t.Run("spills overflow entries to disk and cleans up on Close", func(t *testing.T) {
		cache := NewBlobCacheWithLimit(16)
		cache.EnableDiskSpill()

		cache.Set("sha-ram", []byte("in-memory"))           // 9 bytes -> RAM
		cache.Set("sha-disk", []byte("spilled-to-disk-12")) // 18 bytes -> disk spill

		assert.Equal(t, 9, cache.usedBytes)
		require.NotEmpty(t, cache.spillDir)
		spillDir := cache.spillDir

		gotRAM, ok := cache.Get("sha-ram")
		require.True(t, ok)
		assert.Equal(t, "in-memory", string(gotRAM))

		gotDisk, ok := cache.Get("sha-disk")
		require.True(t, ok)
		assert.Equal(t, "spilled-to-disk-12", string(gotDisk))

		require.NoError(t, cache.Close())
		_, statErr := os.Stat(spillDir)
		assert.True(t, os.IsNotExist(statErr), "Close should remove temporary spill directory")
	})
}

func TestFetchBlobsFuncBoundsInFlightBytes(t *testing.T) {
	recordPeak := func(active, peak *atomic.Int32) {
		cur := active.Add(1)
		for {
			prev := peak.Load()
			if cur <= prev || peak.CompareAndSwap(prev, cur) {
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
		active.Add(-1)
	}

	t.Run("serializes known oversized REST blobs under budget", func(t *testing.T) {
		blobs := make(map[string]string, 4)
		files := make([]SkillFile, 4)
		for i := range 4 {
			txt := fmt.Sprintf("oversized-blob-%d-%s", i, strings.Repeat("x", 180))
			sha := testBlobSHA1(txt)
			blobs[sha] = txt
			// Use .png so all 4 route directly to concurrent REST workers.
			files[i] = SkillFile{Path: fmt.Sprintf("asset-%d.png", i), SHA: sha, Size: len(txt)}
		}

		var active, peak atomic.Int32
		reg := &httpmock.Registry{}
		defer reg.Verify(t)
		for sha, txt := range blobs {
			encoded := base64.StdEncoding.EncodeToString([]byte(txt))
			reg.Register(
				httpmock.REST("GET", fmt.Sprintf("repos/monalisa/skills-repo/git/blobs/%s", sha)),
				func(req *http.Request) (*http.Response, error) {
					recordPeak(&active, &peak)
					return httpmock.JSONResponse(map[string]any{
						"sha": sha, "encoding": "base64", "content": encoded,
					})(req)
				},
			)
		}

		client := api.NewClientFromHTTP(&http.Client{Transport: reg})
		cache := NewBlobCache()

		var mu sync.Mutex
		delivered := make(map[string][]byte, len(blobs))
		// Budget (100 bytes) is smaller than each blob (~196 bytes), so at most
		// one oversized blob may be buffered in flight at any time.
		fetchBlobsFuncWithBudget(client, "github.com", "monalisa", "skills-repo", files, cache, false, 100, func(sha string, data []byte, err error) {
			require.NoError(t, err)
			mu.Lock()
			delivered[sha] = data
			mu.Unlock()
		})

		assert.Equal(t, int32(1), peak.Load(), "oversized blobs should be serialized by byte budget")
		assert.Len(t, delivered, len(blobs))
		for sha, want := range blobs {
			assert.Equal(t, []byte(want), delivered[sha])
			_, cached := cache.Get(sha)
			assert.False(t, cached, "cacheBlobs=false must not retain downloaded blobs in cache")
		}
	})

	t.Run("serializes zero-size REST blobs under default 16 MiB budget", func(t *testing.T) {
		blobs := make(map[string]string, 4)
		files := make([]SkillFile, 4)
		for i := range 4 {
			txt := fmt.Sprintf("unknown-size-png-%d", i)
			sha := testBlobSHA1(txt)
			blobs[sha] = txt
			// Flat GraphQL path installs produce SkillFiles with Size: 0.
			files[i] = SkillFile{Path: fmt.Sprintf("asset-%d.png", i), SHA: sha, Size: 0}
		}

		var active, peak atomic.Int32
		reg := &httpmock.Registry{}
		defer reg.Verify(t)
		for sha, txt := range blobs {
			encoded := base64.StdEncoding.EncodeToString([]byte(txt))
			reg.Register(
				httpmock.REST("GET", fmt.Sprintf("repos/monalisa/skills-repo/git/blobs/%s", sha)),
				func(req *http.Request) (*http.Response, error) {
					recordPeak(&active, &peak)
					return httpmock.JSONResponse(map[string]any{
						"sha": sha, "encoding": "base64", "content": encoded,
					})(req)
				},
			)
		}

		client := api.NewClientFromHTTP(&http.Client{Transport: reg})
		cache := NewBlobCache()

		var mu sync.Mutex
		delivered := make(map[string][]byte, len(blobs))
		// Even under the full 16 MiB default budget, unknown-size REST blobs
		// reserve the full capacity so large unknown binaries cannot download
		// concurrently and exhaust memory.
		FetchBlobsFunc(client, "github.com", "monalisa", "skills-repo", files, cache, false, func(sha string, data []byte, err error) {
			require.NoError(t, err)
			mu.Lock()
			delivered[sha] = data
			mu.Unlock()
		})

		assert.Equal(t, int32(1), peak.Load(), "unknown-size REST blobs should reserve full budget and run one at a time")
		assert.Len(t, delivered, len(blobs))
		for sha, want := range blobs {
			assert.Equal(t, []byte(want), delivered[sha])
		}
	})

	t.Run("splits and bounds zero-size GraphQL batches conservatively", func(t *testing.T) {
		blobs := make(map[string]string, 4)
		files := make([]SkillFile, 4)
		for i := range 4 {
			txt := fmt.Sprintf("unknown-size-doc-%d\n", i)
			sha := testBlobSHA1(txt)
			blobs[sha] = txt
			files[i] = SkillFile{Path: fmt.Sprintf("doc-%d.md", i), SHA: sha, Size: 0}
		}

		var active, peak atomic.Int32
		var mu sync.Mutex
		var batchCounts []int

		reg := &httpmock.Registry{}
		defer reg.Verify(t)
		for range len(files) {
			reg.Register(
				httpmock.GraphQL("query SkillFetchBlobs"),
				func(req *http.Request) (*http.Response, error) {
					recordPeak(&active, &peak)
					var payload struct {
						Variables map[string]any `json:"variables"`
					}
					bodyBytes, err := io.ReadAll(req.Body)
					require.NoError(t, err)
					require.NoError(t, json.Unmarshal(bodyBytes, &payload))

					repoFields := make(map[string]any)
					oids := 0
					for k, v := range payload.Variables {
						if !strings.HasPrefix(k, "o") || k == "owner" {
							continue
						}
						oids++
						sha := v.(string)
						txt := blobs[sha]
						idx := strings.TrimPrefix(k, "o")
						repoFields["b"+idx] = map[string]any{
							"text":        txt,
							"byteSize":    len(txt),
							"isBinary":    false,
							"isTruncated": false,
						}
					}
					mu.Lock()
					batchCounts = append(batchCounts, oids)
					mu.Unlock()

					respBytes, err := json.Marshal(map[string]any{
						"data": map[string]any{"repository": repoFields},
					})
					require.NoError(t, err)
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(bytes.NewReader(respBytes)),
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Request:    req,
					}, nil
				},
			)
		}

		client := api.NewClientFromHTTP(&http.Client{Transport: reg})
		delivered := make(map[string][]byte, len(blobs))
		// With budget equal to gqlUnknownBlobSizeEstimate (512 KiB), each
		// unknown-size GraphQL blob forms its own batch and runs one at a time.
		fetchBlobsFuncWithBudget(client, "github.com", "monalisa", "skills-repo", files, nil, false, gqlUnknownBlobSizeEstimate, func(sha string, data []byte, err error) {
			require.NoError(t, err)
			mu.Lock()
			delivered[sha] = data
			mu.Unlock()
		})

		assert.Equal(t, int32(1), peak.Load(), "unknown-size GraphQL batches should respect conservative byte estimate")
		assert.Equal(t, []int{1, 1, 1, 1}, batchCounts, "each unknown-size blob should reserve 512 KiB and not pack together into one 768 KiB batch")
		assert.Len(t, delivered, len(blobs))
		for sha, want := range blobs {
			assert.Equal(t, []byte(want), delivered[sha])
		}
	})
}

func TestFetchDescriptionsWithCache(t *testing.T) {
	cachedContent := "---\nname: cached-skill\ndescription: From cache\n---\n# Cached\n"
	cachedSHA := testBlobSHA1(cachedContent)

	sharedContent := "---\nname: shared-skill\ndescription: Shared description\n---\n# Shared\n"
	sharedSHA := testBlobSHA1(sharedContent)

	uniqueContent := "---\nname: unique-skill\ndescription: Unique description\n---\n# Unique\n"
	uniqueSHA := testBlobSHA1(uniqueContent)

	t.Run("batches real SHAs over GraphQL, deduplicates shared SHAs, reuses cache, and reports progress", func(t *testing.T) {
		cache := NewBlobCache()
		cache.Set(cachedSHA, []byte(cachedContent))

		skills := []Skill{
			{Name: "preset", Description: "Already set", BlobSHA: uniqueSHA},
			{Name: "from-cache", BlobSHA: cachedSHA},
			{Name: "shared-a", BlobSHA: sharedSHA, BlobSize: len(sharedContent)},
			{Name: "shared-b", BlobSHA: sharedSHA, BlobSize: len(sharedContent)},
			{Name: "unique", BlobSHA: uniqueSHA, BlobSize: len(uniqueContent)},
		}

		var gotVars map[string]any
		reg := &httpmock.Registry{}
		defer reg.Verify(t)
		reg.Register(
			httpmock.GraphQL("query SkillFetchBlobs"),
			func(req *http.Request) (*http.Response, error) {
				var payload struct {
					Variables map[string]any `json:"variables"`
				}
				bodyBytes, err := io.ReadAll(req.Body)
				require.NoError(t, err)
				require.NoError(t, json.Unmarshal(bodyBytes, &payload))
				gotVars = payload.Variables

				bySHA := map[string]string{
					sharedSHA: sharedContent,
					uniqueSHA: uniqueContent,
				}
				repoFields := make(map[string]any)
				for k, v := range payload.Variables {
					if !strings.HasPrefix(k, "o") || k == "owner" {
						continue
					}
					sha := v.(string)
					txt := bySHA[sha]
					idx := strings.TrimPrefix(k, "o")
					repoFields["b"+idx] = map[string]any{
						"text":        txt,
						"byteSize":    len(txt),
						"isBinary":    false,
						"isTruncated": false,
					}
				}
				respBytes, err := json.Marshal(map[string]any{
					"data": map[string]any{"repository": repoFields},
				})
				require.NoError(t, err)
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(bytes.NewReader(respBytes)),
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Request:    req,
				}, nil
			},
		)

		var progressMu sync.Mutex
		var lastDone, lastTotal int
		client := api.NewClientFromHTTP(&http.Client{Transport: reg})

		FetchDescriptionsWithCache(client, "github.com", "monalisa", "skills-repo", skills, cache, func(done, total int) {
			progressMu.Lock()
			if done > lastDone {
				lastDone = done
			}
			lastTotal = total
			progressMu.Unlock()
		})

		// Verify only the 2 uncached unique SHAs were requested over GraphQL.
		require.NotNil(t, gotVars)
		assert.Equal(t, "monalisa", gotVars["owner"])
		assert.Equal(t, "skills-repo", gotVars["repo"])
		assert.ElementsMatch(t, []any{sharedSHA, uniqueSHA}, []any{gotVars["o0"], gotVars["o1"]})
		assert.NotContains(t, gotVars, "o2")

		// Verify accurate description mapping across all 5 skills.
		assert.Equal(t, "Already set", skills[0].Description)
		assert.Equal(t, "From cache", skills[1].Description)
		assert.Equal(t, "Shared description", skills[2].Description)
		assert.Equal(t, "Shared description", skills[3].Description)
		assert.Equal(t, "Unique description", skills[4].Description)

		// Verify verified GraphQL blobs were cached for subsequent install reuse.
		gotShared, ok := cache.Get(sharedSHA)
		require.True(t, ok)
		assert.Equal(t, sharedContent, string(gotShared))
		gotUnique, ok := cache.Get(uniqueSHA)
		require.True(t, ok)
		assert.Equal(t, uniqueContent, string(gotUnique))

		// Progress should reach 4/4 (preset skill was already populated).
		assert.Equal(t, 4, lastDone)
		assert.Equal(t, 4, lastTotal)
	})

	t.Run("falls back to REST when GraphQL truncates frontmatter before closing delimiter", func(t *testing.T) {
		fullTruncatedFM := "---\nname: big-meta\ndescription: Recovered via REST\nmetadata:\n  pad: " + strings.Repeat("a", 64) + "\n---\n# Body\n"
		truncFMSHA := testBlobSHA1(fullTruncatedFM)
		// Truncated before the closing --- delimiter so GraphQL text cannot parse frontmatter.
		partialFMText := "---\nname: big-meta\ndescription: Recovered via REST\nmetadata:\n  pad: " + strings.Repeat("a", 32)

		fullTruncatedBody := "---\nname: big-body\ndescription: Parsed from leading frontmatter\n---\n" + strings.Repeat("b", 128)
		truncBodySHA := testBlobSHA1(fullTruncatedBody)
		partialBodyText := "---\nname: big-body\ndescription: Parsed from leading frontmatter\n---\n" + strings.Repeat("b", 16)

		skills := []Skill{
			{Name: "big-meta", BlobSHA: truncFMSHA, BlobSize: len(fullTruncatedFM)},
			{Name: "big-body", BlobSHA: truncBodySHA, BlobSize: len(fullTruncatedBody)},
		}

		reg := &httpmock.Registry{}
		defer reg.Verify(t)
		reg.Register(
			httpmock.GraphQL("query SkillFetchBlobs"),
			httpmock.JSONResponse(map[string]any{
				"data": map[string]any{
					"repository": map[string]any{
						"b0": map[string]any{"text": partialFMText, "byteSize": len(fullTruncatedFM), "isBinary": false, "isTruncated": true},
						"b1": map[string]any{"text": partialBodyText, "byteSize": len(fullTruncatedBody), "isBinary": false, "isTruncated": true},
					},
				},
			}),
		)
		// Only big-meta needs REST fallback; big-body already yielded a description.
		reg.Register(
			httpmock.REST("GET", fmt.Sprintf("repos/monalisa/skills-repo/git/blobs/%s", truncFMSHA)),
			httpmock.JSONResponse(map[string]any{
				"sha": truncFMSHA, "encoding": "base64",
				"content": base64.StdEncoding.EncodeToString([]byte(fullTruncatedFM)),
			}),
		)

		cache := NewBlobCache()
		var lastDone, lastTotal int
		var mu sync.Mutex
		client := api.NewClientFromHTTP(&http.Client{Transport: reg})

		FetchDescriptionsWithCache(client, "github.com", "monalisa", "skills-repo", skills, cache, func(done, total int) {
			mu.Lock()
			if done > lastDone {
				lastDone = done
			}
			lastTotal = total
			mu.Unlock()
		})

		assert.Equal(t, "Recovered via REST", skills[0].Description)
		assert.Equal(t, "Parsed from leading frontmatter", skills[1].Description)
		assert.Equal(t, 2, lastDone)
		assert.Equal(t, 2, lastTotal)

		// REST fallback result should be cached; truncated GraphQL body should not be cached.
		gotFull, ok := cache.Get(truncFMSHA)
		require.True(t, ok)
		assert.Equal(t, fullTruncatedFM, string(gotFull))
		_, cachedTrunc := cache.Get(truncBodySHA)
		assert.False(t, cachedTrunc)
	})

	t.Run("falls back to REST for all skills after GraphQL batch error", func(t *testing.T) {
		skills := []Skill{
			{Name: "skill-1", BlobSHA: sharedSHA, BlobSize: len(sharedContent)},
			{Name: "skill-2", BlobSHA: uniqueSHA, BlobSize: len(uniqueContent)},
		}

		reg := &httpmock.Registry{}
		defer reg.Verify(t)
		reg.Register(
			httpmock.GraphQL("query SkillFetchBlobs"),
			httpmock.StatusStringResponse(502, "bad gateway"),
		)
		reg.Register(
			httpmock.REST("GET", fmt.Sprintf("repos/monalisa/skills-repo/git/blobs/%s", sharedSHA)),
			httpmock.JSONResponse(map[string]any{
				"sha": sharedSHA, "encoding": "base64",
				"content": base64.StdEncoding.EncodeToString([]byte(sharedContent)),
			}),
		)
		reg.Register(
			httpmock.REST("GET", fmt.Sprintf("repos/monalisa/skills-repo/git/blobs/%s", uniqueSHA)),
			httpmock.JSONResponse(map[string]any{
				"sha": uniqueSHA, "encoding": "base64",
				"content": base64.StdEncoding.EncodeToString([]byte(uniqueContent)),
			}),
		)

		cache := NewBlobCache()
		var lastDone, lastTotal int
		var mu sync.Mutex
		client := api.NewClientFromHTTP(&http.Client{Transport: reg})

		FetchDescriptionsWithCache(client, "github.com", "monalisa", "skills-repo", skills, cache, func(done, total int) {
			mu.Lock()
			if done > lastDone {
				lastDone = done
			}
			lastTotal = total
			mu.Unlock()
		})

		assert.Equal(t, "Shared description", skills[0].Description)
		assert.Equal(t, "Unique description", skills[1].Description)
		assert.Equal(t, 2, lastDone)
		assert.Equal(t, 2, lastTotal)
		_, ok1 := cache.Get(sharedSHA)
		_, ok2 := cache.Get(uniqueSHA)
		assert.True(t, ok1)
		assert.True(t, ok2)
	})
}
