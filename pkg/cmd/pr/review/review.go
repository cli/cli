package review

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/MakeNowJust/heredoc"
	"github.com/cli/cli/v2/api"
	"github.com/cli/cli/v2/internal/attachments"
	"github.com/cli/cli/v2/internal/gh"
	"github.com/cli/cli/v2/internal/gh/ghtelemetry"
	"github.com/cli/cli/v2/internal/ghrepo"
	"github.com/cli/cli/v2/internal/prompter"
	"github.com/cli/cli/v2/pkg/cmd/pr/shared"
	"github.com/cli/cli/v2/pkg/cmdutil"
	"github.com/cli/cli/v2/pkg/iostreams"
	"github.com/cli/cli/v2/pkg/markdown"
	"github.com/spf13/cobra"
)

type ReviewOptions struct {
	HttpClient func() (*http.Client, error)
	Config     func() (gh.Config, error)
	IO         *iostreams.IOStreams
	Prompter   prompter.Prompter

	Finder shared.PRFinder

	SelectorArg     string
	InteractiveMode bool
	ReviewType      api.PullRequestReviewState
	Body            string

	BodyDir     string
	AttachFlag  *attachments.Flag
	AttachEvent *attachments.TelemetryEvent
	Assets      []attachments.UserAsset
}

func NewCmdReview(f *cmdutil.Factory, telemetry ghtelemetry.InvocationRecorder, runF func(*ReviewOptions) error) *cobra.Command {
	opts := &ReviewOptions{
		IO:         f.IOStreams,
		HttpClient: f.HttpClient,
		Config:     f.Config,
		Prompter:   f.Prompter,
	}

	var (
		flagApprove        bool
		flagRequestChanges bool
		flagComment        bool
	)

	var bodyFile string

	cmd := &cobra.Command{
		Use:   "review [<number> | <url> | <branch>]",
		Short: "Add a review to a pull request",
		Long: heredoc.Docf(`
			Add a review to a pull request.

			Without an argument, the pull request that belongs to the current branch is reviewed.

			Use %[1]s--attach%[1]s to upload an image or video. If the body already references an
			attached file, such as %[1]s![alt](./login.png)%[1]s, that reference is rewritten to point
			at the uploaded asset. Paths in a %[1]s--body-file%[1]s are relative to its directory,
			falling back to the working directory. Any attached file the body does not reference
			is appended to the end of the review.
			You can attach up to 50 files per command.

			Alt text for an image follows the path after %[1]s#%[1]s, as in
			%[1]s--attach './login.png#The login error state'%[1]s. Without it the filename is used.
			A reference already in the body keeps the alt text written there. Video renders
			as a player and has no alt text, so it cannot be given any.

			If some attachments upload and others fail, the review is still submitted with the
			ones that succeeded, and the command exits with a non-zero status.
		`, "`"),
		Example: heredoc.Doc(`
			# Approve the pull request of the current branch
			$ gh pr review --approve

			# Leave a review comment for the current branch
			$ gh pr review --comment -b "interesting"

			# Add a review for a specific pull request
			$ gh pr review 123

			# Request changes on a specific pull request
			$ gh pr review 123 -r -b "needs more ASCII art"

			# Request changes with an attached screenshot, with alt text after "#"
			$ gh pr review 123 -r --attach './login.png#The login error state'

			# Attach multiple files by repeating the flag
			$ gh pr review 123 -c --attach ./before.png --attach ./after.png
		`),
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			opts.Finder = shared.NewFinder(f)

			if repoOverride, _ := cmd.Flags().GetString("repo"); repoOverride != "" && len(args) == 0 {
				return cmdutil.FlagErrorf("argument required when using the --repo flag")
			}

			if len(args) > 0 {
				opts.SelectorArg = args[0]
			}

			bodyProvided := cmd.Flags().Changed("body")
			bodyFileProvided := bodyFile != ""

			if err := cmdutil.MutuallyExclusive(
				"specify only one of `--body` or `--body-file`",
				bodyProvided,
				bodyFileProvided,
			); err != nil {
				return err
			}
			if bodyFileProvided {
				var err error
				opts.Body, opts.BodyDir, err = cmdutil.ReadMarkdownBodyFile(bodyFile, opts.IO.In)
				if err != nil {
					return err
				}
			}

			found := 0
			if flagApprove {
				found++
				opts.ReviewType = api.ReviewApprove
			}
			if flagRequestChanges {
				found++
				opts.ReviewType = api.ReviewRequestChanges
			}
			if flagComment {
				found++
				opts.ReviewType = api.ReviewComment
			}

			if found > 1 {
				return cmdutil.FlagErrorf("need exactly one of --approve, --request-changes, or --comment")
			}

			if found == 0 && opts.Body != "" {
				return cmdutil.FlagErrorf("--body unsupported without --approve, --request-changes, or --comment")
			}

			if found == 0 {
				if !opts.IO.CanPrompt() {
					return cmdutil.FlagErrorf("--approve, --request-changes, or --comment required when not running interactively")
				}
				opts.InteractiveMode = true
			}

			var err error
			opts.AttachEvent = attachments.BeginTelemetry(telemetry, cmd.CommandPath(), opts.AttachFlag.Count())
			opts.Assets, err = opts.AttachFlag.UserAssets()
			if err != nil {
				return err
			}

			if opts.Body == "" && len(opts.Assets) == 0 {
				if flagRequestChanges {
					return cmdutil.FlagErrorf("body cannot be blank for request-changes review")
				}
				if flagComment {
					return cmdutil.FlagErrorf("body cannot be blank for comment review")
				}
			}

			if runF != nil {
				return runF(opts)
			}
			return reviewRun(opts)
		},
	}

	cmd.Flags().BoolVarP(&flagApprove, "approve", "a", false, "Approve pull request")
	cmd.Flags().BoolVarP(&flagRequestChanges, "request-changes", "r", false, "Request changes on a pull request")
	cmd.Flags().BoolVarP(&flagComment, "comment", "c", false, "Comment on a pull request")
	cmd.Flags().StringVarP(&opts.Body, "body", "b", "", "Specify the body of a review")
	cmd.Flags().StringVarP(&bodyFile, "body-file", "F", "", "Read body text from `file` (use \"-\" to read from standard input)")
	opts.AttachFlag = attachments.AddFlag(cmd)

	return cmd
}

