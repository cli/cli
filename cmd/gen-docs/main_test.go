package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cli/cli/v2/pkg/cmdutil"
)

func Test_run(t *testing.T) {
	dir := t.TempDir()
	args := []string{"--man-page", "--website", "--doc-path", dir}
	err := run(args)
	if err != nil {
		t.Fatalf("got error: %v", err)
	}

	manPage, err := os.ReadFile(dir + "/gh-issue-create.1")
	if err != nil {
		t.Fatalf("error reading `gh-issue-create.1`: %v", err)
	}
	if !strings.Contains(string(manPage), `\fBgh issue create`) {
		t.Fatal("man page corrupted")
	}

	markdownPage, err := os.ReadFile(dir + "/gh_issue_create.md")
	if err != nil {
		t.Fatalf("error reading `gh_issue_create.md`: %v", err)
	}
	if !strings.Contains(string(markdownPage), `## gh issue create`) {
		t.Fatal("markdown page corrupted")
	}
}

func Test_run_multiAccountHelpTopic(t *testing.T) {
	t.Run("omits multi-account help topic when gate is off", func(t *testing.T) {
		t.Setenv(cmdutil.EnvExperimentalMultiAccount, "")
		dir := t.TempDir()
		if err := run([]string{"--website", "--doc-path", dir}); err != nil {
			t.Fatalf("got error: %v", err)
		}
		if _, err := os.Stat(filepath.Join(dir, "gh_help_multi-account.md")); !os.IsNotExist(err) {
			t.Fatalf("expected gh_help_multi-account.md to be omitted when gate is off, stat err=%v", err)
		}
	})

	t.Run("generates gh_help_multi-account.md without --account option when gate is on", func(t *testing.T) {
		t.Setenv(cmdutil.EnvExperimentalMultiAccount, "1")
		dir := t.TempDir()
		if err := run([]string{"--website", "--doc-path", dir}); err != nil {
			t.Fatalf("got error: %v", err)
		}
		content, err := os.ReadFile(filepath.Join(dir, "gh_help_multi-account.md"))
		if err != nil {
			t.Fatalf("error reading gh_help_multi-account.md: %v", err)
		}
		md := string(content)
		if strings.Contains(md, "### Options inherited from parent commands") || strings.Contains(md, "<code>--account &lt;string&gt;</code>") {
			t.Fatalf("expected gh_help_multi-account.md to omit inherited --account option:\n%s", md)
		}
		if !strings.Contains(md, "PRECEDENCE") {
			t.Fatalf("expected gh_help_multi-account.md to include precedence documentation")
		}
	})
}
