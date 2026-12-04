package review

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/MakeNowJust/heredoc"
	"github.com/cli/cli/v2/api"
	"github.com/cli/cli/v2/internal/attachments"
	"github.com/cli/cli/v2/internal/config"
	"github.com/cli/cli/v2/internal/gh"
	"github.com/cli/cli/v2/internal/gh/ghtelemetry"
	"github.com/cli/cli/v2/internal/ghrepo"
	"github.com/cli/cli/v2/internal/prompter"
	"github.com/cli/cli/v2/internal/telemetry"
	"github.com/cli/cli/v2/pkg/cmd/pr/shared"
	"github.com/cli/cli/v2/pkg/cmdutil"
	"github.com/cli/cli/v2/pkg/httpmock"
	"github.com/cli/cli/v2/pkg/iostreams"
	"github.com/cli/cli/v2/test"
	"github.com/google/shlex"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_NewCmdReview(t *testing.T) {
	tmpFile := filepath.Join(t.TempDir(), "my-body.md")
	err := os.WriteFile(tmpFile, []byte("a body from file"), 0600)
	require.NoError(t, err)

	tmpImage := filepath.Join(t.TempDir(), "shot.png")
	require.NoError(t, os.WriteFile(tmpImage, []byte("the bytes"), 0600))

	attachmentEvent := []ghtelemetry.Event{{
		Type:       "attachment_invocation",
		Dimensions: ghtelemetry.Dimensions{"command": "review"},
		Measures: ghtelemetry.Measures{
			"attach_count": 1, "append_ops_count": 0, "replace_ops_count": 0,
		},
	}}

	tests := []struct {
		name            string
		args            string
		stdin           string
		isTTY           bool
		want            ReviewOptions
		wantAssetPaths  []string
		wantErr         string
		wantErrContains string
		wantEvents      []ghtelemetry.Event
		wantSampleRate  int
	}{
		{
			name:  "number argument",
			args:  "123",
			isTTY: true,
			want: ReviewOptions{
				SelectorArg:     "123",
				InteractiveMode: true,
				ReviewType:      0,
				Body:            "",
			},
		},
		{
			name:  "no argument",
			args:  "",
			isTTY: true,
			want: ReviewOptions{
				SelectorArg:     "",
				InteractiveMode: true,
				ReviewType:      0,
				Body:            "",
			},
		},
		{
			name:  "approve without body",
			args:  "--approve",
			isTTY: false,
			want: ReviewOptions{
				ReviewType: api.ReviewApprove,
			},
		},
		{
			name:  "approve with body",
			args:  `--approve -b "hot damn"`,
			isTTY: false,
			want: ReviewOptions{
				ReviewType: api.ReviewApprove,
				Body:       "hot damn",
			},
		},
		{
			name:  "comment with body",
			args:  `--comment --body "i dunno"`,
			isTTY: false,
			want: ReviewOptions{
				ReviewType: api.ReviewComment,
				Body:       "i dunno",
			},
		},
		{
			name:  "body from stdin",
			args:  "123 --request-changes --body-file -",
			stdin: "this is on standard input",
			isTTY: true,
			want: ReviewOptions{
				SelectorArg: "123",
				ReviewType:  api.ReviewRequestChanges,
				Body:        "this is on standard input",
			},
		},
		{
			name:  "body from file",
			args:  fmt.Sprintf("123 --request-changes --body-file '%s'", tmpFile),
			isTTY: true,
			want: ReviewOptions{
				SelectorArg: "123",
				ReviewType:  api.ReviewRequestChanges,
				Body:        "a body from file",
				BodyDir:     filepath.Dir(tmpFile),
			},
		},
		{
			name:    "no argument with --repo override",
			args:    "-R owner/repo",
			isTTY:   true,
			wantErr: "argument required when using the --repo flag",
		},
		{
			name:    "no arguments in non-interactive mode",
			args:    "",
			isTTY:   false,
			wantErr: "--approve, --request-changes, or --comment required when not running interactively",
		},
		{
			name:    "mutually exclusive review types",
			args:    `--approve --comment -b hello`,
			isTTY:   true,
			wantErr: "need exactly one of --approve, --request-changes, or --comment",
		},
		{
			name:    "comment without body",
			args:    `--comment`,
			isTTY:   true,
			wantErr: "body cannot be blank for comment review",
		},
		{
			name:    "request changes without body",
			args:    `--request-changes`,
			isTTY:   true,
			wantErr: "body cannot be blank for request-changes review",
		},
		{
			name:    "only body argument",
			args:    `-b hello`,
			isTTY:   true,
			wantErr: "--body unsupported without --approve, --request-changes, or --comment",
		},
		{
			name:    "body and body-file flags",
			args:    "--body 'test' --body-file 'test-file.txt'",
			isTTY:   true,
			wantErr: "specify only one of `--body` or `--body-file`",
		},
		{
			name:  "comment with attach alone satisfies non-blank body",
			args:  fmt.Sprintf("123 --comment --attach '%s'", tmpImage),
			isTTY: false,
			want: ReviewOptions{
				SelectorArg: "123",
				ReviewType:  api.ReviewComment,
			},
			wantAssetPaths: []string{tmpImage},
			wantEvents:     attachmentEvent,
			wantSampleRate: ghtelemetry.SAMPLE_ALL,
		},
		{
			name:  "request changes with attach alone satisfies non-blank body",
			args:  fmt.Sprintf("123 --request-changes --attach '%s'", tmpImage),
			isTTY: false,
			want: ReviewOptions{
				SelectorArg: "123",
				ReviewType:  api.ReviewRequestChanges,
			},
			wantAssetPaths: []string{tmpImage},
			wantEvents:     attachmentEvent,
			wantSampleRate: ghtelemetry.SAMPLE_ALL,
		},
		{
			name:  "approve with attach",
			args:  fmt.Sprintf("123 --approve --attach '%s'", tmpImage),
			isTTY: false,
			want: ReviewOptions{
				SelectorArg: "123",
				ReviewType:  api.ReviewApprove,
			},
			wantAssetPaths: []string{tmpImage},
			wantEvents:     attachmentEvent,
			wantSampleRate: ghtelemetry.SAMPLE_ALL,
		},
		{
			name:  "request changes with body and attach",
			args:  fmt.Sprintf("123 --request-changes --body 'see below' --attach '%s'", tmpImage),
			isTTY: false,
			want: ReviewOptions{
				SelectorArg: "123",
				ReviewType:  api.ReviewRequestChanges,
				Body:        "see below",
			},
			wantAssetPaths: []string{tmpImage},
			wantEvents:     attachmentEvent,
			wantSampleRate: ghtelemetry.SAMPLE_ALL,
		},
		{
			name:  "attach alone runs interactively when TTY",
			args:  fmt.Sprintf("123 --attach '%s'", tmpImage),
			isTTY: true,
			want: ReviewOptions{
				SelectorArg:     "123",
				InteractiveMode: true,
			},
			wantAssetPaths: []string{tmpImage},
			wantEvents:     attachmentEvent,
			wantSampleRate: ghtelemetry.SAMPLE_ALL,
		},
		{
			name:    "attach alone without review type fails non-interactively and skips telemetry",
			args:    fmt.Sprintf("123 --attach '%s'", tmpImage),
			isTTY:   false,
			wantErr: "--approve, --request-changes, or --comment required when not running interactively",
		},
		{
			name:    "attach with body without review type fails and skips telemetry",
			args:    fmt.Sprintf("123 -b hello --attach '%s'", tmpImage),
			isTTY:   true,
			wantErr: "--body unsupported without --approve, --request-changes, or --comment",
		},
		{
			name:    "body flag conflict skips attachment telemetry",
			args:    fmt.Sprintf("123 --comment --body test --body-file '%s' --attach '%s'", tmpFile, tmpImage),
			isTTY:   true,
			wantErr: "specify only one of `--body` or `--body-file`",
		},
		{
			name:    "mutually exclusive review types skip attachment telemetry",
			args:    fmt.Sprintf("123 --approve --comment --attach '%s'", tmpImage),
			isTTY:   true,
			wantErr: "need exactly one of --approve, --request-changes, or --comment",
		},
		{
			name:            "argument validation skips attachment telemetry",
			args:            fmt.Sprintf("123 456 --comment --attach '%s'", tmpImage),
			isTTY:           false,
			wantErrContains: "accepts at most 1 arg(s)",
		},
		{
			name:            "attach rejects a missing file",
			args:            "123 --comment --attach ./nope.png",
			isTTY:           false,
			wantErrContains: "./nope.png: ",
			wantEvents:      attachmentEvent,
			wantSampleRate:  ghtelemetry.SAMPLE_ALL,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ios, stdin, _, _ := iostreams.Test()
			ios.SetStdoutTTY(tt.isTTY)
			ios.SetStdinTTY(tt.isTTY)
			ios.SetStderrTTY(tt.isTTY)

			if tt.stdin != "" {
				_, _ = stdin.WriteString(tt.stdin)
			}

			f := &cmdutil.Factory{
				IOStreams: ios,
			}

			var opts *ReviewOptions
			recorder := &telemetry.InvocationRecorderSpy{}
			cmd := NewCmdReview(f, recorder, func(o *ReviewOptions) error {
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
			assert.Equal(t, tt.wantEvents, recorder.Events())
			assert.Equal(t, tt.wantSampleRate, recorder.LastSampleRate)
			if tt.wantErr != "" {
				require.EqualError(t, err, tt.wantErr)
				return
			}
			if tt.wantErrContains != "" {
				require.ErrorContains(t, err, tt.wantErrContains)
				return
			}
			require.NoError(t, err)

			assert.Equal(t, tt.want.SelectorArg, opts.SelectorArg)
			assert.Equal(t, tt.want.InteractiveMode, opts.InteractiveMode)
			assert.Equal(t, tt.want.ReviewType, opts.ReviewType)
			assert.Equal(t, tt.want.Body, opts.Body)
			assert.Equal(t, tt.want.BodyDir, opts.BodyDir)

			var assetPaths []string
			for _, a := range opts.Assets {
				assetPaths = append(assetPaths, a.Path())
			}
			assert.Equal(t, tt.wantAssetPaths, assetPaths)
		})
	}
}

func runCommand(rt http.RoundTripper, prompter prompter.Prompter, isTTY bool, cli string) (*test.CmdOut, error) {
	ios, _, stdout, stderr := iostreams.Test()
	ios.SetStdoutTTY(isTTY)
	ios.SetStdinTTY(isTTY)
	ios.SetStderrTTY(isTTY)

	factory := &cmdutil.Factory{
		IOStreams: ios,
		HttpClient: func() (*http.Client, error) {
			return &http.Client{Transport: rt}, nil
		},
		Config: func() (gh.Config, error) {
			return config.NewMockConfig(), nil
		},
		Prompter: prompter,
	}

	cmd := NewCmdReview(factory, &telemetry.NoOpService{}, nil)

	argv, err := shlex.Split(cli)
	if err != nil {
		return nil, err
	}
	cmd.SetArgs(argv)

	cmd.SetIn(&bytes.Buffer{})
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)

	_, err = cmd.ExecuteC()
	return &test.CmdOut{
		OutBuf: stdout,
		ErrBuf: stderr,
	}, err
}