func reviewRun(opts *ReviewOptions) error {
	findOptions := shared.FindOptions{
		Selector: opts.SelectorArg,
		Fields:   []string{"id", "number"},
	}
	if len(opts.Assets) > 0 {
		findOptions.Fields = append(findOptions.Fields, "repository")
	}
	pr, baseRepo, err := opts.Finder.Find(findOptions)
	if err != nil {
		return err
	}

	// Built before the prompts, so a run that cannot upload stops early.
	var httpClient *http.Client
	var uploader *attachments.Uploader
	if len(opts.Assets) > 0 {
		httpClient, err = opts.HttpClient()
		if err != nil {
			return err
		}
		uploader, err = attachments.NewUploader(httpClient, baseRepo.RepoHost(), pr.RepositoryDatabaseID(), pr.RepositoryViewerPermission())
		if err != nil {
			return err
		}
	}

	var reviewData *api.PullRequestReviewInput
	if opts.InteractiveMode {
		reviewData, err = reviewSurvey(opts)
		if err != nil {
			return err
		}
		if reviewData == nil {
			fmt.Fprint(opts.IO.ErrOut, "Discarding.\n")
			return nil
		}
	} else {
		reviewData = &api.PullRequestReviewInput{
			State: opts.ReviewType,
			Body:  opts.Body,
		}
	}

	var uploadErr error
	if uploader != nil {
		var body string
		var uploadResult attachments.UploadResult
		body, uploadResult, uploadErr = uploader.UploadAndAttach(context.Background(), reviewData.Body, opts.BodyDir, opts.Assets)
		opts.AttachEvent.RecordOperations(uploadResult)
		if uploadErr != nil && uploadResult.Uploaded == 0 {
			return fmt.Errorf("%w\nno review was submitted", uploadErr)
		}
		reviewData.Body = body
	}

	if httpClient == nil {
		httpClient, err = opts.HttpClient()
		if err != nil {
			return err
		}
	}
	apiClient := api.NewClientFromHTTP(httpClient)

	err = api.AddReview(apiClient, baseRepo, pr, reviewData)
	if err != nil {
		// Upload first: an uploaded asset outlives the failed write, and the
		// user needs to know it exists before hearing the review did not save.
		return errors.Join(uploadErr, fmt.Errorf("failed to create review: %w", err))
	}

	if !opts.IO.IsStdoutTTY() || !opts.IO.IsStderrTTY() {
		return uploadErr
	}

	cs := opts.IO.ColorScheme()

	switch reviewData.State {
	case api.ReviewComment:
		fmt.Fprintf(opts.IO.ErrOut, "%s Reviewed pull request %s#%d\n", cs.Muted("-"), ghrepo.FullName(baseRepo), pr.Number)
	case api.ReviewApprove:
		fmt.Fprintf(opts.IO.ErrOut, "%s Approved pull request %s#%d\n", cs.SuccessIcon(), ghrepo.FullName(baseRepo), pr.Number)
	case api.ReviewRequestChanges:
		fmt.Fprintf(opts.IO.ErrOut, "%s Requested changes to pull request %s#%d\n", cs.Red("+"), ghrepo.FullName(baseRepo), pr.Number)
	}

	return uploadErr
}

func reviewSurvey(opts *ReviewOptions) (*api.PullRequestReviewInput, error) {
	options := []string{"Comment", "Approve", "Request Changes"}
	reviewType, err := opts.Prompter.Select(
		"What kind of review do you want to give?",
		options[0],
		options)
	if err != nil {
		return nil, err
	}

	var reviewState api.PullRequestReviewState

	switch reviewType {
	case 0:
		reviewState = api.ReviewComment
	case 1:
		reviewState = api.ReviewApprove
	case 2:
		reviewState = api.ReviewRequestChanges
	default:
		panic("unreachable state")
	}

	blankAllowed := false
	if reviewState == api.ReviewApprove || len(opts.Assets) > 0 {
		blankAllowed = true
	}

	body, err := opts.Prompter.MarkdownEditor("Review body", "", blankAllowed)
	if err != nil {
		return nil, err
	}

	if body == "" && len(opts.Assets) == 0 && (reviewState == api.ReviewComment || reviewState == api.ReviewRequestChanges) {
		return nil, errors.New("this type of review cannot be blank")
	}

	if len(body) > 0 {
		renderedBody, err := markdown.Render(body,
			markdown.WithTheme(opts.IO.TerminalTheme()),
			markdown.WithWrap(opts.IO.TerminalWidth()))
		if err != nil {
			return nil, err
		}

		fmt.Fprintf(opts.IO.Out, "Got:\n%s", renderedBody)
	}

	confirm, err := opts.Prompter.Confirm("Submit?", true)
	if err != nil {
		return nil, err
	}

	if !confirm {
		return nil, nil
	}

	return &api.PullRequestReviewInput{
		Body:  body,
		State: reviewState,
	}, nil
}
