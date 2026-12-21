package evidence

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/SofiaFlux/summa42/internal/clock"
	"github.com/SofiaFlux/summa42/internal/domain"
	state "github.com/SofiaFlux/summa42/internal/state/sqlite"
)

type Metadata struct {
	// Subject optionally binds the object atomically to an immutable business key.
	Subject   string
	MediaType string
	Kind      string
}

var (
	ErrEvidenceNotFound = errors.New("evidence not found")
	ErrEvidenceCorrupt  = errors.New("evidence corrupt")
)

type EvidenceObject struct {
	ID          domain.ID
	ContentHash string
	MediaType   string
	Kind        string
	SizeBytes   int64
	CreatedAt   time.Time
}

type Store struct {
	state *state.Store
	root  string
	clock clock.Clock
}

func New(store *state.Store, root string, clk clock.Clock) (*Store, error) {
	if store == nil || clk == nil {
		return nil, errors.New("evidence store requires state store and clock")
	}
	root = strings.TrimSpace(root)
	if root == "" {
		return nil, errors.New("evidence root must not be empty")
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(abs, "blobs", "sha256"), 0o700); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(abs, "tmp"), 0o700); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(abs, "blobs", "quarantine"), 0o700); err != nil {
		return nil, err
	}
	sweepStaleTmp(filepath.Join(abs, "tmp"))
	return &Store{state: store, root: abs, clock: clk}, nil
}

// staleTmpAge keeps the sweep away from staging files of a concurrent Put in
// another process sharing the root.
const staleTmpAge = time.Hour

// sweepStaleTmp removes staging files left behind by a crashed Put. Best effort.
func sweepStaleTmp(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasPrefix(e.Name(), "evidence-") {
			continue
		}
		if info, err := e.Info(); err == nil && time.Since(info.ModTime()) > staleTmpAge {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

func (s *Store) Put(ctx context.Context, r io.Reader, metadata Metadata) (EvidenceObject, error) {
	if s == nil || s.state == nil || s.clock == nil {
		return EvidenceObject{}, errors.New("evidence store is not configured")
	}
	if r == nil {
		return EvidenceObject{}, errors.New("evidence reader is required")
	}
	metadata.MediaType = strings.TrimSpace(metadata.MediaType)
	metadata.Kind = strings.TrimSpace(metadata.Kind)
	if metadata.MediaType == "" || metadata.Kind == "" {
		return EvidenceObject{}, errors.New("evidence media type and kind are required")
	}

	tmp, err := os.CreateTemp(filepath.Join(s.root, "tmp"), "evidence-*")
	if err != nil {
		return EvidenceObject{}, err
	}
	tmpPath := tmp.Name()
	keepTemp := true
	defer func() {
		_ = tmp.Close()
		if keepTemp {
			_ = os.Remove(tmpPath)
		}
	}()

	h := sha256.New()
	size, err := io.Copy(io.MultiWriter(tmp, h), r)
	if err != nil {
		return EvidenceObject{}, err
	}
	if err := tmp.Sync(); err != nil {
		return EvidenceObject{}, err
	}
	if err := tmp.Close(); err != nil {
		return EvidenceObject{}, err
	}

	contentHash := hex.EncodeToString(h.Sum(nil))
	if err := verifyHash(tmpPath, contentHash); err != nil {
		return EvidenceObject{}, fmt.Errorf("verify staged evidence: %w", err)
	}
	blobDir := filepath.Join(s.root, "blobs", "sha256", contentHash[:2])
	if err := os.MkdirAll(blobDir, 0o700); err != nil {
		return EvidenceObject{}, err
	}
	blobPath := filepath.Join(blobDir, contentHash)

	if err := persistBlob(tmpPath, blobPath, contentHash, size); err != nil {
		return EvidenceObject{}, err
	}
	keepTemp = false
	if err := syncDirectory(blobDir); err != nil {
		return EvidenceObject{}, err
	}

	now := s.clock.Now().UTC()
	object := EvidenceObject{
		ID: domain.NewID("evidence"), ContentHash: contentHash, MediaType: metadata.MediaType,
		Kind: metadata.Kind, SizeBytes: size, CreatedAt: now,
	}
	if err := s.state.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO evidence_objects(evidence_id, content_hash, media_type, kind, size_bytes, created_at) VALUES (?, ?, ?, ?, ?, ?)`, object.ID, object.ContentHash, object.MediaType, object.Kind, object.SizeBytes, domain.FormatTime(now)); err != nil {
			return err
		}
		if metadata.Subject != "" {
			if strings.TrimSpace(metadata.Subject) == "" {
				return errors.New("evidence subject is empty")
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO evidence_subjects(kind,subject_id,evidence_id) VALUES (?,?,?)`, metadata.Kind, metadata.Subject, object.ID); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return EvidenceObject{}, err
	}

	return object, nil
}

