package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// These tests lock the plan §3 happy path (stamp → review → mark → blame) by
// driving the real command functions against a throwaway git repo — the layer
// that wires adapters, diff parsing, correlation, review and blame together,
// which v0.1 shipped with zero coverage.

// newTestRepo creates a committed one-file repo and returns its path.
func newTestRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	writeFile(t, dir, "a.go", "a\nb\nc\n")
	writeFile(t, dir, "b.go", "x\ny\n")
	runGit(t, dir, "init", "-q")
	runGit(t, dir, "config", "user.email", "test@example.com")
	runGit(t, dir, "config", "user.name", "Test")
	runGit(t, dir, "add", "-A")
	runGit(t, dir, "commit", "-q", "-m", "init")
	return dir
}

func writeFile(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// writeEvents writes a claude-code JSONL session log into its own temp dir
// (outside the repo under test) covering the given edits, so untracked-file
// stamping sees only the fixture's intended changes.
func writeEvents(t *testing.T, lines ...string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "session.jsonl")
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	full := append([]string{"-C", dir}, args...)
	if out, err := exec.Command("git", full...).CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func runStampCmd(t *testing.T, dir, log string) (stdout, stderr string) {
	t.Helper()
	var out, errBuf bytes.Buffer
	if err := runStamp(dir, log, "claude-code", &out, &errBuf); err != nil {
		t.Fatalf("runStamp: %v\nstderr: %s", err, errBuf.String())
	}
	return out.String(), errBuf.String()
}

func runReviewCmd(t *testing.T, dir string) string {
	t.Helper()
	var out bytes.Buffer
	if err := runReview(dir, false, &out); err != nil {
		t.Fatalf("runReview: %v", err)
	}
	return out.String()
}

// sidecarStamp mirrors the JSON fields tests assert on in .provmark.json.
type sidecarStamp struct {
	Region struct {
		File  string `json:"file"`
		Start int    `json:"start"`
		End   int    `json:"end"`
	} `json:"region"`
	AuthorKind string `json:"author_kind"`
	SessionID  string `json:"session_id"`
	Reviewed   bool   `json:"reviewed"`
}

func readSidecar(t *testing.T, dir string) []sidecarStamp {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, ".provmark.json"))
	if err != nil {
		t.Fatalf("read sidecar: %v", err)
	}
	var pm struct {
		Stamps []sidecarStamp `json:"stamps"`
	}
	if err := json.Unmarshal(data, &pm); err != nil {
		t.Fatalf("parse sidecar: %v\n%s", err, data)
	}
	return pm.Stamps
}

// blameKindAt returns the author-kind column for one line of provmark blame output.
func blameKindAt(t *testing.T, out string, line int) string {
	t.Helper()
	for _, l := range strings.Split(out, "\n") {
		fields := strings.Fields(l)
		if len(fields) >= 2 && fields[0] == strconv.Itoa(line) {
			return fields[1]
		}
	}
	return ""
}

// writeEventsWithBOM writes the JSONL session log with a leading UTF-8 BOM.
func writeEventsWithBOM(t *testing.T, lines ...string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "session-bom.jsonl")
	body := "\xef\xbb\xbf" + strings.Join(lines, "\n") + "\n"
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestStampReviewMarkBlame_HappyPath(t *testing.T) {
	dir := newTestRepo(t)
	// Agent edits a.go line 2; the human leaves b.go untouched.
	writeFile(t, dir, "a.go", "a\nAGENT-EDIT\nc\n")
	log := writeEvents(t,
		`{"file":"a.go","start_line":2,"end_line":2,"session_id":"s1"}`)

	stdout, _ := runStampCmd(t, dir, log)
	if !strings.Contains(stdout, "stamped 1 hunk(s)") {
		t.Fatalf("stamp summary should report the stamped hunk:\n%s", stdout)
	}

	review := runReviewCmd(t, dir)
	if !strings.Contains(review, "1 unreviewed agent region(s)") ||
		!strings.Contains(review, "a.go:") || !strings.Contains(review, "claude-code s1") {
		t.Fatalf("review should list the a.go agent region with session detail:\n%s", review)
	}

	var markOut bytes.Buffer
	if err := runMark(dir, "a.go:2-2", &markOut); err != nil {
		t.Fatalf("runMark: %v", err)
	}
	if !strings.Contains(markOut.String(), "marked 1") {
		t.Fatalf("mark output should report 1 marked:\n%s", markOut.String())
	}
	if review := runReviewCmd(t, dir); !strings.Contains(review, "no unreviewed agent regions") {
		t.Fatalf("review after mark should be clean:\n%s", review)
	}

	var blameOut bytes.Buffer
	if err := runBlame(dir, "a.go", &blameOut); err != nil {
		t.Fatalf("runBlame: %v", err)
	}
	if !strings.Contains(blameOut.String(), "agent: s1 (claude-code)") {
		t.Fatalf("blame should attribute the agent line with session detail:\n%s", blameOut.String())
	}
}

