package repoworkspace

import (
	"context"
	"errors"
	"strings"
	"unicode/utf8"
)

// Candidate size limits shared by implement and review (F26): without
// manifest limits, both stages apply the same caps. The byte measures
// still differ (implement counts new blob sizes, review counts
// before+after contents), so a modify/delete-heavy candidate near the
// cap can still die at review; unifying the measure is F26 O-part work.
// A manifest may lower the caps, never raise them, until chunked review
// exists.
const (
	MaxCandidatePaths = 64
	MaxCandidateBytes = 512 * 1024
)

// MaxReviewBytes is the review projection byte limit: MaxCandidateBytes.
const MaxReviewBytes = MaxCandidateBytes

// MaxExportPaths is the per-file API export path limit. Together with
// MaxContextBytes (256 KiB) it decides whether a candidate is Oversized
// and needs the push publication route. It is a different, smaller limit
// than the candidate limits above; do not merge them.
const MaxExportPaths = 64

type ReviewFile struct {
	Mode    string `json:"mode"`
	Content string `json:"content"`
}
type FileChange struct {
	Path   string      `json:"path"`
	Before *ReviewFile `json:"before"`
	After  *ReviewFile `json:"after"`
}

// ReviewCandidate projects complete immutable blobs up to MaxCandidatePaths
// files and MaxCandidateBytes.
func ReviewCandidate(ctx context.Context, dir string, c Candidate) ([]FileChange, error) {
	return ReviewCandidateBounded(ctx, dir, c, MaxCandidatePaths, MaxCandidateBytes)
}

// ReviewCandidateBounded projects complete immutable blobs within manifest/operator path and byte limits.
func ReviewCandidateBounded(ctx context.Context, dir string, c Candidate, maxPaths, maxBytes int) ([]FileChange, error) {
	if maxPaths <= 0 {
		maxPaths = MaxCandidatePaths
	}
	if maxBytes <= 0 {
		maxBytes = MaxCandidateBytes
	}
	if err := VerifyCandidate(ctx, dir, c); err != nil {
		return nil, err
	}
	if len(c.ChangedPaths) < 1 || len(c.ChangedPaths) > maxPaths {
		return nil, errors.New("review path limit exceeded")
	}
	total := 0
	changes := make([]FileChange, 0, len(c.ChangedPaths))
	for _, p := range c.ChangedPaths {
		before, err := reviewBlobBounded(ctx, dir, c.BaseSHA, p, &total, maxBytes)
		if err != nil {
			return nil, err
		}
		after, err := reviewBlobBounded(ctx, dir, c.CandidateSHA, p, &total, maxBytes)
		if err != nil {
			return nil, err
		}
		if before == nil && after == nil {
			return nil, errors.New("changed path has no source or candidate blob")
		}
		changes = append(changes, FileChange{Path: p, Before: before, After: after})
	}
	if err := VerifyCandidate(ctx, dir, c); err != nil {
		return nil, err
	}
	return changes, nil
}
func reviewBlob(ctx context.Context, dir, commit, p string, total *int) (*ReviewFile, error) {
	return reviewBlobBounded(ctx, dir, commit, p, total, MaxReviewBytes)
}
func reviewBlobBounded(ctx context.Context, dir, commit, p string, total *int, maxBytes int) (*ReviewFile, error) {
	if !candidatePath(p) || !FullCommit(commit) {
		return nil, errors.New("invalid review blob identity")
	}
	raw, err := git(ctx, dir, "ls-tree", "-z", commit, "--", p)
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return nil, nil
	}
	header, name, ok := strings.Cut(strings.TrimSuffix(string(raw), "\x00"), "\t")
	fields := strings.Fields(header)
	if !ok || name != p || len(fields) != 3 || fields[1] != "blob" || (fields[0] != "100644" && fields[0] != "100755") {
		return nil, errors.New("review supports regular file blobs only")
	}
	out := &boundedBuffer{limit: maxBytes - *total}
	if err := gitStream(ctx, dir, out, "cat-file", "blob", fields[2]); err != nil {
		return nil, err
	}
	if out.overflow {
		return nil, errors.New("complete review projection exceeds byte cap; narrow the work")
	}
	if !utf8.Valid(out.Bytes()) || strings.ContainsRune(out.String(), 0) {
		return nil, errors.New("review requires complete UTF-8 text")
	}
	*total += out.Len()
	return &ReviewFile{Mode: fields[0], Content: out.String()}, nil
}