func (s *Store) FindByContentHash(ctx context.Context, contentHash, kind string) (EvidenceObject, bool, error) {
	if s == nil || s.state == nil {
		return EvidenceObject{}, false, errors.New("evidence store is not configured")
	}
	contentHash = strings.TrimSpace(contentHash)
	kind = strings.TrimSpace(kind)
	if contentHash == "" || kind == "" {
		return EvidenceObject{}, false, errors.New("content hash and kind are required")
	}
	var id domain.ID
	if err := s.state.DB().QueryRowContext(ctx, `
		SELECT evidence_id FROM evidence_objects
		WHERE content_hash = ? AND kind = ?
		ORDER BY created_at, evidence_id LIMIT 1`, contentHash, kind,
	).Scan(&id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return EvidenceObject{}, false, nil
		}
		return EvidenceObject{}, false, err
	}
	object, _, err := s.Get(ctx, id)
	if err != nil {
		return EvidenceObject{}, false, err
	}
	return object, true, nil
}

// LinkSubject gives an immutable business key to an evidence object. The
// subject key is indexed, so readers do not need to walk unrelated blobs.
func (s *Store) LinkSubject(ctx context.Context, kind, subject string, id domain.ID) error {
	if s == nil || s.state == nil {
		return errors.New("evidence store is not configured")
	}
	if strings.TrimSpace(kind) == "" || strings.TrimSpace(subject) == "" || strings.TrimSpace(string(id)) == "" {
		return errors.New("evidence kind, subject, and ID are required")
	}
	var actualKind string
	if err := s.state.DB().QueryRowContext(ctx, `SELECT kind FROM evidence_objects WHERE evidence_id = ?`, id).Scan(&actualKind); err != nil {
		return fmt.Errorf("read subject evidence: %w", err)
	}
	if actualKind != kind {
		return fmt.Errorf("evidence %s has kind %q, want %q", id, actualKind, kind)
	}
	if _, err := s.state.DB().ExecContext(ctx,
		`INSERT OR IGNORE INTO evidence_subjects(kind, subject_id, evidence_id) VALUES (?, ?, ?)`, kind, subject, id); err != nil {
		return fmt.Errorf("link evidence subject: %w", err)
	}
	var linked domain.ID
	if err := s.state.DB().QueryRowContext(ctx,
		`SELECT evidence_id FROM evidence_subjects WHERE kind = ? AND subject_id = ?`, kind, subject).Scan(&linked); err != nil {
		return fmt.Errorf("read evidence subject link: %w", err)
	}
	if linked != id {
		return fmt.Errorf("evidence subject %q of kind %q already points at %s", subject, kind, linked)
	}
	return nil
}

// FindBySubject reads one object through its indexed business key.
func (s *Store) FindBySubject(ctx context.Context, kind, subject string) (EvidenceObject, []byte, bool, error) {
	if s == nil || s.state == nil {
		return EvidenceObject{}, nil, false, errors.New("evidence store is not configured")
	}
	if strings.TrimSpace(kind) == "" || strings.TrimSpace(subject) == "" {
		return EvidenceObject{}, nil, false, errors.New("evidence kind and subject are required")
	}
	var id domain.ID
	if err := s.state.DB().QueryRowContext(ctx,
		`SELECT evidence_id FROM evidence_subjects WHERE kind = ? AND subject_id = ?`, kind, subject).Scan(&id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return EvidenceObject{}, nil, false, nil
		}
		return EvidenceObject{}, nil, false, fmt.Errorf("find evidence subject: %w", err)
	}
	object, raw, err := s.Get(ctx, id)
	if err != nil {
		return EvidenceObject{}, nil, false, err
	}
	if object.Kind != kind {
		return EvidenceObject{}, nil, false, fmt.Errorf("evidence subject %q points at kind %q", subject, object.Kind)
	}
	return object, raw, true, nil
}

// FindByKindPredicate and FindByKindOrderBy are the two halves of FindByKind's
// statement that decide how it is served: the equality the kind index leads
// with, and the order the index already delivers. FindByKindQuery is the
// statement built from them, and it is exported so the index test can take the
// plan of the query that runs instead of the plan of a copy of it typed in the
// test - a plan assertion over a re-typed statement proves only that the copy
// is served, and an order the index cannot deliver (content_hash, say) would
// leave such a test green while every lookup degraded to a scan and a sort.
const (
	FindByKindPredicate = "kind = ?"
	FindByKindOrderBy   = "created_at DESC, evidence_id DESC"
	FindByKindQuery     = `SELECT evidence_id, content_hash, media_type, kind, size_bytes, created_at
		FROM evidence_objects WHERE ` + FindByKindPredicate +
		` ORDER BY ` + FindByKindOrderBy + ` LIMIT ?`
)

