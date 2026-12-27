package repoworkspace

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"unicode/utf8"
)

// Candidate size limits shared by implement and review (F26): both
// stages apply the same caps and the same measure, review bytes
// (contents before plus after, PlanReview). A manifest may lower the
// caps, never raise them, until chunked review exists (F26-O2).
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

// ReviewChunkTargetBytes is the packing target of one review chunk
// (F26 part O). A file above it gets a chunk of its own; a file above
// MaxCandidateBytes before plus after is refused.
const ReviewChunkTargetBytes = 256 * 1024

// MaxReviewChunks bounds the chunk count PlanReview may compute.
const MaxReviewChunks = 15

// MaxChunkedReviewBytes is the ceiling of max_diff_bytes: above
// MaxCandidateBytes a candidate is reviewed in chunks (F26-O2), and no
// manifest may raise the byte cap past this.
const MaxChunkedReviewBytes = 2 * 1024 * 1024

type ReviewFile struct {
	Mode    string `json:"mode"`
	Content string `json:"content"`
}
type FileChange struct {
	Path   string      `json:"path"`
	Before *ReviewFile `json:"before"`
	After  *ReviewFile `json:"after"`
}

// ReviewBlobInfo is one side of a changed path in the chunk manifest.
type ReviewBlobInfo struct {
	Mode   string `json:"mode"`
	Bytes  int    `json:"bytes"`
	SHA256 string `json:"sha256"`
}

// ReviewInventoryEntry names one changed path and both its sides;
// a nil side is absent.
type ReviewInventoryEntry struct {
	Path   string          `json:"path"`
	Before *ReviewBlobInfo `json:"before"`
	After  *ReviewBlobInfo `json:"after"`
}

// ReviewChunk is one deterministic group of whole changed files.
type ReviewChunk struct {
	Index  int      `json:"index"`
	Paths  []string `json:"paths"`
	Bytes  int      `json:"bytes"`
	SHA256 string   `json:"sha256"`
}

// ReviewManifest binds the inventory and chunks to the candidate.
type ReviewManifest struct {
	CandidateSHA string                 `json:"candidate_sha"`
	TreeSHA      string                 `json:"tree_sha"`
	DiffHash     string                 `json:"diff_hash"`
	Inventory    []ReviewInventoryEntry `json:"inventory"`
	Chunks       []ReviewChunk          `json:"chunks"`
}

// ReviewPlan is the one review projection: complete changes, the
// review-byte total and the chunk manifest.
type ReviewPlan struct {
	Changes    []FileChange
	TotalBytes int
	Manifest   ReviewManifest
}

// PlanReview verifies the candidate, reads every changed blob on both
// sides and returns the inventory, the review-byte total (before plus
// after contents) and deterministic chunks: paths in byte order,
// packed greedily to ReviewChunkTargetBytes, a file never split.
// Implement, code review and publication all call it, so a candidate
// review could not project is refused before a review is paid for.
func PlanReview(ctx context.Context, dir string, c Candidate, maxPaths, maxBytes int) (ReviewPlan, error) {
	if maxPaths <= 0 {
		maxPaths = MaxCandidatePaths
	}
	if maxBytes <= 0 {
		maxBytes = MaxCandidateBytes
	}
	if err := VerifyCandidate(ctx, dir, c); err != nil {
		return ReviewPlan{}, err
	}
	if len(c.ChangedPaths) < 1 || len(c.ChangedPaths) > maxPaths {
		return ReviewPlan{}, errors.New("review path limit exceeded")
	}
	changes := make([]FileChange, 0, len(c.ChangedPaths))
	byPath := make(map[string]FileChange, len(c.ChangedPaths))
	fileBytes := make(map[string]int, len(c.ChangedPaths))
	inventory := make(map[string]ReviewInventoryEntry, len(c.ChangedPaths))
	total := 0
	for _, p := range c.ChangedPaths {
		fileTotal := 0
		before, err := reviewBlobBounded(ctx, dir, c.BaseSHA, p, &fileTotal, MaxCandidateBytes)
		if err != nil {
			return ReviewPlan{}, err
		}
		after, err := reviewBlobBounded(ctx, dir, c.CandidateSHA, p, &fileTotal, MaxCandidateBytes)
		if err != nil {
			return ReviewPlan{}, err
		}
		if before == nil && after == nil {
			return ReviewPlan{}, errors.New("changed path has no source or candidate blob")
		}
		total += fileTotal
		if total > maxBytes {
			return ReviewPlan{}, errors.New("complete review projection exceeds byte cap; narrow the work")
		}
		change := FileChange{Path: p, Before: before, After: after}
		changes = append(changes, change)
		byPath[p] = change
		fileBytes[p] = fileTotal
		inventory[p] = ReviewInventoryEntry{Path: p, Before: blobInfo(before), After: blobInfo(after)}
	}
	if err := VerifyCandidate(ctx, dir, c); err != nil {
		return ReviewPlan{}, err
	}
	sorted := append([]string(nil), c.ChangedPaths...)
	sort.Strings(sorted)
	manifest := ReviewManifest{CandidateSHA: c.CandidateSHA, TreeSHA: c.TreeSHA, DiffHash: c.DiffHash}
	for _, p := range sorted {
		manifest.Inventory = append(manifest.Inventory, inventory[p])
	}
	var chunk *ReviewChunk
	var chunkChanges []FileChange
	flush := func() error {
		if chunk == nil {
			return nil
		}
		raw, err := json.Marshal(chunkChanges)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(raw)
		chunk.SHA256 = hex.EncodeToString(sum[:])
		manifest.Chunks = append(manifest.Chunks, *chunk)
		chunk = nil
		chunkChanges = nil
		return nil
	}
	for _, p := range sorted {
		if chunk != nil && chunk.Bytes+fileBytes[p] > ReviewChunkTargetBytes {
			if err := flush(); err != nil {
				return ReviewPlan{}, err
			}
		}
		if chunk == nil {
			chunk = &ReviewChunk{Index: len(manifest.Chunks)}
		}
		chunk.Paths = append(chunk.Paths, p)
		chunk.Bytes += fileBytes[p]
		chunkChanges = append(chunkChanges, byPath[p])
	}
	if err := flush(); err != nil {
		return ReviewPlan{}, err
	}
	if len(manifest.Chunks) > MaxReviewChunks {
		return ReviewPlan{}, errors.New("review chunk limit exceeded")
	}
	return ReviewPlan{Changes: changes, TotalBytes: total, Manifest: manifest}, nil
}

func blobInfo(f *ReviewFile) *ReviewBlobInfo {
	if f == nil {
		return nil
	}
	sum := sha256.Sum256([]byte(f.Content))
	return &ReviewBlobInfo{Mode: f.Mode, Bytes: len(f.Content), SHA256: hex.EncodeToString(sum[:])}
}

// ReviewCandidate projects complete immutable blobs up to MaxCandidatePaths
// files and MaxCandidateBytes.
func ReviewCandidate(ctx context.Context, dir string, c Candidate) ([]FileChange, error) {
	return ReviewCandidateBounded(ctx, dir, c, MaxCandidatePaths, MaxCandidateBytes)
}

// ReviewCandidateBounded projects complete immutable blobs within manifest/operator path and byte limits.
func ReviewCandidateBounded(ctx context.Context, dir string, c Candidate, maxPaths, maxBytes int) ([]FileChange, error) {
	plan, err := PlanReview(ctx, dir, c, maxPaths, maxBytes)
	if err != nil {
		return nil, err
	}
	return plan.Changes, nil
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