func TestStamp_RetainsCommittedRegionsAcrossRestamp(t *testing.T) {
	// Regression (v0.2.0): re-stamping used to replace the sidecar, so the
	// committed a.go agent region vanished and blame regressed to "-".
	dir := newTestRepo(t)
	writeFile(t, dir, "a.go", "a\nAGENT-ONE\nc\n")
	log1 := writeEvents(t, `{"file":"a.go","start_line":2,"end_line":2,"session_id":"s1"}`)
	runStampCmd(t, dir, log1)
	var markOut bytes.Buffer
	if err := runMark(dir, "a.go:2-2", &markOut); err != nil {
		t.Fatalf("runMark: %v", err)
	}
	runGit(t, dir, "add", "-A")
	runGit(t, dir, "commit", "-q", "-m", "c1")

	// A second agent session edits the other tracked file; re-stamp.
	writeFile(t, dir, "b.go", "x\nAGENT-TWO\n")
	log2 := writeEvents(t, `{"file":"b.go","start_line":2,"end_line":2,"session_id":"s2"}`)
	stdout, _ := runStampCmd(t, dir, log2)
	if !strings.Contains(stdout, "2 region(s) recorded") {
		t.Fatalf("re-stamp should retain the prior region in the sidecar:\n%s", stdout)
	}

	var blameOut bytes.Buffer
	if err := runBlame(dir, "a.go", &blameOut); err != nil {
		t.Fatalf("runBlame: %v", err)
	}
	if !strings.Contains(blameOut.String(), "agent: s1 (claude-code)") {
		t.Fatalf("blame must keep attribution for the committed agent region:\n%s", blameOut.String())
	}
}

func TestStamp_CoversUntrackedNewFile(t *testing.T) {
	// Regression (v0.2.0): a brand-new untracked file never appears in
	// `git diff`, so an agent-authored file stamped as "no uncommitted hunks"
	// and the review gate reported "clean to commit".
	dir := newTestRepo(t)
	writeFile(t, dir, "newfile.go", "// agent wrote this file\n// line two\n")
	log := writeEvents(t, `{"file":"newfile.go","start_line":1,"end_line":2,"session_id":"s1"}`)

	stdout, stderr := runStampCmd(t, dir, log)
	if strings.Contains(stderr, "no uncommitted hunks") {
		t.Fatalf("untracked new file must be stampable:\nstdout: %s\nstderr: %s", stdout, stderr)
	}
	review := runReviewCmd(t, dir)
	if !strings.Contains(review, "newfile.go:1-2") {
		t.Fatalf("review must list the new file's agent region:\n%s", review)
	}
}

func TestStamp_FreshRepoStagedFile(t *testing.T) {
	// Regression (v0.2.0): with no commits yet, the code used to run plain
	// `git diff` (worktree vs index), which shows nothing for a staged file.
	dir := t.TempDir()
	writeFile(t, dir, "a.go", "a\nb\nc\n")
	runGit(t, dir, "init", "-q")
	runGit(t, dir, "config", "user.email", "test@example.com")
	runGit(t, dir, "config", "user.name", "Test")
	runGit(t, dir, "add", "a.go")
	log := writeEvents(t, `{"file":"a.go","start_line":1,"end_line":3,"session_id":"s1"}`)

	stdout, stderr := runStampCmd(t, dir, log)
	if strings.Contains(stderr, "no uncommitted hunks") {
		t.Fatalf("a staged file in a fresh repo must be stampable:\nstdout: %s\nstderr: %s", stdout, stderr)
	}
	review := runReviewCmd(t, dir)
	if !strings.Contains(review, "a.go:1-3") {
		t.Fatalf("review must list the staged file's agent region:\n%s", review)
	}
}

func TestStamp_NoPhantomAgentRegionAfterHumanRewrite(t *testing.T) {
	// Regression (v0.3.0): after a human rewrote the line an agent had authored,
	// blame reported the line human while review still listed the stale agent
	// region as unreviewed — the review gate flagged a region with no agent lines
	// left. The two views of the sidecar must agree.
	dir := newTestRepo(t)
	writeFile(t, dir, "a.go", "a\nAGENT\nc\n")
	log := writeEvents(t, `{"file":"a.go","start_line":2,"end_line":2,"session_id":"s1"}`)
	runStampCmd(t, dir, log)
	runGit(t, dir, "add", "-A")
	runGit(t, dir, "commit", "-q", "-m", "c1")

	// The human rewrites that line themselves; no agent session log this time.
	writeFile(t, dir, "a.go", "a\nHUMAN\nc\n")
	runStampCmd(t, dir, "")

	var blameOut bytes.Buffer
	if err := runBlame(dir, "a.go", &blameOut); err != nil {
		t.Fatalf("runBlame: %v", err)
	}
	if !strings.Contains(blameOut.String(), "human") {
		t.Fatalf("blame should report the rewritten line human:\n%s", blameOut.String())
	}
	if review := runReviewCmd(t, dir); !strings.Contains(review, "no unreviewed agent regions") {
		t.Fatalf("review must agree with blame and be clean:\n%s", review)
	}
}

