package git

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
)

func TestParseDiff_HunksByNewFileRange(t *testing.T) {
	diff := `diff --git a/main.go b/main.go
index 1234567..89abcde 100644
--- a/main.go
+++ b/main.go
@@ -3,4 +3,7 @@ package main
 func a() {}
-removed
+agent wrote this
+and this too
 func b() {}
@@ -12,3 +15,2 @@ func b() {}
-old
+new
`
	hunks, err := ParseDiff(diff)
	if err != nil {
		t.Fatalf("ParseDiff: %v", err)
	}
	want := []Hunk{
		{File: "main.go", StartLine: 3, EndLine: 9, OldStart: 3, OldCount: 4},
		{File: "main.go", StartLine: 15, EndLine: 16, OldStart: 12, OldCount: 3},
	}
	if !reflect.DeepEqual(hunks, want) {
		t.Fatalf("got %+v, want %+v", hunks, want)
	}
}

func TestParseDiff_SkipsPurelyDeletedHunks(t *testing.T) {
	// A hunk with new count 0 has no new-file lines to stamp; provmark skips it.
	diff := `diff --git a/gone.go b/gone.go
--- a/gone.go
+++ b/gone.go
@@ -1,2 +0,0 @@
-line one
-line two
`
	hunks, err := ParseDiff(diff)
	if err != nil {
		t.Fatalf("ParseDiff: %v", err)
	}
	if len(hunks) != 0 {
		t.Fatalf("expected no hunks for purely-deleted hunk, got %+v", hunks)
	}
}

func TestParseDiff_UsesNewHeaderPath(t *testing.T) {
	// `+++ b/` is authoritative when the diff --git line would be ambiguous.
	diff := `diff --git a/old.go b/renamed.go
--- a/old.go
+++ b/renamed.go
@@ -1,2 +1,3 @@ package x
 a
 b
+c
`
	hunks, err := ParseDiff(diff)
	if err != nil {
		t.Fatalf("ParseDiff: %v", err)
	}
	if len(hunks) != 1 || hunks[0].File != "renamed.go" {
		t.Fatalf("expected renamed.go, got %+v", hunks)
	}
}

func TestParseDiff_MultipleFiles(t *testing.T) {
	diff := `diff --git a/a.go b/a.go
--- a/a.go
+++ b/a.go
@@ -1,1 +1,2 @@ package a
 a
+b
diff --git a/b.go b/b.go
--- a/b.go
+++ b/b.go
@@ -1,1 +1,2 @@ package b
 c
+d
`
	hunks, err := ParseDiff(diff)
	if err != nil {
		t.Fatalf("ParseDiff: %v", err)
	}
	if len(hunks) != 2 || hunks[0].File != "a.go" || hunks[1].File != "b.go" {
		t.Fatalf("expected two files, got %+v", hunks)
	}
}

func TestParseDiff_AddedLineStartingWithPlusPlusIsNotAHeader(t *testing.T) {
	// Regression (v0.4.0): an added source line whose content starts with "++ "
	// is rendered as "+++ ..." and used to be read as the new-file path, so every
	// later hunk of the same file was attributed to the bogus name.
	diff := `diff --git a/a.go b/a.go
index 01f84f8..cb5a892 100644
--- a/a.go
+++ b/a.go
@@ -2 +2 @@ l1
-l2
+++ counter
@@ -10 +10 @@ l9
-l10
+AGENT10
`
	hunks, err := ParseDiff(diff)
	if err != nil {
		t.Fatalf("ParseDiff: %v", err)
	}
	want := []Hunk{
		{File: "a.go", StartLine: 2, EndLine: 2, OldStart: 2, OldCount: 1},
		{File: "a.go", StartLine: 10, EndLine: 10, OldStart: 10, OldCount: 1},
	}
	if !reflect.DeepEqual(hunks, want) {
		t.Fatalf("got %+v, want %+v", hunks, want)
	}
}

