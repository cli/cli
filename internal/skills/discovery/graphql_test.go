package discovery

import (
	"crypto/sha1" //nolint:gosec // Git blob SHA-1 test helper.
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net/http"
	"testing"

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
									"name":   "main",
									"target": map[string]any{"oid": "head-sha"},
								},
							},
						},
					}),
				)
			},
			wantRepoID: 100,
			wantVis:    RepoVisibilityPublic,
			wantRef:    "refs/tags/v2.0.0",
			wantSHA:    "rel-sha",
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
									"name":   "main",
									"target": map[string]any{"oid": "head-sha"},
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
			wantRepoID:     200,
			wantVis:        RepoVisibilityPrivate,
			wantRef:        "refs/heads/main",
			wantSHA:        "head-sha",
			wantPrefetched: true,
			wantCachedSHA:  skillSHA,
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
									"name":   "main",
									"target": map[string]any{"oid": "different-head-sha"},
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
			wantRepoID:     201,
			wantVis:        RepoVisibilityPublic,
			wantRef:        "refs/tags/v1.0.0",
			wantSHA:        "release-sha",
			wantPrefetched: false,
			wantCachedSHA:  skillSHA,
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
}
