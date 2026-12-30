package cli

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/seyhachhorn-dev/rewind/internal/storage/metadata"
)

// findSnapshot resolves a snapshot reference. When nothing matches, the
// error suggests similarly named snapshots, so a typo like "bassic" for
// "basic" points at the right name. The error still satisfies
// errors.Is(err, metadata.ErrNotFound).
func (e *env) findSnapshot(ctx context.Context, ref string) (metadata.Snapshot, error) {
	snap, err := e.db.FindSnapshot(ctx, e.ws.ID, ref)
	if err == nil || !errors.Is(err, metadata.ErrNotFound) {
		return snap, err
	}
	all, listErr := e.db.ListSnapshots(ctx, e.ws.ID)
	if listErr != nil || len(all) == 0 {
		return snap, fmt.Errorf("snapshot %q: %w (this workspace has no snapshots)", ref, metadata.ErrNotFound)
	}
	msg := fmt.Sprintf("snapshot %q: %v", ref, metadata.ErrNotFound)
	if s := suggestSnapshots(ref, all); len(s) > 0 {
		var quoted []string
		for _, c := range s {
			quoted = append(quoted, fmt.Sprintf("%q (%s)", c.Name, c.ShortID()))
		}
		msg += "\n\nDid you mean " + strings.Join(quoted, " or ") + "?"
	}
	msg += "\nRun 'rewind list' to see all snapshots."
	return snap, &notFoundError{msg: msg}
}

type notFoundError struct{ msg string }

func (e *notFoundError) Error() string { return e.msg }
func (e *notFoundError) Unwrap() error { return metadata.ErrNotFound }

// suggestSnapshots returns up to two snapshots whose names are close to
// ref: within an edit distance of about a third of the name's length, or
// containing ref as a substring.
func suggestSnapshots(ref string, snaps []metadata.Snapshot) []metadata.Snapshot {
	type cand struct {
		s    metadata.Snapshot
		dist int
	}
	lref := strings.ToLower(ref)
	var cands []cand
	for _, s := range snaps {
		name := strings.ToLower(s.Name)
		d := levenshtein(lref, name)
		limit := max(2, len(name)/3)
		if d <= limit || (len(lref) >= 3 && strings.Contains(name, lref)) {
			cands = append(cands, cand{s, d})
		}
	}
	slices.SortStableFunc(cands, func(a, b cand) int { return a.dist - b.dist })
	var out []metadata.Snapshot
	for i := 0; i < len(cands) && i < 2; i++ {
		out = append(out, cands[i].s)
	}
	return out
}

// levenshtein is the classic edit distance (insertions, deletions,
// substitutions), computed with two rolling rows.
func levenshtein(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	prev := make([]int, len(rb)+1)
	cur := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		cur[0] = i
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev, cur = cur, prev
	}
	return prev[len(rb)]
}
