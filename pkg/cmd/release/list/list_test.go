package list

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/MakeNowJust/heredoc"
	fd "github.com/cli/cli/v2/internal/featuredetection"
	"github.com/cli/cli/v2/internal/ghrepo"
	"github.com/cli/cli/v2/pkg/cmdutil"
	"github.com/cli/cli/v2/pkg/httpmock"
	"github.com/cli/cli/v2/pkg/iostreams"
	"github.com/google/shlex"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_NewCmdList(t *testing.T) {
	tests := []struct {
		name    string
		args    string
		isTTY   bool
		want    ListOptions
		wantErr string
	}{
		{
			name:  "no arguments",
			args:  "",
			isTTY: true,
			want: ListOptions{
				LimitResults:       30,
				ExcludeDrafts:      false,
				ExcludePreReleases: false,
				Order:              "desc",
			},
		},
		{
			name: "exclude drafts",
			args: "--exclude-drafts",
			want: ListOptions{
				LimitResults:       30,
				ExcludeDrafts:      true,
				ExcludePreReleases: false,
				Order:              "desc",
			},
		},
		{
			name: "exclude pre-releases",
			args: "--exclude-pre-releases",
			want: ListOptions{
				LimitResults:       30,
				ExcludeDrafts:      false,
				ExcludePreReleases: true,
				Order:              "desc",
			},
		},
		{
			name:    "zero limit",
			args:    "--limit 0",
			wantErr: "invalid limit: 0",
		},
		{
			name: "with order",
			args: "--order asc",
			want: ListOptions{
				LimitResults:       30,
				ExcludeDrafts:      false,
				ExcludePreReleases: false,
				Order:              "asc",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ios, _, _, _ := iostreams.Test()
			ios.SetStdoutTTY(tt.isTTY)
			ios.SetStdinTTY(tt.isTTY)
			ios.SetStderrTTY(tt.isTTY)

			f := &cmdutil.Factory{
				IOStreams: ios,
			}

			var opts *ListOptions
			cmd := NewCmdList(f, func(o *ListOptions) error {
				opts = o
				return nil
			})
			cmd.PersistentFlags().StringP("repo", "R", "", "")

			argv, err := shlex.Split(tt.args)
			require.NoError(t, err)
			cmd.SetArgs(argv)

			cmd.SetIn(&bytes.Buffer{})
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)

			_, err = cmd.ExecuteC()
			if tt.wantErr != "" {
				require.EqualError(t, err, tt.wantErr)
				return
			} else {
				require.NoError(t, err)
			}

			assert.Equal(t, tt.want.LimitResults, opts.LimitResults)
			assert.Equal(t, tt.want.ExcludeDrafts, opts.ExcludeDrafts)
			assert.Equal(t, tt.want.ExcludePreReleases, opts.ExcludePreReleases)
			assert.Equal(t, tt.want.Order, opts.Order)
		})
	}
}

func stubReleaseList(t *testing.T, reg *httpmock.Registry, nodesJSON string) {
	t.Helper()
	reg.Register(
		httpmock.GraphQL(`\bRepositoryReleaseList\(`),
		httpmock.GraphQLQuery(
			fmt.Sprintf(`{ "data": { "repository": { "releases": { "nodes": %s } } } }`, nodesJSON),
			func(s string, m map[string]any) {
				// Assert "immutable" field is requested
				assert.Regexp(t, `\bimmutable\b`, s)
			},
		),
	)
}

