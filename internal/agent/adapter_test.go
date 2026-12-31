package agent

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// writeLog writes the given lines as a JSONL session log in a temp file.
func writeLog(t *testing.T, name string, lines ...string) string {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatalf("write log: %v", err)
	}
	return p
}

func TestJSONLAdapter_Parse(t *testing.T) {
	log := writeLog(t, "sess.jsonl",
		`{"file":"main.go","start_line":4,"end_line":6,"session_id":"s1"}`,
		`{"file":"util.go","start_line":1,"end_line":3,"session_id":"s1"}`,
	)
	a := jsonlAdapter{vendor: "claude-code"}
	events, err := a.Parse(log)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(events) != 2 {
		t.Fatalf("expected 2 events, got %d", len(events))
	}
	if events[0].File != "main.go" || events[0].StartLine != 4 || events[0].EndLine != 6 {
		t.Fatalf("event 0 wrong: %+v", events[0])
	}
	if events[0].Vendor != "claude-code" {
		t.Fatalf("vendor should default to adapter tag, got %q", events[0].Vendor)
	}
}

func TestJSONLAdapter_ParseSkipsUnrecognised(t *testing.T) {
	// A foreign log line (e.g. a richer transcript message) is skipped, not fatal.
	log := writeLog(t, "sess.jsonl",
		`{"type":"message","text":"thinking"}`,
		`{"file":"a.go","start_line":1,"end_line":2}`,
	)
	a := jsonlAdapter{vendor: "deepseek-coder"}
	events, err := a.Parse(log)
	if err != nil {
		t.Fatalf("Parse should still return recoverable events: %v", err)
	}
	if len(events) != 1 || events[0].File != "a.go" {
		t.Fatalf("expected 1 recovered event, got %+v", events)
	}
}

func TestJSONLAdapter_EmptyLogDegrades(t *testing.T) {
	// schema_unverified: a log with no parseable events yields an error callers
	// treat as "no agent events → all-human", never a panic.
	log := writeLog(t, "sess.jsonl", `{"unrelated":true}`)
	a := jsonlAdapter{vendor: "claude-code"}
	events, err := a.Parse(log)
	if err == nil {
		t.Fatalf("expected a degrade error for an empty event stream")
	}
	if events != nil {
		t.Fatalf("expected nil events on degrade, got %+v", events)
	}
	if !strings.Contains(err.Error(), "human") {
		t.Fatalf("error should explain the all-human fallback, got: %v", err)
	}
}

func TestJSONLAdapter_MissingFile(t *testing.T) {
	a := jsonlAdapter{vendor: "claude-code"}
	if _, err := a.Parse(filepath.Join(t.TempDir(), "nope.jsonl")); err == nil {
		t.Fatalf("expected error for missing log")
	}
	if _, err := a.Parse(""); err == nil {
		t.Fatalf("expected error for empty path")
	}
}

func TestParse_MissingLogIsUnreadable(t *testing.T) {
	// Regression (v0.4.0): an unreadable --from path used to be indistinguishable
	// from a log that carried no events, so stamping degraded to all-human and
	// rewrote recorded agent regions as reviewed human. Callers must be able to
	// tell the two apart.
	a := jsonlAdapter{vendor: "claude-code"}
	_, err := a.Parse(filepath.Join(t.TempDir(), "nope.jsonl"))
	if !errors.Is(err, ErrLogUnreadable) {
		t.Fatalf("missing log should wrap ErrLogUnreadable, got %v", err)
	}

	// A readable log with no recognised events is the documented degrade, not an
	// unreadable path.
	empty := writeLog(t, "sess.jsonl", `{"unrelated":true}`)
	if _, err := a.Parse(empty); errors.Is(err, ErrLogUnreadable) {
		t.Fatalf("an empty-but-readable log must not be ErrLogUnreadable: %v", err)
	}
}

func TestParse_DirectoryAndScannerErrorAreUnreadable(t *testing.T) {
	// Regression (v0.5.0): a directory passed to --from (EISDIR) and a log with
	// an over-limit line (bufio.ErrTooLong) used to return plain errors, so stamp
	// warned and continued with zero or partial events — rewriting recorded
	// agent regions as reviewed human. Both are incomplete reads of an unreadable
	// log and must wrap ErrLogUnreadable.
	a := jsonlAdapter{vendor: "claude-code"}
	if _, err := a.Parse(t.TempDir()); !errors.Is(err, ErrLogUnreadable) {
		t.Fatalf("directory --from should wrap ErrLogUnreadable, got %v", err)
	}

	overLimit := writeLog(t, "longline.jsonl",
		`{"file":"a.go","start_line":1,"end_line":2,"session_id":"s1"}`,
		strings.Repeat("x", 5*1024*1024),
	)
	if _, err := a.Parse(overLimit); !errors.Is(err, ErrLogUnreadable) {
		t.Fatalf("over-limit line should wrap ErrLogUnreadable, got %v", err)
	}

	// A fully read log with only unrecognised lines is the documented degrade,
	// not an unreadable log.
	unrecognised := writeLog(t, "sess.jsonl", `{"unrelated":true}`)
	if _, err := a.Parse(unrecognised); errors.Is(err, ErrLogUnreadable) {
		t.Fatalf("a readable log with no recognised events must not be ErrLogUnreadable: %v", err)
	}
}

func TestParse_BOMPrefixedLogMatchesPlain(t *testing.T) {
	// Regression (v0.5.0): U+FEFF is not Unicode whitespace, so a leading UTF-8
	// BOM stayed on the first line, json.Unmarshal rejected it, and a one-event
	// log degraded to all-human — stamping agent edits as reviewed human.
	lines := []string{
		`{"file":"main.go","start_line":4,"end_line":6,"session_id":"s1"}`,
		`{"file":"util.go","start_line":1,"end_line":3,"session_id":"s1"}`,
	}
	plain := writeLog(t, "plain.jsonl", lines...)
	bomPath := filepath.Join(t.TempDir(), "bom.jsonl")
	if err := os.WriteFile(bomPath, []byte("\xef\xbb\xbf"+strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatalf("write BOM log: %v", err)
	}

	a := jsonlAdapter{vendor: "claude-code"}
	plainEvents, err := a.Parse(plain)
	if err != nil {
		t.Fatalf("Parse plain: %v", err)
	}
	bomEvents, err := a.Parse(bomPath)
	if err != nil {
		t.Fatalf("Parse BOM: %v", err)
	}
	if !reflect.DeepEqual(plainEvents, bomEvents) {
		t.Fatalf("BOM log events = %+v, want %+v", bomEvents, plainEvents)
	}
	first := bomEvents[0]
	if first.File != "main.go" || first.StartLine != 4 || first.EndLine != 6 ||
		first.SessionID != "s1" || first.Vendor != "claude-code" {
		t.Fatalf("first BOM event wrong: %+v", first)
	}
}

func TestRegistry_GetDefaultsAndUnknown(t *testing.T) {
	r := NewRegistry()
	a, ok := r.Get("")
	if !ok || a.Name() != "claude-code" {
		t.Fatalf("empty name should default to claude-code, got %v/%v", a, ok)
	}
	if _, ok := r.Get("totally-made-up"); ok {
		t.Fatalf("unknown vendor should return ok=false")
	}
	if len(r.Names()) < 2 {
		t.Fatalf("expected at least 2 registered adapters, got %v", r.Names())
	}
}