func TestParseDiff_QuotedAndSpacePaths(t *testing.T) {
	// Regression (v0.5.0): git quotes non-ASCII paths as octal escapes and
	// appends a TAB to ---/+++ headers for paths containing spaces. Stripping
	// the b/ prefix before unquoting and never trimming the TAB left Hunk.File
	// as `"b/\344..."` or "foo bar.go\t", so it no longer matched the
	// repo-relative name EditEvent.File carries.
	diff := "diff --git a/a.go b/a.go\n" +
		"--- a/a.go\n" +
		"+++ b/a.go\n" +
		"@@ -1 +1 @@\n" +
		"-a\n" +
		"+A\n" +
		"diff --git a/foo bar.go b/foo bar.go\n" +
		"--- a/foo bar.go\t\n" +
		"+++ b/foo bar.go\t\n" +
		"@@ -1 +1 @@\n" +
		"-a\n" +
		"+A\n" +
		"diff --git \"a/\\344\\270\\255\\346\\226\\207.go\" \"b/\\344\\270\\255\\346\\226\\207.go\"\n" +
		"--- \"a/\\344\\270\\255\\346\\226\\207.go\"\n" +
		"+++ \"b/\\344\\270\\255\\346\\226\\207.go\"\n" +
		"@@ -1 +1 @@\n" +
		"-a\n" +
		"+A\n"
	hunks, err := ParseDiff(diff)
	if err != nil {
		t.Fatalf("ParseDiff: %v", err)
	}
	want := []Hunk{
		{File: "a.go", StartLine: 1, EndLine: 1, OldStart: 1, OldCount: 1},
		{File: "foo bar.go", StartLine: 1, EndLine: 1, OldStart: 1, OldCount: 1},
		{File: "中文.go", StartLine: 1, EndLine: 1, OldStart: 1, OldCount: 1},
	}
	if !reflect.DeepEqual(hunks, want) {
		t.Fatalf("got %+v, want %+v", hunks, want)
	}

	if got := parseDiffGitPath(`diff --git "a/\344\270\255\346\226\207.go" "b/\344\270\255\346\226\207.go"`); got != "中文.go" {
		t.Fatalf("parseDiffGitPath quoted path = %q, want %q", got, "中文.go")
	}
	if got := parseHeaderPath(`+++ "b/\344\270\255\346\226\207.go"`); got != "中文.go" {
		t.Fatalf("parseHeaderPath quoted path = %q, want %q", got, "中文.go")
	}
	if got := parseHeaderPath("+++ b/foo bar.go\t"); got != "foo bar.go" {
		t.Fatalf("parseHeaderPath space path = %q, want %q", got, "foo bar.go")
	}
}

func TestParseDiff_RecordsOldSideRange(t *testing.T) {
	// A hunk header carries both sides; the old-side range is what lets
	// provenance translate retained prior regions through an insertion's line
	// shift (old 5-7 becomes new 7-9 after two lines are inserted at the top).
	diff := `diff --git a/a.go b/a.go
--- a/a.go
+++ b/a.go
@@ -5,3 +7,3 @@
-old
+new
`
	hunks, err := ParseDiff(diff)
	if err != nil {
		t.Fatalf("ParseDiff: %v", err)
	}
	want := []Hunk{{File: "a.go", StartLine: 7, EndLine: 9, OldStart: 5, OldCount: 3}}
	if !reflect.DeepEqual(hunks, want) {
		t.Fatalf("got %+v, want %+v", hunks, want)
	}
}