func TestStamp_TrackedSidecarNotStampedAsEdit(t *testing.T) {
	// Regression (v0.3.0): the sidecar was excluded only from the untracked path.
	// Once .provmark.json was committed and then modified by an earlier stamp,
	// `git diff HEAD` listed it as an ordinary changed file and the next stamp
	// recorded the sidecar's own lines as edit regions.
	dir := newTestRepo(t)
	writeFile(t, dir, "a.go", "a\nAGENT\nc\n")
	log1 := writeEvents(t, `{"file":"a.go","start_line":2,"end_line":2,"session_id":"s1"}`)
	runStampCmd(t, dir, log1)
	runGit(t, dir, "add", "-A")
	runGit(t, dir, "commit", "-q", "-m", "c1") // the sidecar is now tracked

	writeFile(t, dir, "a.go", "a\nAGENT\nAGENT2\n")
	log2 := writeEvents(t, `{"file":"a.go","start_line":3,"end_line":3,"session_id":"s2"}`)
	runStampCmd(t, dir, log2) // writes a new sidecar, now dirty against HEAD
	runStampCmd(t, dir, log2) // third stamp: the dirty sidecar appears in git diff HEAD

	data, err := os.ReadFile(filepath.Join(dir, ".provmark.json"))
	if err != nil {
		t.Fatalf("read sidecar: %v", err)
	}
	if strings.Contains(string(data), `"file": ".provmark.json"`) {
		t.Fatalf("the sidecar must never record itself as an edit:\n%s", data)
	}
}

func TestStamp_AddedPlusPlusLineKeepsFileAttribution(t *testing.T) {
	// Regression (v0.4.0): an added line whose content starts with "++ " is
	// rendered as "+++ ..." by git and was read as the diff's new-file header, so
	// a later hunk in the same file was stamped under a bogus filename and the
	// agent region vanished from review.
	dir := t.TempDir()
	writeFile(t, dir, "a.go", "l1\nl2\nl3\nl4\nl5\nl6\nl7\nl8\nl9\nl10\n")
	runGit(t, dir, "init", "-q")
	runGit(t, dir, "config", "user.email", "test@example.com")
	runGit(t, dir, "config", "user.name", "Test")
	runGit(t, dir, "add", "-A")
	runGit(t, dir, "commit", "-q", "-m", "init")

	writeFile(t, dir, "a.go", "l1\n++ counter\nl3\nl4\nl5\nl6\nl7\nl8\nl9\nAGENT10\n")
	log := writeEvents(t, `{"file":"a.go","start_line":10,"end_line":10,"session_id":"s1"}`)
	runStampCmd(t, dir, log)

	review := runReviewCmd(t, dir)
	if !strings.Contains(review, "a.go:10-10") {
		t.Fatalf("the agent region must stay keyed to a.go:\n%s", review)
	}
	var blameOut bytes.Buffer
	if err := runBlame(dir, "a.go", &blameOut); err != nil {
		t.Fatalf("runBlame: %v", err)
	}
	if !strings.Contains(blameOut.String(), "agent: s1 (claude-code)") {
		t.Fatalf("blame must attribute line 10 to the agent:\n%s", blameOut.String())
	}
}

func TestReview_NoSidecarDoesNotClaimClean(t *testing.T) {
	// Regression (v0.4.0): with no .provmark.json at all, review printed
	// "no unreviewed agent regions — clean to commit" and exited 0 — a pass
	// verdict backed by zero provenance. The absence must be reported instead.
	dir := newTestRepo(t)
	out := runReviewCmd(t, dir)
	if strings.Contains(out, "clean to commit") {
		t.Fatalf("an unstamped repo must not be reported clean:\n%s", out)
	}
	if !strings.Contains(out, "no provenance recorded yet") || !strings.Contains(out, "provmark stamp") {
		t.Fatalf("review should say nothing is stamped and how to stamp:\n%s", out)
	}
	// The verdict is still non-blocking.
	if err := runReview(dir, false, &bytes.Buffer{}); err != nil {
		t.Fatalf("review must stay non-blocking: %v", err)
	}
}

func TestBlameAndMark_NormalizeUserPaths(t *testing.T) {
	// Regression (v0.4.0): blame and review --mark compared the user's path
	// verbatim against the sidecar's repo-relative path, so "./a.go" rendered
	// every line unknown and "./a.go:4-5" marked nothing at exit 0.
	dir := newTestRepo(t)
	writeFile(t, dir, "a.go", "a\nb\nc\nA4\nA5\n")
	log := writeEvents(t, `{"file":"a.go","start_line":4,"end_line":5,"session_id":"s1"}`)
	runStampCmd(t, dir, log)

	for _, arg := range []string{"./a.go", filepath.Join(dir, "a.go")} {
		var out bytes.Buffer
		if err := runBlame(dir, arg, &out); err != nil {
			t.Fatalf("runBlame(%q): %v", arg, err)
		}
		if !strings.Contains(out.String(), "agent: s1 (claude-code)") {
			t.Fatalf("blame %q must resolve to a.go's stamps:\n%s", arg, out.String())
		}
	}

	var markOut bytes.Buffer
	if err := runMark(dir, "./a.go:4-5", &markOut); err != nil {
		t.Fatalf("runMark: %v", err)
	}
	if !strings.Contains(markOut.String(), "marked 1") {
		t.Fatalf("marking ./a.go:4-5 must match a.go's agent region:\n%s", markOut.String())
	}
	if review := runReviewCmd(t, dir); !strings.Contains(review, "no unreviewed agent regions") {
		t.Fatalf("review should be clean after the mark:\n%s", review)
	}
}

