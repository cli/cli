package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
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

	for _, name := range []string{"gh_help.md", "gh_help_environment.md"} {
		page, err := os.ReadFile(dir + "/" + name)
		if err != nil {
			t.Fatalf("error reading `%s`: %v", name, err)
		}
		md := string(page)
		if strings.Contains(md, "### Options inherited from parent commands") || strings.Contains(md, "<code>--account &lt;string&gt;</code>") {
			t.Fatalf("expected %s to omit inherited --account option:\n%s", name, md)
		}
	}
}

func Test_run_multiAccountHelpTopic(t *testing.T) {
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
	for _, expected := range []string{"gh auth identity edit", "gh auth identity reset", "--git-name", "--git-email", "--owner", "2.36"} {
		if !strings.Contains(md, expected) {
			t.Fatalf("expected gh_help_multi-account.md to document %q", expected)
		}
	}
	for _, docName := range []string{"gh_auth_identity_edit.md", "gh_auth_identity_reset.md"} {
		page, err := os.ReadFile(filepath.Join(dir, docName))
		if err != nil {
			t.Fatalf("error reading %s: %v", docName, err)
		}
		if strings.Contains(string(page), "<code>--account &lt;string&gt;</code>") {
			t.Fatalf("expected %s to omit inherited --account option", docName)
		}
	}
}
