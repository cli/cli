package list

import (
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"

	fd "github.com/cli/cli/v2/internal/featuredetection"
	"github.com/cli/cli/v2/internal/ghrepo"
	prShared "github.com/cli/cli/v2/pkg/cmd/pr/shared"
	"github.com/cli/cli/v2/pkg/httpmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_ListPullRequests(t *testing.T) {
	type args struct {
		detector fd.Detector
		repo     ghrepo.Interface
		filters  prShared.FilterOptions
		limit    int
	}
	tests := []struct {
		name     string
		args     args
		httpStub func(*testing.T, *httpmock.Registry)
		wantErr  bool
	}{
		{
			name: "default",
			args: args{
				repo:  ghrepo.New("OWNER", "REPO"),
				limit: 30,
				filters: prShared.FilterOptions{
					State: "open",
				},
			},
			httpStub: func(t *testing.T, r *httpmock.Registry) {
				r.Register(
					httpmock.GraphQL(`query PullRequestList\b`),
					httpmock.GraphQLQuery(`{"data":{}}`, func(query string, vars map[string]any) {
						want := map[string]any{
							"owner": "OWNER",
							"repo":  "REPO",
							"state": []any{"OPEN"},
							"limit": float64(30),
						}
						if !reflect.DeepEqual(vars, want) {
							t.Errorf("got GraphQL variables %#v, want %#v", vars, want)
						}
					}))
			},
		},
		{
			name: "closed",
			args: args{
				repo:  ghrepo.New("OWNER", "REPO"),
				limit: 30,
				filters: prShared.FilterOptions{
					State: "closed",
				},
			},
			httpStub: func(t *testing.T, r *httpmock.Registry) {
				r.Register(
					httpmock.GraphQL(`query PullRequestList\b`),
					httpmock.GraphQLQuery(`{"data":{}}`, func(query string, vars map[string]any) {
						want := map[string]any{
							"owner": "OWNER",
							"repo":  "REPO",
							"state": []any{"CLOSED", "MERGED"},
							"limit": float64(30),
						}
						if !reflect.DeepEqual(vars, want) {
							t.Errorf("got GraphQL variables %#v, want %#v", vars, want)
						}
					}))
			},
		},
		{
			name: "with labels",
			args: args{
				// TODO advancedIssueSearchCleanup
				// No need for feature detection once GHES 3.17 support ends.
				detector: fd.AdvancedIssueSearchSupportedAsOptIn(),
				repo:     ghrepo.New("OWNER", "REPO"),
				limit:    30,
				filters: prShared.FilterOptions{
					State:  "open",
					Labels: []string{"hello", "one world"},
				},
			},
			httpStub: func(t *testing.T, r *httpmock.Registry) {
				r.Register(
					httpmock.GraphQL(`query PullRequestSearch\b`),
					httpmock.GraphQLQuery(`{"data":{}}`, func(query string, vars map[string]any) {
						want := map[string]any{
							"q":     `label:"one world" label:hello repo:OWNER/REPO state:open type:pr`,
							"type":  "ISSUE_ADVANCED",
							"limit": float64(30),
						}
						if !reflect.DeepEqual(vars, want) {
							t.Errorf("got GraphQL variables %#v, want %#v", vars, want)
						}
					}))
			},
		},
		{
			name: "with author",
			args: args{
				// TODO advancedIssueSearchCleanup
				// No need for feature detection once GHES 3.17 support ends.
				detector: fd.AdvancedIssueSearchSupportedAsOptIn(),
				repo:     ghrepo.New("OWNER", "REPO"),
				limit:    30,
				filters: prShared.FilterOptions{
					State:  "open",
					Author: "monalisa",
				},
			},
			httpStub: func(t *testing.T, r *httpmock.Registry) {
				r.Register(
					httpmock.GraphQL(`query PullRequestSearch\b`),
					httpmock.GraphQLQuery(`{"data":{}}`, func(query string, vars map[string]any) {
						want := map[string]any{
							"q":     "author:monalisa repo:OWNER/REPO state:open type:pr",
							"type":  "ISSUE_ADVANCED",
							"limit": float64(30),
						}
						if !reflect.DeepEqual(vars, want) {
							t.Errorf("got GraphQL variables %#v, want %#v", vars, want)
						}
					}))
			},
		},
		{
			name: "with search",
			args: args{
				// TODO advancedIssueSearchCleanup
				// No need for feature detection once GHES 3.17 support ends.
				detector: fd.AdvancedIssueSearchSupportedAsOptIn(),
				repo:     ghrepo.New("OWNER", "REPO"),
				limit:    30,
				filters: prShared.FilterOptions{
					State:  "open",
					Search: "one world in:title",
				},
			},
			httpStub: func(t *testing.T, r *httpmock.Registry) {
				r.Register(
					httpmock.GraphQL(`query PullRequestSearch\b`),
					httpmock.GraphQLQuery(`{"data":{}}`, func(query string, vars map[string]any) {
						want := map[string]any{
							"q":     "( one world in:title ) repo:OWNER/REPO state:open type:pr",
							"type":  "ISSUE_ADVANCED",
							"limit": float64(30),
						}
						if !reflect.DeepEqual(vars, want) {
							t.Errorf("got GraphQL variables %#v, want %#v", vars, want)
						}
					}))
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reg := &httpmock.Registry{}
			if tt.httpStub != nil {
				tt.httpStub(t, reg)
			}
			httpClient := &http.Client{Transport: reg}

			_, err := listPullRequests(httpClient, tt.args.detector, tt.args.repo, tt.args.filters, tt.args.limit)
			if (err != nil) != tt.wantErr {
				t.Errorf("ListPullRequests() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
		})
	}
}

// TODO advancedIssueSearchCleanup
// Remove this test once GHES 3.17 support ends.
func TestSearchPullRequestsAndAdvancedSearch(t *testing.T) {
	tests := []struct {
		name           string
		detector       fd.Detector
		wantSearchType string
	}{
		{
			name:           "advanced issue search not supported",
			detector:       fd.AdvancedIssueSearchUnsupported(),
			wantSearchType: "ISSUE",
		},
		{
			name:           "advanced issue search supported as opt-in",
			detector:       fd.AdvancedIssueSearchSupportedAsOptIn(),
			wantSearchType: "ISSUE_ADVANCED",
		},
		{
			name:           "advanced issue search supported as only backend",
			detector:       fd.AdvancedIssueSearchSupportedAsOnlyBackend(),
			wantSearchType: "ISSUE",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reg := &httpmock.Registry{}
			defer reg.Verify(t)

			reg.Register(
				httpmock.GraphQL(`query PullRequestSearch\b`),
				httpmock.GraphQLQuery(`{"data":{}}`, func(query string, vars map[string]any) {
					assert.Equal(t, tt.wantSearchType, vars["type"])

					// Since no repeated usage of special search qualifiers is possible
					// with our current implementation, we can assert against the same
					// query for both search backend (i.e. legacy and advanced issue search).
					assert.Equal(t, "repo:OWNER/REPO state:open type:pr", vars["q"])
				}))

			httpClient := &http.Client{Transport: reg}

			searchPullRequests(httpClient, tt.detector, ghrepo.New("OWNER", "REPO"), prShared.FilterOptions{State: "open"}, 30)
		})
	}
}

func Test_ListPullRequests_pageSize(t *testing.T) {
	tests := []struct {
		name          string
		filters       prShared.FilterOptions
		limit         int
		wantQuery     string
		wantPageSizes []int
	}{
		{
			name:          "list without expensive fields",
			filters:       prShared.FilterOptions{State: "open", Fields: []string{"number", "title"}},
			limit:         150,
			wantQuery:     `query PullRequestList\b`,
			wantPageSizes: []int{100, 50},
		},
		{
			name:          "list with statusCheckRollup",
			filters:       prShared.FilterOptions{State: "open", Fields: []string{"number", "statusCheckRollup"}},
			limit:         60,
			wantQuery:     `query PullRequestList\b`,
			wantPageSizes: []int{25, 25, 10},
		},
		{
			name:          "search with statusCheckRollup",
			filters:       prShared.FilterOptions{State: "open", Author: "monalisa", Fields: []string{"number", "statusCheckRollup"}},
			limit:         30,
			wantQuery:     `query PullRequestSearch\b`,
			wantPageSizes: []int{25, 5},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reg := &httpmock.Registry{}
			defer reg.Verify(t)

			isSearch := tt.filters.Author != ""
			next := 1
			for i, size := range tt.wantPageSizes {
				var nodes []string
				for range size {
					nodes = append(nodes, fmt.Sprintf(`{"number":%d}`, next))
					next++
				}
				conn := fmt.Sprintf(`{"nodes":[%s],"pageInfo":{"hasNextPage":true,"endCursor":"CURSOR%d"}}`, strings.Join(nodes, ","), i)
				body := fmt.Sprintf(`{"data":{"repository":{"pullRequests":%s}}}`, conn)
				if isSearch {
					body = fmt.Sprintf(`{"data":{"search":%s}}`, conn)
				}
				reg.Register(
					httpmock.GraphQL(tt.wantQuery),
					httpmock.GraphQLQuery(body, func(query string, vars map[string]any) {
						assert.Equal(t, float64(size), vars["limit"])
					}))
			}

			httpClient := &http.Client{Transport: reg}
			res, err := listPullRequests(httpClient, fd.AdvancedIssueSearchSupportedAsOptIn(), ghrepo.New("OWNER", "REPO"), tt.filters, tt.limit)
			require.NoError(t, err)

			require.Len(t, res.PullRequests, tt.limit)
			for i, pr := range res.PullRequests {
				assert.Equal(t, i+1, pr.Number)
			}
		})
	}
}