// FindByKind returns the most recent evidence object of a kind that match
// accepts, walking newest first and reading that object's bytes. The evidence
// store has no case or revision column, so a caller that must find a document by
// a business key decodes each candidate and checks the key itself; match
// returning false is how a candidate is passed over. That is not decoration:
// several objects of one mission each write a record of the same kind, so a
// lookup that stopped at the first decodable candidate would hand back another
// object's record and never find its own. A candidate whose bytes do not decode
// is simply one more candidate the caller rejects.
//
// The limit bounds both the query and the number of blobs read, so one lookup
// cannot become unbounded as the store grows. It is the caller's to choose,
// because only the caller knows whether a bounded walk is a cost or a silent
// loss: a caller whose record may be any record of the kind has to pass a
// ceiling its own record cannot fall outside of.
func (s *Store) FindByKind(ctx context.Context, kind string, limit int, match func(EvidenceObject, []byte) bool) (EvidenceObject, []byte, bool, error) {
	if s == nil || s.state == nil {
		return EvidenceObject{}, nil, false, errors.New("evidence store is not configured")
	}
	if strings.TrimSpace(kind) == "" {
		return EvidenceObject{}, nil, false, errors.New("evidence kind is required")
	}
	if match == nil {
		return EvidenceObject{}, nil, false, errors.New("evidence match is required")
	}
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.state.DB().QueryContext(ctx, FindByKindQuery, kind, limit)
	if err != nil {
		return EvidenceObject{}, nil, false, fmt.Errorf("list evidence of kind %s: %w", kind, err)
	}
	defer rows.Close()
	return s.walkEvidenceRows(ctx, rows, kind, match)
}

// FindBySubjectPrefix is FindByKind scoped to subject links whose subject
// starts with prefix: the newest-first walk and its limit cover only records
// linked under that prefix, so records of other business keys cannot push
// the caller's record out of the window. The prefix is matched as exact
// bytes (substr), never as a LIKE pattern.
func (s *Store) FindBySubjectPrefix(ctx context.Context, kind, prefix string, limit int, match func(EvidenceObject, []byte) bool) (EvidenceObject, []byte, bool, error) {
	if s == nil || s.state == nil {
		return EvidenceObject{}, nil, false, errors.New("evidence store is not configured")
	}
	if strings.TrimSpace(kind) == "" {
		return EvidenceObject{}, nil, false, errors.New("evidence kind is required")
	}
	if strings.TrimSpace(prefix) == "" {
		return EvidenceObject{}, nil, false, errors.New("evidence subject prefix is required")
	}
	if match == nil {
		return EvidenceObject{}, nil, false, errors.New("evidence match is required")
	}
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.state.DB().QueryContext(ctx, `
		SELECT o.evidence_id, o.content_hash, o.media_type, o.kind, o.size_bytes, o.created_at
		FROM evidence_subjects s
		JOIN evidence_objects o ON o.evidence_id = s.evidence_id
		WHERE s.kind = ? AND substr(s.subject_id, 1, ?) = ?
		ORDER BY o.created_at DESC, o.evidence_id DESC
		LIMIT ?`, kind, len(prefix), prefix, limit)
	if err != nil {
		return EvidenceObject{}, nil, false, fmt.Errorf("list evidence of kind %s under subject prefix: %w", kind, err)
	}
	defer rows.Close()
	return s.walkEvidenceRows(ctx, rows, kind, match)
}

// walkEvidenceRows scans candidate rows (newest first) and returns the first
// whose bytes match accepts.
func (s *Store) walkEvidenceRows(ctx context.Context, rows *sql.Rows, kind string, match func(EvidenceObject, []byte) bool) (EvidenceObject, []byte, bool, error) {
	candidates := make([]EvidenceObject, 0)
	for rows.Next() {
		var object EvidenceObject
		var createdAt string
		if err := rows.Scan(&object.ID, &object.ContentHash, &object.MediaType,
			&object.Kind, &object.SizeBytes, &createdAt); err != nil {
			return EvidenceObject{}, nil, false, fmt.Errorf("scan evidence of kind %s: %w", kind, err)
		}
		var err error
		object.CreatedAt, err = time.Parse(time.RFC3339Nano, createdAt)
		if err != nil {
			return EvidenceObject{}, nil, false, fmt.Errorf("parse evidence created_at %q: %w", createdAt, err)
		}
		candidates = append(candidates, object)
	}
	if err := rows.Err(); err != nil {
		return EvidenceObject{}, nil, false, err
	}
	for _, candidate := range candidates {
		_, raw, err := s.Get(ctx, candidate.ID)
		if err != nil {
			return EvidenceObject{}, nil, false, err
		}
		if match(candidate, raw) {
			return candidate, raw, true, nil
		}
	}
	return EvidenceObject{}, nil, false, nil
}