func TestStamp_TrimmedPriorRegionAgreesWithBlame(t *testing.T) {
	// Regression (v0.4.0): when the fresh diff re-stamped only part of a prior
	// agent region, both stamps stayed whole in the sidecar, so blame said human
	// for the rewritten lines while review still listed the full agent region.
	dir := newTestRepo(t)
	writeFile(t, dir, "a.go", "A1\nA2\nA3\nA4\nA5\n")
	log := writeEvents(t, `{"file":"a.go","start_line":1,"end_line":5,"session_id":"s1"}`)
	runStampCmd(t, dir, log)
	runGit(t, dir, "add", "-A")
	runGit(t, dir, "commit", "-q", "-m", "c1")

	// A human rewrites lines 1-3; no agent log for this stamp.
	writeFile(t, dir, "a.go", "H1\nH2\nH3\nA4\nA5\n")
	runStampCmd(t, dir, "")

	var blameOut bytes.Buffer
	if err := runBlame(dir, "a.go", &blameOut); err != nil {
		t.Fatalf("runBlame: %v", err)
	}
	if !strings.Contains(blameOut.String(), "human") {
		t.Fatalf("blame should report the rewritten lines human:\n%s", blameOut.String())
	}
	review := runReviewCmd(t, dir)
	if !strings.Contains(review, "a.go:4-5") {
		t.Fatalf("review should flag the surviving agent lines 4-5:\n%s", review)
	}
	if strings.Contains(review, "a.go:1-5") {
		t.Fatalf("review must not claim the human-rewritten lines 1-3:\n%s", review)
	}
}

func TestStamp_RestampAfterTopInsertionAgreesWithBlame(t *testing.T) {
	// Regression (v0.5.0): after lines were inserted above a committed agent
	// region, the retained stamp kept its old HEAD coordinates, so blame marked
	// human baseline lines as agent and the real agent lines lost attribution.
	dir := newTestRepo(t)
	// Baseline a.go has 10 human lines, stamped so the sidecar carries their
	// authorship before the agent edit.
	writeFile(t, dir, "a.go", "l1\nl2\nl3\nl4\nl5\nl6\nl7\nl8\nl9\nl10\n")
	runStampCmd(t, dir, "")
	runGit(t, dir, "add", "-A")
	runGit(t, dir, "commit", "-q", "-m", "baseline")

	// The agent rewrites lines 5-7.
	writeFile(t, dir, "a.go", "l1\nl2\nl3\nl4\nA5\nA6\nA7\nl8\nl9\nl10\n")
	log := writeEvents(t, `{"file":"a.go","start_line":5,"end_line":7,"session_id":"s1"}`)
	runStampCmd(t, dir, log)
	runGit(t, dir, "add", "-A")
	runGit(t, dir, "commit", "-q", "-m", "agent edit")

	// A human inserts two lines at the top: the agent region moves to 7-9.
	writeFile(t, dir, "a.go", "new1\nnew2\nl1\nl2\nl3\nl4\nA5\nA6\nA7\nl8\nl9\nl10\n")
	runStampCmd(t, dir, "")

	review := runReviewCmd(t, dir)
	if !strings.Contains(review, "a.go:7-9") {
		t.Fatalf("review should flag the remapped agent lines 7-9:\n%s", review)
	}
	if strings.Contains(review, "a.go:5-7") {
		t.Fatalf("review must not keep the stale 5-7 coordinates:\n%s", review)
	}

	var blameOut bytes.Buffer
	if err := runBlame(dir, "a.go", &blameOut); err != nil {
		t.Fatalf("runBlame: %v", err)
	}
	kinds := make(map[int]string)
	for _, line := range strings.Split(blameOut.String(), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		n, err := strconv.Atoi(fields[0])
		if err != nil {
			continue
		}
		kinds[n] = fields[1]
	}
	for line := 1; line <= 12; line++ {
		want := "human"
		if line >= 7 && line <= 9 {
			want = "agent"
		}
		if kinds[line] != want {
			t.Fatalf("blame line %d = %q, want %q\n%s", line, kinds[line], want, blameOut.String())
		}
	}
}

func TestStamp_UnreadableLogLeavesSidecarIntact(t *testing.T) {
	// Regression (v0.4.0): a typo'd --from path degraded to all-human, so the
	// next stamp rewrote a recorded agent region as reviewed human at exit 0.
	dir := newTestRepo(t)
	writeFile(t, dir, "a.go", "a\nAGENT\nc\n")
	log := writeEvents(t, `{"file":"a.go","start_line":2,"end_line":2,"session_id":"s1"}`)
	runStampCmd(t, dir, log)
	runGit(t, dir, "add", "-A")
	runGit(t, dir, "commit", "-q", "-m", "c1")

	writeFile(t, dir, "a.go", "a\nAGENT-V2\nc\n")
	var out, errBuf bytes.Buffer
	err := runStamp(dir, log+".missing", "claude-code", &out, &errBuf)
	if err == nil {
		t.Fatalf("an unreadable --from log must be an error, got stdout %q", out.String())
	}

	data, readErr := os.ReadFile(filepath.Join(dir, ".provmark.json"))
	if readErr != nil {
		t.Fatalf("read sidecar: %v", readErr)
	}
	if !strings.Contains(string(data), `"author_kind": "agent"`) {
		t.Fatalf("the recorded agent region must survive:\n%s", data)
	}
	if review := runReviewCmd(t, dir); !strings.Contains(review, "a.go:2-2") {
		t.Fatalf("review must still list the unreviewed agent region:\n%s", review)
	}
}