func Test_listRun(t *testing.T) {
	oneDayAgo := time.Now().Add(time.Duration(-24) * time.Hour)

	frozenTime, err := time.Parse(time.RFC3339, "2020-08-31T15:44:24+02:00")
	require.NoError(t, err)

	httpStubs := func(createdAt time.Time) func(t *testing.T, reg *httpmock.Registry) {
		return func(t *testing.T, reg *httpmock.Registry) {
			stubReleaseList(t, reg, fmt.Sprintf(`[
				{
					"name": "",
					"tagName": "v1.1.0",
					"isLatest": false,
					"isDraft": true,
					"isPrerelease": false,
					"immutable": false,
					"createdAt": "%[1]s",
					"publishedAt": "%[1]s"
				},
				{
					"name": "The big 1.0",
					"tagName": "v1.0.0",
					"isLatest": true,
					"isDraft": false,
					"isPrerelease": false,
					"immutable": false,
					"createdAt": "%[1]s",
					"publishedAt": "%[1]s"
				},
				{
					"name": "1.0 release candidate",
					"tagName": "v1.0.0-pre.2",
					"isLatest": false,
					"isDraft": false,
					"isPrerelease": true,
					"immutable": true,
					"createdAt": "%[1]s",
					"publishedAt": "%[1]s"
				},
				{
					"name": "New features",
					"tagName": "v0.9.2",
					"isLatest": false,
					"isDraft": false,
					"isPrerelease": false,
					"immutable": true,
					"createdAt": "%[1]s",
					"publishedAt": "%[1]s"
				}
			]`, createdAt.Format(time.RFC3339)))
		}
	}

	httpStubsLatestImmutable := func(createdAt time.Time) func(t *testing.T, reg *httpmock.Registry) {
		return func(t *testing.T, reg *httpmock.Registry) {
			stubReleaseList(t, reg, fmt.Sprintf(`[
				{
					"name": "The big 1.0",
					"tagName": "v1.0.0",
					"isLatest": true,
					"isDraft": false,
					"isPrerelease": false,
					"immutable": true,
					"createdAt": "%[1]s",
					"publishedAt": "%[1]s"
				}
			]`, createdAt.Format(time.RFC3339)))
		}
	}

	// TODO: immutableReleaseFullSupport
	// Delete this when covered GHES versions support immutable releases.
	httpStubsWithoutImmutableReleases := func(createdAt time.Time) func(t *testing.T, reg *httpmock.Registry) {
		return func(t *testing.T, reg *httpmock.Registry) {
			reg.Register(
				httpmock.GraphQL(`\bRepositoryReleaseList\(`),
				httpmock.GraphQLQuery(
					fmt.Sprintf(`
						{ "data": { "repository": { "releases": {
							"nodes": [
								{
									"name": "",
									"tagName": "v1.1.0",
									"isLatest": false,
									"isDraft": true,
									"isPrerelease": false,
									"createdAt": "%[1]s",
									"publishedAt": "%[1]s"
								},
								{
									"name": "The big 1.0",
									"tagName": "v1.0.0",
									"isLatest": true,
									"isDraft": false,
									"isPrerelease": false,
									"createdAt": "%[1]s",
									"publishedAt": "%[1]s"
								},
								{
									"name": "1.0 release candidate",
									"tagName": "v1.0.0-pre.2",
									"isLatest": false,
									"isDraft": false,
									"isPrerelease": true,
									"createdAt": "%[1]s",
									"publishedAt": "%[1]s"
								},
								{
									"name": "New features",
									"tagName": "v0.9.2",
									"isLatest": false,
									"isDraft": false,
									"isPrerelease": false,
									"createdAt": "%[1]s",
									"publishedAt": "%[1]s"
								}
							]
						} } } }`, createdAt.Format(time.RFC3339)),
					func(s string, m map[string]any) {
						// Assert "immutable" field is NOT requested
						assert.NotRegexp(t, `\bimmutable\b`, s)
					},
				),
			)
		}
	}

	tests := []struct {
		name       string
		isTTY      bool
		opts       ListOptions
		jsonFields []string
		httpStubs  func(*testing.T, *httpmock.Registry)
		wantErr    string
		wantStdout string
		wantStderr string
	}{
		{
			// TODO: immutableReleaseFullSupport
			// Delete this when covered GHES versions support immutable releases.
			name:  "list releases, immutable releases unsupported",
			isTTY: true,
			opts: ListOptions{
				Detector:     &fd.DisabledDetectorMock{},
				LimitResults: 30,
			},
			httpStubs: httpStubsWithoutImmutableReleases(oneDayAgo),
			wantStdout: heredoc.Doc(`
				TITLE                  TYPE         TAG NAME      PUBLISHED
				v1.1.0                 Draft        v1.1.0        about 1 day ago
				The big 1.0            Latest       v1.0.0        about 1 day ago
				1.0 release candidate  Pre-release  v1.0.0-pre.2  about 1 day ago
				New features                        v0.9.2        about 1 day ago
			`),
			wantStderr: ``,
		},
		{
			name:  "list releases, immutable releases supported",
			isTTY: true,
			opts: ListOptions{
				Detector:     &fd.EnabledDetectorMock{},
				LimitResults: 30,
			},
			httpStubs: httpStubs(oneDayAgo),
			wantStdout: heredoc.Doc(`
				TITLE                  TYPE                    TAG NAME      PUBLISHED
				v1.1.0                 Draft                   v1.1.0        about 1 day ago
				The big 1.0            Latest                  v1.0.0        about 1 day ago
				1.0 release candidate  Pre-release, Immutable  v1.0.0-pre.2  about 1 day ago
				New features           Immutable               v0.9.2        about 1 day ago
			`),
			wantStderr: ``,
		},
		{
			name:  "list releases, latest and immutable",
			isTTY: true,
			opts: ListOptions{
				Detector:     &fd.EnabledDetectorMock{},
				LimitResults: 30,
			},
			httpStubs: httpStubsLatestImmutable(oneDayAgo),
			wantStdout: heredoc.Doc(`
				TITLE        TYPE               TAG NAME  PUBLISHED
				The big 1.0  Latest, Immutable  v1.0.0    about 1 day ago
			`),
			wantStderr: ``,
		},
		{
			name:  "list releases, long tag does not collapse title and published columns",
			isTTY: true,
			opts: ListOptions{
				Detector:     &fd.EnabledDetectorMock{},
				LimitResults: 30,
			},
			httpStubs: func(t *testing.T, reg *httpmock.Registry) {
				stubReleaseList(t, reg, fmt.Sprintf(`[
					{
						"name": "Service release",
						"tagName": "packages/authentication-service/v1.0.0-prerelease.12",
						"isLatest": false,
						"isDraft": false,
						"isPrerelease": true,
						"immutable": true,
						"createdAt": "%[1]s",
						"publishedAt": "%[1]s"
					}
				]`, oneDayAgo.Format(time.RFC3339)))
			},
			wantStdout: heredoc.Doc(`
				TITLE     TYPE     TAG NAME                                              PUBL...
				Servi...  Pre-...  packages/authentication-service/v1.0.0-prerelease.12  abou...
			`),
			wantStderr: ``,
		},
		{
			// TODO: immutableReleaseFullSupport
			// Delete this when covered GHES versions support immutable releases.
			name:  "machine-readable, immutable releases unsupported",
			isTTY: false,
			opts: ListOptions{
				Detector:     &fd.DisabledDetectorMock{},
				LimitResults: 30,
			},
			httpStubs: httpStubsWithoutImmutableReleases(frozenTime),
			wantStdout: heredoc.Doc(`
				v1.1.0	Draft	v1.1.0	2020-08-31T15:44:24+02:00
				The big 1.0	Latest	v1.0.0	2020-08-31T15:44:24+02:00
				1.0 release candidate	Pre-release	v1.0.0-pre.2	2020-08-31T15:44:24+02:00
				New features		v0.9.2	2020-08-31T15:44:24+02:00
			`),
			wantStderr: ``,
		},
		{
			name:  "machine-readable, immutable releases supported",
			isTTY: false,
			opts: ListOptions{
				Detector:     &fd.EnabledDetectorMock{},
				LimitResults: 30,
			},
			httpStubs: httpStubs(frozenTime),
			wantStdout: heredoc.Doc(`
				v1.1.0	Draft	v1.1.0	2020-08-31T15:44:24+02:00
				The big 1.0	Latest	v1.0.0	2020-08-31T15:44:24+02:00
				1.0 release candidate	Pre-release	v1.0.0-pre.2	2020-08-31T15:44:24+02:00
				New features		v0.9.2	2020-08-31T15:44:24+02:00
			`),
			wantStderr: ``,
		},
		{
			name:  "machine-readable, latest and immutable",
			isTTY: false,
			opts: ListOptions{
				Detector:     &fd.EnabledDetectorMock{},
				LimitResults: 30,
			},
			httpStubs: httpStubsLatestImmutable(frozenTime),
			wantStdout: heredoc.Doc(`
				The big 1.0	Latest	v1.0.0	2020-08-31T15:44:24+02:00
			`),
			wantStderr: ``,
		},
		{
			// TODO: immutableReleaseFullSupport
			// Delete this when covered GHES versions support immutable releases.
			//
			// This test ensures on unsupported hosts, "isImmutable" always defaults to false.
			name:       "JSON, immutable releases unsupported",
			isTTY:      false,
			jsonFields: []string{"name", "isImmutable"},
			opts: ListOptions{
				Detector:     &fd.DisabledDetectorMock{},
				LimitResults: 30,
			},
			httpStubs:  httpStubsWithoutImmutableReleases(frozenTime),
			wantStdout: `[{"isImmutable":false,"name":""},{"isImmutable":false,"name":"The big 1.0"},{"isImmutable":false,"name":"1.0 release candidate"},{"isImmutable":false,"name":"New features"}]` + "\n",
			wantStderr: ``,
		},
		{
			name:       "JSON, immutable releases supported",
			isTTY:      false,
			jsonFields: []string{"name", "isImmutable"},
			opts: ListOptions{
				Detector:     &fd.EnabledDetectorMock{},
				LimitResults: 30,
			},
			httpStubs:  httpStubs(frozenTime),
			wantStdout: `[{"isImmutable":false,"name":""},{"isImmutable":false,"name":"The big 1.0"},{"isImmutable":true,"name":"1.0 release candidate"},{"isImmutable":true,"name":"New features"}]` + "\n",
			wantStderr: ``,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ios, _, stdout, stderr := iostreams.Test()
			ios.SetStdoutTTY(tt.isTTY)
			ios.SetStdinTTY(tt.isTTY)
			ios.SetStderrTTY(tt.isTTY)

			fakeHTTP := &httpmock.Registry{}
			defer fakeHTTP.Verify(t)
			if tt.httpStubs != nil {
				tt.httpStubs(t, fakeHTTP)
			}

			tt.opts.IO = ios
			tt.opts.HttpClient = func() (*http.Client, error) {
				return &http.Client{Transport: fakeHTTP}, nil
			}
			tt.opts.BaseRepo = func() (ghrepo.Interface, error) {
				return ghrepo.FromFullName("OWNER/REPO")
			}

			if tt.jsonFields != nil {
				exporter := cmdutil.NewJSONExporter()
				exporter.SetFields(tt.jsonFields)
				tt.opts.Exporter = exporter
			}

			err := listRun(&tt.opts)
			if tt.wantErr != "" {
				require.EqualError(t, err, tt.wantErr)
				return
			} else {
				require.NoError(t, err)
			}

			assert.Equal(t, tt.wantStdout, stdout.String())
			assert.Equal(t, tt.wantStderr, stderr.String())
		})
	}
}

