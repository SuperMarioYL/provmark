// Package provenance owns the edit-level authorship provenance map — the
// core primitive provmark introduces. git attributes at commit granularity
// (the committer); provenance attributes at edit granularity *within* a
// commit, persisted as a committed `.provmark.json` sidecar so the durable git
// record carries it.
package provenance

import (
	"path/filepath"
	"strings"
	"time"

	"github.com/SuperMarioYL/provmark/internal/agent"
	"github.com/SuperMarioYL/provmark/internal/git"
)

// Region is a line range in a file's working-tree version: Start and End are
// 1-based, End inclusive. It is the shared coordinate space across git.Hunk
// and agent.EditEvent, so correlation is plain line overlap.
type Region struct {
	File  string `json:"file"`
	Start int    `json:"start"`
	End   int    `json:"end"`
}

// NormalizeFile maps a user-supplied path onto the coordinate space
// Region.File uses: repository-root-relative with forward slashes, which is the
// form git reports and stamps are written in. "./a.go", "a/../a.go" and an
// absolute path inside root all name the same file as "a.go" and must resolve
// to the same stamp lookup; a path outside root is returned cleaned but
// otherwise unchanged. root is the same directory the sidecar is read from.
func NormalizeFile(root, file string) string {
	if file == "" {
		return ""
	}
	if filepath.IsAbs(file) {
		if rel, err := filepath.Rel(root, file); err == nil && !strings.HasPrefix(rel, "..") {
			file = rel
		}
	}
	return filepath.ToSlash(filepath.Clean(file))
}

// Stamp is one hunk's authorship record: who/what authored the region, which
// agent session it came from, and whether a human has reviewed it. AuthorKind
// is "human" or "agent" — the field git's data model lacks.
type Stamp struct {
	Region      Region    `json:"region"`
	AuthorKind  string    `json:"author_kind"` // "human" | "agent"
	SessionID   string    `json:"session_id,omitempty"`
	AgentVendor string    `json:"agent_vendor,omitempty"`
	Reviewed    bool      `json:"reviewed"`
	StampedAt   time.Time `json:"stamped_at"`
}

// ProvenanceMap is the committed sidecar: every changed hunk in the working
// tree, stamped with its author-kind. CommitSHA is the diff base (HEAD at
// stamp time), recorded so a reader knows what the stamps were diffed against.
type ProvenanceMap struct {
	CommitSHA string  `json:"commit_sha"`
	Stamps    []Stamp `json:"stamps"`
}

const (
	// SidecarName is the committed JSON file that carries the provenance map.
	SidecarName = ".provmark.json"
	AuthorHuman = "human"
	AuthorAgent = "agent"
)

// Remap supplies Accumulate with the fresh diff's coordinate shift so retained
// prior regions follow the lines they were stamped on. Hunks carries the fresh
// hunks (whose old-side ranges give each file's old-to-new line offset);
// LineCounts maps a file to its working-tree line count so regions translated
// past EOF are dropped. A file absent from LineCounts is not EOF-checked.
type Remap struct {
	Hunks      []git.Hunk
	LineCounts map[string]int
}

// translateRegion maps a prior region from the old (HEAD) line coordinates
// into the new working-tree coordinates using the file's fresh hunks. Each
// hunk shifts lines after its old-side range by its net line delta (new count
// minus old count); a pure insertion's OldStart names the line it follows, so
// a top insertion (OldStart 0, OldCount 0) shifts every old line. ok is false
// when the region has no lines left in the new file: a region starting past
// lineCount is dropped and one ending past it is clipped to EOF. A negative
// lineCount means the new file's length is unknown.
func translateRegion(r Region, hunks []git.Hunk, lineCount int) (Region, bool) {
	startOffset, endOffset := 0, 0
	for _, h := range hunks {
		oldEnd := h.OldStart
		if h.OldCount > 0 {
			oldEnd = h.OldStart + h.OldCount - 1
		}
		delta := (h.EndLine - h.StartLine + 1) - h.OldCount
		if r.Start > oldEnd {
			startOffset += delta
		}
		if r.End > oldEnd {
			endOffset += delta
		}
	}
	start := r.Start + startOffset
	end := r.End + endOffset
	if lineCount >= 0 {
		if start > lineCount {
			return Region{}, false
		}
		if end > lineCount {
			end = lineCount
		}
	}
	if start < 1 || end < start {
		return Region{}, false
	}
	return Region{File: r.File, Start: start, End: end}, true
}

// Build correlates the diff hunks against the agent edit-events and produces a
// provenance map: each hunk becomes a Stamp, marked "agent" when an agent
// edit-event overlaps it, otherwise "human". This is the edit-level split
// git blame cannot make — the whole point of provmark.
func Build(commitSHA string, hunks []git.Hunk, events []agent.EditEvent) *ProvenanceMap {
	stamps := Correlate(hunks, events)
	return &ProvenanceMap{CommitSHA: commitSHA, Stamps: stamps}
}