func TestStamp_CorruptSidecarLeavesFileUntouched(t *testing.T) {
	// Regression (v0.5.0): a corrupt sidecar's load error was discarded and
	// provenance.Save overwrote the file with only the fresh stamps, losing every
	// prior region and Reviewed decision.
	dir := newTestRepo(t)
	writeFile(t, dir, "a.go", "a\nAGENT\nc\n")
	log := writeEvents(t, `{"file":"a.go","start_line":2,"end_line":2,"session_id":"s1"}`)
	runStampCmd(t, dir, log)
	runGit(t, dir, "add", "-A")
	runGit(t, dir, "commit", "-q", "-m", "c1")

	sidecar := filepath.Join(dir, ".provmark.json")
	for name, corrupt := range map[string]string{
		"conflict markers": "<<<<<<< HEAD\n{\"stamps\": []}\n=======\n{\"stamps\": []}\n>>>>>>> branch\n",
		"truncated json":   "{\"stamps\": [{\"region\": {\"file\": \"a.go\"",
	} {
		t.Run(name, func(t *testing.T) {
			if err := os.WriteFile(sidecar, []byte(corrupt), 0o644); err != nil {
				t.Fatalf("corrupt sidecar: %v", err)
			}
			before := sha256.Sum256([]byte(corrupt))

			writeFile(t, dir, "a.go", "a\nAGENT\nHUMAN-EDIT\n")
			var out, errBuf bytes.Buffer
			err := runStamp(dir, log, "claude-code", &out, &errBuf)
			if err == nil {
				t.Fatalf("stamp on a corrupt sidecar must fail, got stdout %q", out.String())
			}
			if !strings.Contains(err.Error(), ".provmark.json") {
				t.Fatalf("error should name the sidecar: %v", err)
			}
			after, readErr := os.ReadFile(sidecar)
			if readErr != nil {
				t.Fatalf("read sidecar: %v", readErr)
			}
			if sha256.Sum256(after) != before {
				t.Fatalf("corrupt sidecar must be left byte-identical:\nbefore:\n%s\nafter:\n%s", corrupt, after)
			}
		})
	}
}

func TestStamp_ValidSidecarStillAccumulates(t *testing.T) {
	// A valid prior sidecar keeps merging with fresh stamps after the fail-closed
	// load change: prior agent stamps retain their session and review state.
	dir := newTestRepo(t)
	writeFile(t, dir, "a.go", "a\nAGENT\nc\n")
	log1 := writeEvents(t, `{"file":"a.go","start_line":2,"end_line":2,"session_id":"s1"}`)
	runStampCmd(t, dir, log1)
	runGit(t, dir, "add", "-A")
	runGit(t, dir, "commit", "-q", "-m", "c1")

	writeFile(t, dir, "b.go", "x\nAGENT-B\n")
	log2 := writeEvents(t, `{"file":"b.go","start_line":2,"end_line":2,"session_id":"s2"}`)
	runStampCmd(t, dir, log2)

	data, err := os.ReadFile(filepath.Join(dir, ".provmark.json"))
	if err != nil {
		t.Fatalf("read sidecar: %v", err)
	}
	for _, want := range []string{`"session_id": "s1"`, `"session_id": "s2"`} {
		if !strings.Contains(string(data), want) {
			t.Fatalf("sidecar should retain %s alongside the fresh stamp:\n%s", want, data)
		}
	}
	var blameOut bytes.Buffer
	if err := runBlame(dir, "a.go", &blameOut); err != nil {
		t.Fatalf("runBlame: %v", err)
	}
	if !strings.Contains(blameOut.String(), "agent: s1 (claude-code)") {
		t.Fatalf("blame must still report the prior agent region:\n%s", blameOut.String())
	}
}