func TestUntrackedHunks_FullFilePerUntrackedFile(t *testing.T) {
	// Regression (v0.2.0): git diff never lists untracked files, so an
	// agent-written brand-new file was invisible to provmark stamp.
	// UntrackedHunks must surface each untracked file as a full-file hunk.
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"tracked.go":    "a\n",
		"new.go":        "one\ntwo\n",
		"no-eol.go":     "x\ny", // final line without newline still counts
		"sub/nested.go": "n1\nn2\nn3\n",
		"empty.go":      "",
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("ignored.go\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ignored.go"), []byte("i\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitInit(t, dir)
	runGit(t, dir, "add", "tracked.go", ".gitignore")
	runGit(t, dir, "commit", "-m", "init")

	hunks, err := UntrackedHunks(dir)
	if err != nil {
		t.Fatalf("UntrackedHunks: %v", err)
	}
	want := []Hunk{
		{File: "new.go", StartLine: 1, EndLine: 2},
		{File: "no-eol.go", StartLine: 1, EndLine: 2},
		{File: "sub/nested.go", StartLine: 1, EndLine: 3},
	}
	if !reflect.DeepEqual(hunks, want) {
		t.Fatalf("got %+v, want %+v", hunks, want)
	}
}

func TestDiff_ZeroContextCoversOnlyChangedLines(t *testing.T) {
	// Regression (v0.3.0): Diff used git's default 3 lines of context, so a
	// hunk's new-side range included unchanged lines on both sides. Correlate
	// stamps the whole hunk with the matched author-kind, so one agent line
	// turned into a region covering surrounding human-typed lines — blame and
	// review then reported those human lines as agent. Diff must ask git for
	// zero context so a hunk is exactly the changed lines.
	dir := t.TempDir()
	baseline := "h1\nh2\nh3\nh4\nh5\nh6\nh7\nh8\n"
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte(baseline), 0o644); err != nil {
		t.Fatal(err)
	}
	gitInit(t, dir)
	runGit(t, dir, "add", "a.go")
	runGit(t, dir, "commit", "-q", "-m", "init")
	// Only line 5 changes.
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte("h1\nh2\nh3\nh4\nAGENT5\nh6\nh7\nh8\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	hunks, err := Diff(dir, "HEAD")
	if err != nil {
		t.Fatalf("Diff: %v", err)
	}
	want := []Hunk{{File: "a.go", StartLine: 5, EndLine: 5, OldStart: 5, OldCount: 1}}
	if !reflect.DeepEqual(hunks, want) {
		t.Fatalf("got %+v, want %+v (context lines must not be stamped)", hunks, want)
	}
}

func TestDiff_ZeroContextSeparateHunksForDistantEdits(t *testing.T) {
	// The zero-context flag must not merge two separated edits into one hunk:
	// the demo's human-vs-agent split depends on git emitting two hunks.
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte("a\nb\nc\nd\ne\nf\ng\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitInit(t, dir)
	runGit(t, dir, "add", "a.go")
	runGit(t, dir, "commit", "-q", "-m", "init")
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte("a\nB\nc\nd\ne\nF\ng\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	hunks, err := Diff(dir, "HEAD")
	if err != nil {
		t.Fatalf("Diff: %v", err)
	}
	want := []Hunk{
		{File: "a.go", StartLine: 2, EndLine: 2, OldStart: 2, OldCount: 1},
		{File: "a.go", StartLine: 6, EndLine: 6, OldStart: 6, OldCount: 1},
	}
	if !reflect.DeepEqual(hunks, want) {
		t.Fatalf("got %+v, want %+v", hunks, want)
	}
}

// gitInit creates a throwaway repo with a committable identity.
func gitInit(t *testing.T, dir string) {
	t.Helper()
	runGit(t, dir, "init", "-q")
	runGit(t, dir, "config", "user.email", "test@example.com")
	runGit(t, dir, "config", "user.name", "Test")
}

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	full := append([]string{"-C", dir}, args...)
	out, err := exec.Command("git", full...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func TestDiff_EmptyTreeBaseCoversFreshRepo(t *testing.T) {
	// Regression (v0.2.0): in a repo with no commits, plain `git diff` is
	// worktree-vs-index and shows nothing for a staged file. Diffing against
	// the empty tree shows all tracked content as added.
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte("a\nb\nc\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitInit(t, dir)
	runGit(t, dir, "add", "a.go")

	hunks, err := Diff(dir, EmptyTreeSHA)
	if err != nil {
		t.Fatalf("Diff against empty tree: %v", err)
	}
	want := []Hunk{{File: "a.go", StartLine: 1, EndLine: 3}}
	if !reflect.DeepEqual(hunks, want) {
		t.Fatalf("got %+v, want %+v", hunks, want)
	}
}

func TestParseBlame_LineOrderAndFields(t *testing.T) {
	out := []byte(`0123456789abcdef0123456789abcdef01234567 (You 2024-01-01 00:00:00 +0000 1)
author You
author-mail <you@example.com>
summary msg
filename main.go
	first line
9876543210fedcba9876543210fedcba9876543210 (You 2024-01-01 00:00:00 +0000 2)
author You
	second line
`)
	lines, err := ParseBlame(out)
	if err != nil {
		t.Fatalf("ParseBlame: %v", err)
	}
	if len(lines) != 2 {
		t.Fatalf("expected 2 lines, got %d", len(lines))
	}
	if lines[0].LineNo != 1 || lines[0].Content != "first line" || lines[0].Author != "You" || lines[0].Commit != "0123456" {
		t.Fatalf("line 0 wrong: %+v", lines[0])
	}
	if lines[1].LineNo != 2 || lines[1].Content != "second line" {
		t.Fatalf("line 1 wrong: %+v", lines[1])
	}
}
