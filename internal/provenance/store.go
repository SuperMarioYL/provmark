package provenance

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/SuperMarioYL/provmark/internal/git"
)

// Load reads the `.provmark.json` sidecar from dir. A missing sidecar is the
// normal pre-stamp state and returns an empty map (no error) so callers like
// the review-gate can treat "not yet stamped" as "nothing to review".
func Load(dir string) (*ProvenanceMap, error) {
	path := filepath.Join(dir, SidecarName)
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return &ProvenanceMap{}, nil
		}
		return nil, fmt.Errorf("provenance: read sidecar %q: %w", path, err)
	}
	var pm ProvenanceMap
	if err := json.Unmarshal(data, &pm); err != nil {
		return nil, fmt.Errorf("provenance: parse sidecar %q: %w", path, err)
	}
	return &pm, nil
}

// Save writes the provenance map to dir/.provmark.json with 2-space indent so
// the committed sidecar diffs cleanly. Save is a plain writer: it does not
// merge prior state, because merging would clobber an in-memory Reviewed flag
// a caller just set (the mark-reviewed path). Re-stamp review preservation is
// the stamp command's job — call MergeReviewState against the prior sidecar
// before Save when regenerating stamps.
func Save(dir string, pm *ProvenanceMap) error {
	if pm == nil {
		return fmt.Errorf("provenance: cannot save nil map")
	}
	path := filepath.Join(dir, SidecarName)
	data, err := json.MarshalIndent(pm, "", "  ")
	if err != nil {
		return fmt.Errorf("provenance: marshal sidecar: %w", err)
	}
	data = append(data, '\n')
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return fmt.Errorf("provenance: write sidecar %q: %w", path, err)
	}
	return nil
}

// MergeReviewState copies Reviewed and StampedAt from prev onto any stamp in
// next whose region and author-kind match, so re-stamping after a partial edit
// preserves prior review decisions for unchanged regions. next is mutated in
// place. This is the re-stamp path only; the mark-reviewed path mutates then
// Saves directly, never through here.
func MergeReviewState(prev, next *ProvenanceMap) {
	if prev == nil || next == nil || len(prev.Stamps) == 0 {
		return
	}
	prevByRegion := make(map[string]Stamp, len(prev.Stamps))
	for _, s := range prev.Stamps {
		prevByRegion[stampKey(s)] = s
	}
	for i, s := range next.Stamps {
		if old, ok := prevByRegion[stampKey(s)]; ok {
			next.Stamps[i].Reviewed = old.Reviewed
			next.Stamps[i].StampedAt = old.StampedAt
		}
	}
}

// Accumulate merges a freshly-built map over the prior sidecar state: the
// fresh stamps (review state already carried by MergeReviewState) come first,
// then every prior stamp the fresh diff did not re-stamp is retained with its
// history. Retention is what makes the sidecar a durable provenance record —
// without it each re-stamp silently discards the regions earlier stamps
// recorded, and provmark blame regresses to unknown on committed agent lines.
//
// A retained prior stamp is translated from the old (HEAD) coordinates into
// the new working-tree coordinates through the fresh diff's old-to-new line
// offsets (when a Remap is supplied), then trimmed to the lines no fresh stamp
// of the same file covers, and dropped entirely when that leaves nothing. Both
// steps are needed for blame (which takes the first covering stamp) and review
// (which iterates every stamp) to agree: after insertions above a committed
// region, keeping the old coordinates misattributed human lines as agent, and a
// partially re-stamped region stayed whole in the sidecar.
func Accumulate(prev, fresh *ProvenanceMap, remaps ...Remap) *ProvenanceMap {
	if fresh == nil {
		return prev
	}
	if prev == nil {
		return fresh
	}
	var remap Remap
	if len(remaps) > 0 {
		remap = remaps[0]
	}
	hunksByFile := make(map[string][]git.Hunk, len(remap.Hunks))
	for _, h := range remap.Hunks {
		hunksByFile[h.File] = append(hunksByFile[h.File], h)
	}
	freshByFile := make(map[string][]Region, len(fresh.Stamps))
	for _, s := range fresh.Stamps {
		freshByFile[s.Region.File] = append(freshByFile[s.Region.File], s.Region)
	}
	out := &ProvenanceMap{CommitSHA: fresh.CommitSHA, Stamps: fresh.Stamps}
	for _, s := range prev.Stamps {
		region := s.Region
		if hunks := hunksByFile[region.File]; len(hunks) > 0 {
			lineCount := -1
			if n, ok := remap.LineCounts[region.File]; ok {
				lineCount = n
			}
			translated, keep := translateRegion(region, hunks, lineCount)
			if !keep {
				continue
			}
			region = translated
		}
		for _, r := range subtractRegions(region, freshByFile[region.File]) {
			retained := s
			retained.Region = r
			out.Stamps = append(out.Stamps, retained)
		}
	}
	return out
}

// subtractRegions returns the sub-ranges of r that none of covered intersects.
// The result is empty when covered fully contains r, and keeps r's file so a
// trimmed stamp stays keyed to the file it describes.
func subtractRegions(r Region, covered []Region) []Region {
	out := []Region{r}
	for _, c := range covered {
		var next []Region
		for _, cur := range out {
			if c.Start > cur.End || c.End < cur.Start { // disjoint
				next = append(next, cur)
				continue
			}
			if cur.Start < c.Start {
				next = append(next, Region{File: cur.File, Start: cur.Start, End: c.Start - 1})
			}
			if c.End < cur.End {
				next = append(next, Region{File: cur.File, Start: c.End + 1, End: cur.End})
			}
		}
		out = next
	}
	return out
}

// stampKey is the stable identity of a stamp across re-stamps: a region plus
// its author-kind. The same physical lines stamped the same way keep their
// review history.
func stampKey(s Stamp) string {
	return s.AuthorKind + "|" + s.Region.File + "|" +
		itoa(s.Region.Start) + ":" + itoa(s.Region.End)
}

// itoa is a stdlib-free int->string for the hot stamp-key path.
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