func TestStamp_SpaceAndNonASCIIPathsAttributed(t *testing.T) {
	// Regression (v0.5.0): git appends a TAB to ---/+++ headers for paths with
	// spaces and octal-quotes non-ASCII paths; trim-before-unquote left Hunk.File
	// as "foo bar.go\t" or `"b/中文.go"`, so agent events never matched and those
	// files were stamped human/reviewed with blame showing "-".
	dir := t.TempDir()
	files := []string{"a.go", "foo bar.go", "中文.go"}
	for _, name := range files {
		writeFile(t, dir, name, "l1\nl2\nl3\n")
	}
	runGit(t, dir, "init", "-q")
	runGit(t, dir, "config", "user.email", "test@example.com")
	runGit(t, dir, "config", "user.name", "Test")
	runGit(t, dir, "add", "-A")
	runGit(t, dir, "commit", "-q", "-m", "init")

	for _, name := range files {
		writeFile(t, dir, name, "l1\nAGENT\nl3\n")
	}
	log := writeEvents(t,
		`{"file":"a.go","start_line":2,"end_line":2,"session_id":"sa"}`,
		`{"file":"foo bar.go","start_line":2,"end_line":2,"session_id":"sf"}`,
		`{"file":"中文.go","start_line":2,"end_line":2,"session_id":"sz"}`,
	)
	runStampCmd(t, dir, log)

	stamps := readSidecar(t, dir)
	byFile := make(map[string]sidecarStamp, len(stamps))
	for _, s := range stamps {
		byFile[s.Region.File] = s
	}
	for file, session := range map[string]string{"a.go": "sa", "foo bar.go": "sf", "中文.go": "sz"} {
		s, ok := byFile[file]
		if !ok {
			t.Fatalf("sidecar has no stamp keyed %q: %+v", file, stamps)
		}
		if s.AuthorKind != "agent" || s.Reviewed || s.SessionID != session {
			t.Fatalf("%s stamp = %+v, want agent/unreviewed/%s", file, s, session)
		}
	}

	review := runReviewCmd(t, dir)
	if !strings.Contains(review, "foo bar.go:2-2") || !strings.Contains(review, "中文.go:2-2") {
		t.Fatalf("review must list the space and non-ASCII agent regions:\n%s", review)
	}

	for _, tc := range []struct{ file, session string }{
		{"foo bar.go", "sf"},
		{"中文.go", "sz"},
	} {
		var blameOut bytes.Buffer
		if err := runBlame(dir, tc.file, &blameOut); err != nil {
			t.Fatalf("runBlame(%q): %v", tc.file, err)
		}
		if kind := blameKindAt(t, blameOut.String(), 2); kind != "agent" {
			t.Fatalf("blame %q line 2 = %q, want agent:\n%s", tc.file, kind, blameOut.String())
		}
		if !strings.Contains(blameOut.String(), "agent: "+tc.session+" (claude-code)") {
			t.Fatalf("blame %q must show the session detail:\n%s", tc.file, blameOut.String())
		}
	}

	for _, target := range []string{"foo bar.go:2-2", "中文.go:2-2"} {
		var markOut bytes.Buffer
		if err := runMark(dir, target, &markOut); err != nil {
			t.Fatalf("runMark(%q): %v", target, err)
		}
		if !strings.Contains(markOut.String(), "marked 1") {
			t.Fatalf("runMark(%q) should report 1 marked:\n%s", target, markOut.String())
		}
	}
	review = runReviewCmd(t, dir)
	if !strings.Contains(review, "a.go:2-2") ||
		strings.Contains(review, "foo bar.go") || strings.Contains(review, "中文.go") {
		t.Fatalf("a.go control must stay unreviewed while the other files are marked:\n%s", review)
	}
}

func TestStamp_UntrackedAndStagedNonASCIIFileSameFile(t *testing.T) {
	// Regression (v0.5.0): untracked enumeration uses the raw repo-relative name
	// while `git diff` headers octal-quote non-ASCII paths. Before decoding, the
	// same 中文.go stamped once untracked and once staged produced two different
	// keys ("中文.go" and `"b/中文.go"`).
	dir := newTestRepo(t)
	writeFile(t, dir, "中文.go", "l1\nl2\nl3\n")
	log := writeEvents(t, `{"file":"中文.go","start_line":1,"end_line":3,"session_id":"s1"}`)

	runStampCmd(t, dir, log)
	runGit(t, dir, "add", "中文.go")
	runStampCmd(t, dir, log)

	stamps := readSidecar(t, dir)
	matching := 0
	for _, s := range stamps {
		if s.Region.File == "中文.go" {
			matching++
		}
		if strings.Contains(s.Region.File, "b/") || strings.Contains(s.Region.File, `"`) {
			t.Fatalf("sidecar key was not decoded to the repo-relative path: %q", s.Region.File)
		}
	}
	if matching != 1 {
		t.Fatalf("want exactly one stamp keyed %q, got %+v", "中文.go", stamps)
	}
}

func TestStamp_UnreadableReadLeavesSidecarIntact(t *testing.T) {
	// Regression (v0.5.0): a directory --from (EISDIR) or a log with an
	// over-limit line returned a plain error that stamp downgraded to a warning;
	// the fresh diff then stamped the prior agent line human/reviewed and review
	// reported clean.
	dir := newTestRepo(t)
	writeFile(t, dir, "a.go", "a\nAGENT\nc\n")
	log := writeEvents(t, `{"file":"a.go","start_line":2,"end_line":2,"session_id":"s1"}`)
	runStampCmd(t, dir, log)
	runGit(t, dir, "add", "-A")
	runGit(t, dir, "commit", "-q", "-m", "c1")

	writeFile(t, dir, "a.go", "a\nAGENT-V2\nc\n")
	sidecarPath := filepath.Join(dir, ".provmark.json")
	before, err := os.ReadFile(sidecarPath)
	if err != nil {
		t.Fatalf("read sidecar: %v", err)
	}
	beforeSum := sha256.Sum256(before)

	longLine := filepath.Join(t.TempDir(), "longline.jsonl")
	body := `{"file":"a.go","start_line":2,"end_line":2,"session_id":"s1"}` + "\n" +
		strings.Repeat("x", 5*1024*1024) + "\n"
	if err := os.WriteFile(longLine, []byte(body), 0o644); err != nil {
		t.Fatalf("write long log: %v", err)
	}

	for name, from := range map[string]string{
		"directory":       t.TempDir(),
		"over-limit line": longLine,
	} {
		t.Run(name, func(t *testing.T) {
			var out, errBuf bytes.Buffer
			err := runStamp(dir, from, "claude-code", &out, &errBuf)
			if err == nil {
				t.Fatalf("stamp --from %s must fail, got stdout %q", name, out.String())
			}
			if !strings.Contains(err.Error(), "unreadable") || !strings.Contains(err.Error(), "sidecar left untouched") {
				t.Fatalf("error should report an unreadable log and that the sidecar was untouched: %v", err)
			}
			after, readErr := os.ReadFile(sidecarPath)
			if readErr != nil {
				t.Fatalf("read sidecar: %v", readErr)
			}
			if sha256.Sum256(after) != beforeSum {
				t.Fatalf("sidecar must be left byte-identical:\nbefore:\n%s\nafter:\n%s", before, after)
			}
		})
	}
	if review := runReviewCmd(t, dir); !strings.Contains(review, "a.go:2-2") {
		t.Fatalf("review must still list the prior agent region:\n%s", review)
	}
}