func (s *Store) Get(ctx context.Context, id domain.ID) (EvidenceObject, []byte, error) {
	if s == nil || s.state == nil {
		return EvidenceObject{}, nil, errors.New("evidence store is not configured")
	}
	var object EvidenceObject
	var createdAt string
	object.ID = id
	if err := s.state.DB().QueryRowContext(ctx,
		`SELECT content_hash, media_type, kind, size_bytes, created_at FROM evidence_objects WHERE evidence_id = ?`, id,
	).Scan(&object.ContentHash, &object.MediaType, &object.Kind, &object.SizeBytes, &createdAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return EvidenceObject{}, nil, fmt.Errorf("%w: evidence %q not found", ErrEvidenceNotFound, id)
		}
		return EvidenceObject{}, nil, err
	}
	var err error
	if object.CreatedAt, err = time.Parse(time.RFC3339Nano, createdAt); err != nil {
		return EvidenceObject{}, nil, fmt.Errorf("%w: parse evidence timestamp: %v", ErrEvidenceCorrupt, err)
	}
	if len(object.ContentHash) != 64 {
		return EvidenceObject{}, nil, fmt.Errorf("%w: evidence %q has invalid content hash length %d", ErrEvidenceCorrupt, id, len(object.ContentHash))
	}
	if _, err := hex.DecodeString(object.ContentHash); err != nil {
		return EvidenceObject{}, nil, fmt.Errorf("%w: evidence %q has invalid content hash: %v", ErrEvidenceCorrupt, id, err)
	}
	path := filepath.Join(s.root, "blobs", "sha256", object.ContentHash[:2], object.ContentHash)
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return EvidenceObject{}, nil, fmt.Errorf("%w: evidence %q blob is missing: %v", ErrEvidenceCorrupt, id, err)
		}
		return EvidenceObject{}, nil, fmt.Errorf("read evidence blob: %w", err)
	}
	if int64(len(data)) != object.SizeBytes {
		return EvidenceObject{}, nil, fmt.Errorf("%w: evidence %q blob is %d bytes, recorded size_bytes %d", ErrEvidenceCorrupt, id, len(data), object.SizeBytes)
	}
	sum := sha256.Sum256(data)
	if got := hex.EncodeToString(sum[:]); got != object.ContentHash {
		return EvidenceObject{}, nil, fmt.Errorf("%w: evidence blob hash mismatch: got %s want %s", ErrEvidenceCorrupt, got, object.ContentHash)
	}
	return object, data, nil
}

func persistBlob(tempPath, blobPath, expectedHash string, expectedSize int64) error {
	if info, err := os.Stat(blobPath); err == nil {
		if info.Size() == expectedSize && verifyHash(blobPath, expectedHash) == nil {
			return os.Remove(tempPath)
		}
		// Corrupt existing blob: quarantine it so the verified staged copy replaces it.
		quarantine := filepath.Join(filepath.Dir(filepath.Dir(filepath.Dir(blobPath))), "quarantine",
			fmt.Sprintf("%s.%d", expectedHash, time.Now().UnixNano()))
		if err := os.Rename(blobPath, quarantine); err != nil {
			return fmt.Errorf("quarantine corrupt evidence blob %s: %w", expectedHash, err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	if err := os.Rename(tempPath, blobPath); err != nil {
		if info, statErr := os.Stat(blobPath); statErr == nil && info.Size() == expectedSize {
			if verifyErr := verifyHash(blobPath, expectedHash); verifyErr == nil {
				_ = os.Remove(tempPath)
				return nil
			}
		}
		return err
	}
	return verifyHash(blobPath, expectedHash)
}

func verifyHash(path, expected string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	h := sha256.New()
	if _, err := io.Copy(h, file); err != nil {
		return err
	}
	if got := hashString(h); got != expected {
		return fmt.Errorf("%w: evidence blob hash mismatch: got %s want %s", ErrEvidenceCorrupt, got, expected)
	}
	return nil
}

func hashString(h hash.Hash) string {
	return hex.EncodeToString(h.Sum(nil))
}

func syncDirectory(path string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	if err := dir.Sync(); err != nil && !errors.Is(err, syscall.EINVAL) && !errors.Is(err, syscall.ENOTSUP) {
		return err
	}
	return nil
}