type fieldCapturingFinder struct {
	shared.PRFinder
	fields *[]string
}

func (f fieldCapturingFinder) Find(opts shared.FindOptions) (*api.PullRequest, ghrepo.Interface, error) {
	*f.fields = append([]string(nil), opts.Fields...)
	return f.PRFinder.Find(opts)
}

func TestPRReview(t *testing.T) {
	tests := []struct {
		name                 string
		opts                 ReviewOptions
		isTTY                bool
		host                 string
		repositoryDatabaseID int64
		// Empty defaults to WRITE; "none" leaves it empty (GitHub App installation token).
		viewerPermission   string
		attach             []string
		uploads            []attachments.UploadStub
		wantUploadHost     string
		wantEvent          string
		wantBody           string
		writeFails         bool
		wantStdout         string
		wantStdoutContains string
		wantStderr         string
		wantErr            string
		wantOperations     *attachments.UploadResult
		wantLookupFields   []string
		wantNoLookupFields []string
		prompter           func(*testing.T) prompter.Prompter
	}{
		{
			name: "request changes with body",
			opts: ReviewOptions{
				ReviewType: api.ReviewRequestChanges,
				Body:       "bad",
			},
			wantEvent:          "REQUEST_CHANGES",
			wantBody:           "bad",
			wantNoLookupFields: []string{"repository"},
		},
		{
			name: "approve without body",
			opts: ReviewOptions{
				ReviewType: api.ReviewApprove,
			},
			wantEvent: "APPROVE",
			wantBody:  "",
		},
		{
			name: "approve with body",
			opts: ReviewOptions{
				ReviewType: api.ReviewApprove,
				Body:       "hot damn",
			},
			wantEvent: "APPROVE",
			wantBody:  "hot damn",
		},
		{
			name: "comment with body",
			opts: ReviewOptions{
				ReviewType: api.ReviewComment,
				Body:       "i dunno",
			},
			wantEvent: "COMMENT",
			wantBody:  "i dunno",
		},
		{
			name: "attaching appends an unreferenced file to a comment review",
			opts: ReviewOptions{
				ReviewType: api.ReviewComment,
			},
			repositoryDatabaseID: 1234,
			attach:               []string{"shot.png"},
			uploads:              []attachments.UploadStub{{Name: "shot.png", Status: 201, Body: `{"url":"https://example.com/1"}`}},
			wantEvent:            "COMMENT",
			wantBody:             "![shot](https://example.com/1)",
			wantOperations:       &attachments.UploadResult{AppendOperations: 1},
			wantLookupFields:     []string{"repository"},
		},
		{
			name: "attaching rewrites a reference relative to the body file",
			opts: ReviewOptions{
				ReviewType: api.ReviewRequestChanges,
				Body:       "broken ![diagram](./diagram.png)",
				BodyDir:    "docs",
			},
			repositoryDatabaseID: 1234,
			attach:               []string{"docs/diagram.png"},
			uploads:              []attachments.UploadStub{{Name: "diagram.png", Status: 201, Body: `{"url":"https://example.com/1"}`}},
			wantEvent:            "REQUEST_CHANGES",
			wantBody:             "broken ![diagram](https://example.com/1)",
			wantOperations:       &attachments.UploadResult{ReplaceOperations: 1},
		},
		{
			name: "attaching on approve submits approval with attachment",
			opts: ReviewOptions{
				ReviewType: api.ReviewApprove,
				Body:       "lgtm",
			},
			isTTY:                true,
			repositoryDatabaseID: 1234,
			attach:               []string{"shot.png"},
			uploads:              []attachments.UploadStub{{Name: "shot.png", Status: 201, Body: `{"url":"https://example.com/1"}`}},
			wantEvent:            "APPROVE",
			wantBody:             "lgtm\n\n![shot](https://example.com/1)",
			wantStderr:           "✓ Approved pull request OWNER/REPO#123\n",
			wantOperations:       &attachments.UploadResult{AppendOperations: 1},
		},
		{
			name: "partial upload failure submits uploaded attachments and returns error in TTY",
			opts: ReviewOptions{
				ReviewType: api.ReviewComment,
				Body:       "see below",
			},
			isTTY:                true,
			repositoryDatabaseID: 1234,
			attach:               []string{"a.png", "b.png"},
			uploads: []attachments.UploadStub{
				{Name: "a.png", Status: 201, Body: `{"url":"https://example.com/1"}`},
				{Name: "b.png", Status: 404, Body: `{"message":"Not Found"}`},
			},
			wantEvent:      "COMMENT",
			wantBody:       "see below\n\n![a](https://example.com/1)",
			wantStderr:     "- Reviewed pull request OWNER/REPO#123\n",
			wantErr:        "could not upload ./b.png: attaching files requires write access to the repository",
			wantOperations: &attachments.UploadResult{AppendOperations: 1},
		},
		{
			name: "partial upload failure submits uploaded attachments and returns error in non-TTY",
			opts: ReviewOptions{
				ReviewType: api.ReviewComment,
				Body:       "see below",
			},
			isTTY:                false,
			repositoryDatabaseID: 1234,
			attach:               []string{"a.png", "b.png"},
			uploads: []attachments.UploadStub{
				{Name: "a.png", Status: 201, Body: `{"url":"https://example.com/1"}`},
				{Name: "b.png", Status: 404, Body: `{"message":"Not Found"}`},
			},
			wantEvent:      "COMMENT",
			wantBody:       "see below\n\n![a](https://example.com/1)",
			wantErr:        "could not upload ./b.png: attaching files requires write access to the repository",
			wantOperations: &attachments.UploadResult{AppendOperations: 1},
		},
		{
			name: "complete upload failure submits no review",
			opts: ReviewOptions{
				ReviewType: api.ReviewRequestChanges,
				Body:       "see below",
			},
			repositoryDatabaseID: 1234,
			attach:               []string{"a.png"},
			uploads:              []attachments.UploadStub{{Name: "a.png", Status: 404, Body: `{"message":"Not Found"}`}},
			wantErr:              "could not upload ./a.png: attaching files requires write access to the repository\nno review was submitted",
			wantOperations:       &attachments.UploadResult{},
		},
		{
			name: "body validation failure uploads nothing and submits no review",
			opts: ReviewOptions{
				ReviewType: api.ReviewComment,
				Body:       "![clip][c]\n\n[c]: ./repro.mp4",
			},
			repositoryDatabaseID: 1234,
			attach:               []string{"repro.mp4"},
			wantErr:              "cannot embed a video as a reference-style image: ./repro.mp4\nno review was submitted",
			wantOperations:       &attachments.UploadResult{},
		},
		{
			name: "partial upload failure and write failure are both reported",
			opts: ReviewOptions{
				ReviewType: api.ReviewComment,
				Body:       "see below",
			},
			isTTY:                true,
			repositoryDatabaseID: 1234,
			attach:               []string{"a.png", "b.png"},
			uploads: []attachments.UploadStub{
				{Name: "a.png", Status: 201, Body: `{"url":"https://example.com/1"}`},
				{Name: "b.png", Status: 404, Body: `{"message":"Not Found"}`},
			},
			wantEvent:      "COMMENT",
			writeFails:     true,
			wantErr:        "could not upload ./b.png: attaching files requires write access to the repository\nfailed to create review: GraphQL: the write failed",
			wantOperations: &attachments.UploadResult{AppendOperations: 1},
		},
		{
			name: "upload goes to the host the pull request was fetched from",
			opts: ReviewOptions{
				ReviewType: api.ReviewComment,
			},
			host:                 "acme.ghe.com",
			repositoryDatabaseID: 1234,
			attach:               []string{"shot.png"},
			uploads:              []attachments.UploadStub{{Name: "shot.png", Status: 201, Body: `{"url":"https://acme.ghe.com/1"}`}},
			wantUploadHost:       "uploads.acme.ghe.com",
			wantEvent:            "COMMENT",
			wantBody:             "![shot](https://acme.ghe.com/1)",
		},
		{
			name: "enterprise server stops before upload",
			opts: ReviewOptions{
				ReviewType: api.ReviewComment,
			},
			host:                 "github.example.com",
			repositoryDatabaseID: 1234,
			attach:               []string{"shot.png"},
			wantErr:              "attaching files is not supported on GitHub Enterprise Server",
		},
		{
			name: "missing repository id stops before upload",
			opts: ReviewOptions{
				ReviewType: api.ReviewComment,
			},
			repositoryDatabaseID: 0,
			attach:               []string{"shot.png"},
			wantErr:              "could not determine which repository to attach files to",
		},
		{
			name: "read access stops before prompting or uploading",
			opts: ReviewOptions{
				InteractiveMode: true,
			},
			isTTY:                true,
			repositoryDatabaseID: 1234,
			viewerPermission:     "READ",
			attach:               []string{"shot.png"},
			wantErr:              "attaching files requires write access to the repository",
			prompter: func(t *testing.T) prompter.Prompter {
				return &prompter.PrompterMock{
					SelectFunc: func(_, _ string, _ []string) (int, error) {
						t.Fatal("Select should not be called when upload preconditions fail")
						return 0, nil
					},
				}
			},
		},
		{
			name: "empty viewer permission leaves upload to endpoint",
			opts: ReviewOptions{
				ReviewType: api.ReviewComment,
			},
			repositoryDatabaseID: 1234,
			viewerPermission:     "none",
			attach:               []string{"shot.png"},
			uploads:              []attachments.UploadStub{{Name: "shot.png", Status: 201, Body: `{"url":"https://example.com/1"}`}},
			wantEvent:            "COMMENT",
			wantBody:             "![shot](https://example.com/1)",
		},
		{
			name: "interactive attach allows blank body for request-changes review",
			opts: ReviewOptions{
				InteractiveMode: true,
			},
			isTTY:                true,
			repositoryDatabaseID: 1234,
			attach:               []string{"shot.png"},
			uploads:              []attachments.UploadStub{{Name: "shot.png", Status: 201, Body: `{"url":"https://example.com/1"}`}},
			wantEvent:            "REQUEST_CHANGES",
			wantBody:             "![shot](https://example.com/1)",
			wantStderr:           "+ Requested changes to pull request OWNER/REPO#123\n",
			wantOperations:       &attachments.UploadResult{AppendOperations: 1},
			prompter: func(t *testing.T) prompter.Prompter {
				return &prompter.PrompterMock{
					SelectFunc: func(_, _ string, _ []string) (int, error) { return 2, nil },
					MarkdownEditorFunc: func(_, _ string, blankAllowed bool) (string, error) {
						assert.True(t, blankAllowed)
						return "", nil
					},
					ConfirmFunc: func(_ string, _ bool) (bool, error) { return true, nil },
				}
			},
		},
		{
			name: "interactive attach rewrites reference written in editor",
			opts: ReviewOptions{
				InteractiveMode: true,
			},
			isTTY:                true,
			repositoryDatabaseID: 1234,
			attach:               []string{"shot.png"},
			uploads:              []attachments.UploadStub{{Name: "shot.png", Status: 201, Body: `{"url":"https://example.com/1"}`}},
			wantEvent:            "COMMENT",
			wantBody:             "check ![shot](https://example.com/1)",
			wantStdoutContains:   "Got:\n",
			wantStderr:           "- Reviewed pull request OWNER/REPO#123\n",
			wantOperations:       &attachments.UploadResult{ReplaceOperations: 1},
			prompter: func(t *testing.T) prompter.Prompter {
				return &prompter.PrompterMock{
					SelectFunc:         func(_, _ string, _ []string) (int, error) { return 0, nil },
					MarkdownEditorFunc: func(_, _ string, _ bool) (string, error) { return "check ![shot](./shot.png)", nil },
					ConfirmFunc:        func(_ string, _ bool) (bool, error) { return true, nil },
				}
			},
		},
		{
			name: "interactive discard with attach uploads nothing",
			opts: ReviewOptions{
				InteractiveMode: true,
			},
			isTTY:                true,
			repositoryDatabaseID: 1234,
			attach:               []string{"shot.png"},
			wantStderr:           "Discarding.\n",
			prompter: func(t *testing.T) prompter.Prompter {
				return &prompter.PrompterMock{
					SelectFunc:         func(_, _ string, _ []string) (int, error) { return 0, nil },
					MarkdownEditorFunc: func(_, _ string, _ bool) (string, error) { return "draft", nil },
					ConfirmFunc:        func(_ string, _ bool) (bool, error) { return false, nil },
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ios, _, stdout, stderr := iostreams.Test()
			ios.SetStdoutTTY(tt.isTTY)
			ios.SetStdinTTY(tt.isTTY)
			ios.SetStderrTTY(tt.isTTY)

			reg := &httpmock.Registry{}
			defer reg.Verify(t)

			for _, u := range tt.uploads {
				if tt.wantUploadHost != "" {
					attachments.StubUploadToHost(t, reg, tt.wantUploadHost, tt.repositoryDatabaseID, u.Name, u.Status, u.Body)
					continue
				}
				attachments.StubUpload(reg, tt.repositoryDatabaseID, u.Name, u.Status, u.Body)
			}

			if tt.wantEvent != "" && tt.writeFails {
				reg.Register(
					httpmock.GraphQL(`mutation PullRequestReviewAdd\b`),
					httpmock.StringResponse(`{"errors":[{"message":"the write failed"}]}`),
				)
			} else if tt.wantEvent != "" {
				reg.Register(
					httpmock.GraphQL(`mutation PullRequestReviewAdd\b`),
					httpmock.GraphQLMutation(`{"data": {} }`,
						func(inputs map[string]any) {
							assert.Equal(t, map[string]any{
								"pullRequestId": "THE-ID",
								"event":         tt.wantEvent,
								"body":          tt.wantBody,
							}, inputs)
						}),
				)
			} else {
				reg.Exclude(t, httpmock.GraphQL(`mutation PullRequestReviewAdd\b`))
			}

			host := tt.host
			if host == "" {
				host = "github.com"
			}
			viewerPermission := tt.viewerPermission
			switch viewerPermission {
			case "":
				viewerPermission = "WRITE"
			case "none":
				viewerPermission = ""
			}

			pr := &api.PullRequest{
				ID:     "THE-ID",
				Number: 123,
				Repository: &api.PRRepository{
					DatabaseID:       tt.repositoryDatabaseID,
					ViewerPermission: viewerPermission,
				},
			}

			opts := tt.opts
			opts.IO = ios
			opts.HttpClient = func() (*http.Client, error) {
				return &http.Client{Transport: reg}, nil
			}
			if tt.prompter != nil {
				opts.Prompter = tt.prompter(t)
			}

			var lookupFields []string
			opts.Finder = fieldCapturingFinder{
				PRFinder: shared.NewMockFinder(opts.SelectorArg, pr, ghrepo.NewWithHost("OWNER", "REPO", host)),
				fields:   &lookupFields,
			}

			if len(tt.attach) > 0 {
				opts.Assets = attachments.NewTestAssets(t, tt.attach...)
			}
			attachmentRecorder := &telemetry.InvocationRecorderSpy{}
			if tt.wantOperations != nil {
				opts.AttachEvent = attachments.BeginTelemetry(attachmentRecorder, "gh test", len(tt.attach))
			}

			err := reviewRun(&opts)
			if tt.wantOperations != nil {
				attachments.AssertTestTelemetryEvents(t, attachmentRecorder.Events(), len(tt.attach), *tt.wantOperations)
			}
			if tt.wantErr != "" {
				require.EqualError(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}
			if tt.wantStdoutContains != "" {
				assert.Contains(t, stdout.String(), tt.wantStdoutContains)
			} else if tt.wantStdout != "" || tt.prompter == nil {
				assert.Equal(t, tt.wantStdout, stdout.String())
			}
			assert.Equal(t, tt.wantStderr, stderr.String())

			for _, f := range tt.wantLookupFields {
				assert.Contains(t, lookupFields, f)
			}
			for _, f := range tt.wantNoLookupFields {
				assert.NotContains(t, lookupFields, f)
			}
		})
	}
}

func TestPRReview_interactive(t *testing.T) {
	http := &httpmock.Registry{}
	defer http.Verify(t)

	shared.StubFinderForRunCommandStyleTests(t, "", &api.PullRequest{ID: "THE-ID", Number: 123}, ghrepo.New("OWNER", "REPO"))

	http.Register(
		httpmock.GraphQL(`mutation PullRequestReviewAdd\b`),
		httpmock.GraphQLMutation(`{"data": {} }`,
			func(inputs map[string]any) {
				assert.Equal(t, inputs["event"], "APPROVE")
				assert.Equal(t, inputs["body"], "cool story")
			}),
	)

	pm := &prompter.PrompterMock{
		SelectFunc:         func(_, _ string, _ []string) (int, error) { return 1, nil },
		MarkdownEditorFunc: func(_, _ string, _ bool) (string, error) { return "cool story", nil },
		ConfirmFunc:        func(_ string, _ bool) (bool, error) { return true, nil },
	}

	output, err := runCommand(http, pm, true, "")
	assert.NoError(t, err)
	assert.Equal(t, heredoc.Doc(`
		Got:

		  cool story                                                                  

	`), output.String())
	assert.Equal(t, "✓ Approved pull request OWNER/REPO#123\n", output.Stderr())
}

func TestPRReview_interactive_no_body(t *testing.T) {
	http := &httpmock.Registry{}
	defer http.Verify(t)

	shared.StubFinderForRunCommandStyleTests(t, "", &api.PullRequest{ID: "THE-ID", Number: 123}, ghrepo.New("OWNER", "REPO"))

	pm := &prompter.PrompterMock{
		SelectFunc:         func(_, _ string, _ []string) (int, error) { return 2, nil },
		MarkdownEditorFunc: func(_, _ string, _ bool) (string, error) { return "", nil },
	}

	_, err := runCommand(http, pm, true, "")
	assert.EqualError(t, err, "this type of review cannot be blank")
}

func TestPRReview_interactive_blank_approve(t *testing.T) {
	http := &httpmock.Registry{}
	defer http.Verify(t)

	shared.StubFinderForRunCommandStyleTests(t, "", &api.PullRequest{ID: "THE-ID", Number: 123}, ghrepo.New("OWNER", "REPO"))

	http.Register(
		httpmock.GraphQL(`mutation PullRequestReviewAdd\b`),
		httpmock.GraphQLMutation(`{"data": {} }`,
			func(inputs map[string]any) {
				assert.Equal(t, inputs["event"], "APPROVE")
				assert.Equal(t, inputs["body"], "")
			}),
	)

	pm := &prompter.PrompterMock{
		SelectFunc:         func(_, _ string, _ []string) (int, error) { return 1, nil },
		MarkdownEditorFunc: func(_, defVal string, _ bool) (string, error) { return defVal, nil },
		ConfirmFunc:        func(_ string, _ bool) (bool, error) { return true, nil },
	}

	output, err := runCommand(http, pm, true, "")
	assert.NoError(t, err)
	assert.Equal(t, "", output.String())
	assert.Equal(t, "✓ Approved pull request OWNER/REPO#123\n", output.Stderr())
}