func TestStamp_BOMPrefixedLogRecordsAgent(t *testing.T) {
	// Regression (v0.5.0): a UTF-8 BOM kept the first JSONL line from decoding,
	// so the log looked empty and stamp degraded to all-human — recording an
	// agent edit as reviewed human and dropping any prior agent stamp for it.
	dir := newTestRepo(t)
	writeFile(t, dir, "a.go", "a\nAGENT\nc\n")
	log := writeEventsWithBOM(t, `{"file":"a.go","start_line":2,"end_line":2,"session_id":"s1"}`)
	runStampCmd(t, dir, log)

	stamps := readSidecar(t, dir)
	if len(stamps) != 1 || stamps[0].Region.File != "a.go" ||
		stamps[0].Region.Start != 2 || stamps[0].Region.End != 2 {
		t.Fatalf("BOM log should stamp a.go:2-2, got %+v", stamps)
	}
	if stamps[0].AuthorKind != "agent" || stamps[0].Reviewed || stamps[0].SessionID != "s1" {
		t.Fatalf("BOM log stamp = %+v, want agent/unreviewed/s1", stamps[0])
	}
	if review := runReviewCmd(t, dir); !strings.Contains(review, "a.go:2-2") {
		t.Fatalf("review must list the BOM log's agent region:\n%s", review)
	}

	// A prior agent sidecar must survive a BOM-log re-stamp: the BOM log still
	// carries the agent event rather than degrading to all-human.
	runGit(t, dir, "add", "-A")
	runGit(t, dir, "commit", "-q", "-m", "c1")
	writeFile(t, dir, "a.go", "a\nAGENT-V2\nc\n")
	runStampCmd(t, dir, log)
	for _, s := range readSidecar(t, dir) {
		if s.Region.File == "a.go" && s.Region.Start == 2 && s.Region.End == 2 {
			if s.AuthorKind != "agent" || s.Reviewed || s.SessionID != "s1" {
				t.Fatalf("prior agent region was overwritten by the BOM log: %+v", s)
			}
			return
		}
	}
	t.Fatalf("a.go:2-2 missing from sidecar after BOM re-stamp: %+v", readSidecar(t, dir))
}

// buildProvmark compiles the command under test. The pre-commit hook shells out
// to the real binary, so the hook test cannot run without one.
func buildProvmark(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "provmark")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("go build provmark: %v\n%s", err, out)
	}
	return bin
}

// runHook executes the installed pre-commit hook the way git would (cwd = repo
// root) and reports its stderr plus whether it exited zero.
func runHook(t *testing.T, dir string) (stderr string, exitOK bool) {
	t.Helper()
	cmd := exec.Command("sh", filepath.Join(dir, ".git", "hooks", "pre-commit"))
	cmd.Dir = dir
	var errBuf bytes.Buffer
	cmd.Stderr = &errBuf
	err := cmd.Run() // must run before reading errBuf
	return errBuf.String(), err == nil
}

func TestInit_PreCommitHookWarnsAndNeverBlocks(t *testing.T) {
	// Regression (v0.3.0): the installed hook was a hard-coded `exit 0` stub, so
	// committing unreviewed agent code printed nothing even though the plan's m2
	// milestone promises a commit-time warning. The hook must name the unreviewed
	// regions on stderr and still never block the commit.
	dir := newTestRepo(t)
	var initOut bytes.Buffer
	if err := runInit(dir, buildProvmark(t), &initOut); err != nil {
		t.Fatalf("runInit: %v", err)
	}
	if strings.Contains(initOut.String(), "m2 scope") {
		t.Fatalf("init must not claim the warning is still m2 scope:\n%s", initOut.String())
	}

	// Clean tree: the hook must stay silent so it does not spam every commit.
	if stderr, ok := runHook(t, dir); !ok || strings.TrimSpace(stderr) != "" {
		t.Fatalf("hook must be silent and non-blocking on a clean tree: exitOK=%v stderr=%q", ok, stderr)
	}

	writeFile(t, dir, "a.go", "a\nAGENT\nc\n")
	log := writeEvents(t, `{"file":"a.go","start_line":2,"end_line":2,"session_id":"s1"}`)
	runStampCmd(t, dir, log)

	stderr, ok := runHook(t, dir)
	if !ok {
		t.Fatalf("hook must never block a commit, but it exited non-zero")
	}
	if !strings.Contains(stderr, "a.go:2-2") {
		t.Fatalf("hook must warn with the unreviewed agent region:\n%s", stderr)
	}
}