func Test_listRun_color(t *testing.T) {
	oneDayAgo := time.Now().Add(-24 * time.Hour)
	frozenTime, err := time.Parse(time.RFC3339, "2020-08-31T15:44:24+02:00")
	require.NoError(t, err)

	nodesJSON := func(ts time.Time) string {
		return fmt.Sprintf(`[
			{
				"name": "Draft rel",
				"tagName": "v1.1.0",
				"isLatest": false,
				"isDraft": true,
				"isPrerelease": false,
				"immutable": false,
				"createdAt": "%[1]s",
				"publishedAt": "%[1]s"
			},
			{
				"name": "The big 1.0",
				"tagName": "v1.0.0",
				"isLatest": true,
				"isDraft": false,
				"isPrerelease": false,
				"immutable": true,
				"createdAt": "%[1]s",
				"publishedAt": "%[1]s"
			},
			{
				"name": "1.0 rc",
				"tagName": "v1.0.0-rc.1",
				"isLatest": false,
				"isDraft": false,
				"isPrerelease": true,
				"immutable": true,
				"createdAt": "%[1]s",
				"publishedAt": "%[1]s"
			},
			{
				"name": "Older",
				"tagName": "v0.9.0",
				"isLatest": false,
				"isDraft": false,
				"isPrerelease": false,
				"immutable": true,
				"createdAt": "%[1]s",
				"publishedAt": "%[1]s"
			}
		]`, ts.Format(time.RFC3339))
	}

	tests := []struct {
		name       string
		isTTY      bool
		timestamp  time.Time
		wantStdout func(cs *iostreams.ColorScheme) string
	}{
		{
			name:      "TTY colors each badge",
			isTTY:     true,
			timestamp: oneDayAgo,
			wantStdout: func(cs *iostreams.ColorScheme) string {
				return fmt.Sprintf(
					"%s  %s  %s  %s\n"+
						"Draft rel    %s                   v1.1.0       %s\n"+
						"The big 1.0  %s, %s       v1.0.0       %s\n"+
						"1.0 rc       %s, %s  v1.0.0-rc.1  %s\n"+
						"Older        %s               v0.9.0       %s\n",
					cs.TableHeader("TITLE      "),
					cs.TableHeader("TYPE                  "),
					cs.TableHeader("TAG NAME   "),
					cs.TableHeader("PUBLISHED      "),
					cs.Red("Draft"), cs.Muted("about 1 day ago"),
					cs.Green("Latest"), cs.Cyan("Immutable"), cs.Muted("about 1 day ago"),
					cs.Yellow("Pre-release"), cs.Cyan("Immutable"), cs.Muted("about 1 day ago"),
					cs.Cyan("Immutable"), cs.Muted("about 1 day ago"),
				)
			},
		},
		{
			name:      "non-TTY strips badge color and omits immutable even when color enabled",
			isTTY:     false,
			timestamp: frozenTime,
			wantStdout: func(_ *iostreams.ColorScheme) string {
				return heredoc.Doc(`
					Draft rel	Draft	v1.1.0	2020-08-31T15:44:24+02:00
					The big 1.0	Latest	v1.0.0	2020-08-31T15:44:24+02:00
					1.0 rc	Pre-release	v1.0.0-rc.1	2020-08-31T15:44:24+02:00
					Older		v0.9.0	2020-08-31T15:44:24+02:00
				`)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ios, _, stdout, stderr := iostreams.Test()
			ios.SetStdoutTTY(tt.isTTY)
			ios.SetColorEnabled(true)

			fakeHTTP := &httpmock.Registry{}
			defer fakeHTTP.Verify(t)
			stubReleaseList(t, fakeHTTP, nodesJSON(tt.timestamp))

			opts := &ListOptions{
				IO:           ios,
				Detector:     &fd.EnabledDetectorMock{},
				LimitResults: 30,
				HttpClient: func() (*http.Client, error) {
					return &http.Client{Transport: fakeHTTP}, nil
				},
				BaseRepo: func() (ghrepo.Interface, error) {
					return ghrepo.FromFullName("OWNER/REPO")
				},
			}

			require.NoError(t, listRun(opts))
			assert.Equal(t, tt.wantStdout(ios.ColorScheme()), stdout.String())
			assert.Equal(t, "", stderr.String())
		})
	}
}

func TestExportReleases(t *testing.T) {
	ios, _, stdout, _ := iostreams.Test()
	createdAt, _ := time.Parse(time.RFC3339, "2024-01-01T00:00:00Z")
	publishedAt, _ := time.Parse(time.RFC3339, "2024-02-01T00:00:00Z")
	rs := []Release{{
		Name:         "v1",
		TagName:      "tag",
		IsDraft:      true,
		IsLatest:     false,
		IsPrerelease: true,
		IsImmutable:  true,
		CreatedAt:    createdAt,
		PublishedAt:  publishedAt,
	}}
	exporter := cmdutil.NewJSONExporter()
	exporter.SetFields(releaseFields)
	require.NoError(t, exporter.Write(ios, rs))
	require.JSONEq(t,
		`[{"createdAt":"2024-01-01T00:00:00Z","isDraft":true,"isLatest":false,"isPrerelease":true,"isImmutable":true,"name":"v1","publishedAt":"2024-02-01T00:00:00Z","tagName":"tag"}]`,
		stdout.String())
}