// runHookAt executes a hook script at hookPath with dir as its working tree.
func runHookAt(t *testing.T, hookPath, dir string) (stderr string, exitOK bool) {
	t.Helper()
	cmd := exec.Command("sh", hookPath)
	cmd.Dir = dir
	var errBuf bytes.Buffer
	cmd.Stderr = &errBuf
	err := cmd.Run() // must run before reading errBuf
	return errBuf.String(), err == nil
}

func TestInit_WorktreeInstallsHookInCommonGitDir(t *testing.T) {
	// Regression (v0.5.0): in a linked worktree .git is a file; the old resolver
	// kept the leading space and trailing newline from "gitdir: <path>" and
	// wrote into a per-worktree path git never runs, while init reported success.
	// Git executes hooks from the common git directory, so init must resolve
	// that path and the commit-time warning must actually fire in the worktree.
	dir := newTestRepo(t)
	wt := filepath.Join(t.TempDir(), "wt")
	runGit(t, dir, "worktree", "add", "-q", "-b", "wt", wt)

	bin := buildProvmark(t)
	var initOut bytes.Buffer
	if err := runInit(wt, bin, &initOut); err != nil {
		t.Fatalf("runInit in worktree: %v", err)
	}

	commonHook := filepath.Join(dir, ".git", "hooks", "pre-commit")
	info, err := os.Stat(commonHook)
	if err != nil {
		t.Fatalf("common pre-commit hook not installed at %s: %v", commonHook, err)
	}
	if info.Mode()&0o111 == 0 {
		t.Fatalf("installed hook %s is not executable (mode %v)", commonHook, info.Mode())
	}
	resolvedHook, err := filepath.EvalSymlinks(commonHook)
	if err != nil {
		t.Fatalf("resolve hook path: %v", err)
	}
	if !strings.Contains(initOut.String(), resolvedHook) && !strings.Contains(initOut.String(), commonHook) {
		t.Fatalf("init should print the resolved common hook path %s:\n%s", resolvedHook, initOut.String())
	}

	// The old resolver created a stray directory tree under the worktree.
	var stray []string
	if err := filepath.WalkDir(wt, func(path string, d os.DirEntry, err error) error {
		if err == nil && path != wt && d.IsDir() {
			stray = append(stray, path)
		}
		return nil
	}); err != nil {
		t.Fatalf("walk worktree: %v", err)
	}
	if len(stray) > 0 {
		t.Fatalf("worktree has stray directories: %v", stray)
	}

	writeFile(t, wt, "a.go", "a\nAGENT\nc\n")
	log := writeEvents(t, `{"file":"a.go","start_line":2,"end_line":2,"session_id":"s1"}`)
	runStampCmd(t, wt, log)
	runGit(t, wt, "add", "-A")

	commit := exec.Command("git", "-C", wt, "commit", "-m", "c1")
	var commitOut, commitErr bytes.Buffer
	commit.Stdout = &commitOut
	commit.Stderr = &commitErr
	if err := commit.Run(); err != nil {
		t.Fatalf("git commit in worktree: %v\nstdout: %s\nstderr: %s", err, commitOut.String(), commitErr.String())
	}
	if !strings.Contains(commitErr.String(), "a.go:2-2") || !strings.Contains(commitErr.String(), "review --mark") {
		t.Fatalf("worktree commit hook must warn with the region and the review --mark hint:\n%s", commitErr.String())
	}
}

func TestReview_QuietSuppressesCleanMessage(t *testing.T) {
	// The pre-commit hook uses --quiet so a clean tree prints nothing.
	dir := newTestRepo(t)
	var out bytes.Buffer
	if err := runReview(dir, true, &out); err != nil {
		t.Fatalf("runReview: %v", err)
	}
	if out.Len() != 0 {
		t.Fatalf("quiet review on a clean tree must print nothing, got %q", out.String())
	}
}

func TestStamp_SidecarNotStampedAsEdit(t *testing.T) {
	// The sidecar itself is untracked after the first stamp; a re-stamp must
	// not record .provmark.json as an edited region.
	dir := newTestRepo(t)
	writeFile(t, dir, "a.go", "a\nAGENT\nc\n")
	log := writeEvents(t, `{"file":"a.go","start_line":2,"end_line":2,"session_id":"s1"}`)
	runStampCmd(t, dir, log)
	runStampCmd(t, dir, log)

	data, err := os.ReadFile(filepath.Join(dir, ".provmark.json"))
	if err != nil {
		t.Fatalf("read sidecar: %v", err)
	}
	if strings.Contains(string(data), `"file": ".provmark.json"`) {
		t.Fatalf("sidecar must not record itself as an edit:\n%s", data)
	}
}
