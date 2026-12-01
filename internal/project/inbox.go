package project

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/SofiaFlux/summa42/internal/board"
	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/evidence"
	"github.com/SofiaFlux/summa42/internal/execution"
	"github.com/SofiaFlux/summa42/internal/workflow"
	"github.com/SofiaFlux/summa42/internal/workflowcase"
)

const (
	LocalInboxWorkKind     = "local.inbox.triage"
	KindLocalInboxSnapshot = "local.inbox.snapshot"
	maxInboxFileBytes      = 256 * 1024
)

// InboxDir returns $SUMMA42_HOME/projects/<slug>/inbox without resolving symlinks.
func InboxDir(home, slug string) string {
	return filepath.Join(strings.TrimSpace(home), "projects", strings.TrimSpace(slug), "inbox")
}

// InboxItemSnapshot is the canonical evidence payload recorded for a Markdown inbox note.
type InboxItemSnapshot struct {
	Schema      string `json:"schema"`
	ProjectSlug string `json:"project_slug"`
	Filename    string `json:"filename"`
	SourceID    string `json:"source_id"`
	RevisionID  string `json:"revision_id"`
	Title       string `json:"title"`
	Content     string `json:"content"`
}

// InboxObserveConfig configures one scan pass over a Project's local Markdown inbox.
type InboxObserveConfig struct {
	Home               string
	Slug               string
	MissionID          domain.ID
	ProjectID          domain.ID
	ResourceEnvelopeID domain.ID
	Grant              workflow.Grant
	WorkCapabilities   []string
	MaxSteps           int
	RemainingBudget    int64
}

// ObserveInboxResult summarizes items discovered and synchronized on one pass.
type ObserveInboxResult struct {
	Scanned      int
	Ensured      []domain.ID
	Materialized []domain.ID
	Cards        []domain.ID
}

type inboxEntry struct {
	filename   string
	revisionID string
	title      string
	content    string
}

// ObserveInbox scans $SUMMA42_HOME/projects/<slug>/inbox/ for regular UTF-8 Markdown
// files, creating/updating one board card and one workflow case per file revision.
func ObserveInbox(ctx context.Context, cases *workflowcase.Service, execSvc *execution.Service, evidenceStore *evidence.Store, cfg InboxObserveConfig) (ObserveInboxResult, error) {
	if ctx == nil {
		return ObserveInboxResult{}, errors.New("inbox observer context is required")
	}
	if cases == nil || execSvc == nil || evidenceStore == nil {
		return ObserveInboxResult{}, errors.New("inbox observer services are required")
	}
	cfg, err := normalizeInboxConfig(cfg)
	if err != nil {
		return ObserveInboxResult{}, err
	}

	items, err := readContainedInboxEntries(cfg.Home, cfg.Slug)
	if err != nil {
		return ObserveInboxResult{}, err
	}
	var out ObserveInboxResult
	for _, entry := range items {
		out.Scanned++
		if err := processInboxEntry(ctx, cases, execSvc, evidenceStore, cfg, entry, &out); err != nil {
			return out, err
		}
	}
	return out, nil
}

// RunInbox runs ObserveInbox repeatedly on interval (or once if interval <= 0).
func RunInbox(ctx context.Context, cases *workflowcase.Service, execSvc *execution.Service, evidenceStore *evidence.Store, cfg InboxObserveConfig, interval time.Duration) error {
	if _, err := ObserveInbox(ctx, cases, execSvc, evidenceStore, cfg); err != nil {
		return err
	}
	if interval <= 0 {
		return nil
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if _, err := ObserveInbox(ctx, cases, execSvc, evidenceStore, cfg); err != nil {
				return err
			}
		}
	}
}

func normalizeInboxConfig(cfg InboxObserveConfig) (InboxObserveConfig, error) {
	cfg.Home = strings.TrimSpace(cfg.Home)
	cfg.Slug = strings.TrimSpace(cfg.Slug)
	cfg.MissionID = domain.ID(strings.TrimSpace(string(cfg.MissionID)))
	cfg.ProjectID = domain.ID(strings.TrimSpace(string(cfg.ProjectID)))
	cfg.ResourceEnvelopeID = domain.ID(strings.TrimSpace(string(cfg.ResourceEnvelopeID)))
	if cfg.Home == "" || !slugPattern.MatchString(cfg.Slug) {
		return InboxObserveConfig{}, fmt.Errorf("inbox observer requires valid home and project slug %q", cfg.Slug)
	}
	if cfg.MissionID == "" || cfg.ResourceEnvelopeID == "" {
		return InboxObserveConfig{}, errors.New("inbox observer requires mission ID and resource envelope ID")
	}
	if len(cfg.Grant.Capabilities) == 0 {
		cfg.Grant.Capabilities = []string{"inbox.read"}
	}
	if len(cfg.Grant.Actions) == 0 {
		cfg.Grant.Actions = append([]string(nil), cfg.Grant.Capabilities...)
	}
	if len(cfg.WorkCapabilities) == 0 {
		cfg.WorkCapabilities = []string{cfg.Grant.Capabilities[0]}
	}
	if cfg.MaxSteps <= 0 {
		cfg.MaxSteps = 3
	}
	if cfg.RemainingBudget <= 0 {
		cfg.RemainingBudget = 10
	}
	return cfg, nil
}

func readContainedInboxEntries(home, slug string) ([]inboxEntry, error) {
	inboxDir := InboxDir(home, slug)
	info, err := os.Lstat(inboxDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("stat inbox directory: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil, fmt.Errorf("inbox path %s must be a real directory", inboxDir)
	}
	projDir := filepath.Dir(inboxDir)
	resolvedProj, err := filepath.EvalSymlinks(projDir)
	if err != nil {
		return nil, fmt.Errorf("resolve project directory: %w", err)
	}
	resolvedInbox, err := filepath.EvalSymlinks(inboxDir)
	if err != nil || filepath.Dir(resolvedInbox) != resolvedProj {
		return nil, errors.New("inbox directory escapes project directory")
	}

	dirEntries, err := os.ReadDir(resolvedInbox)
	if err != nil {
		return nil, fmt.Errorf("read inbox directory: %w", err)
	}
	var out []inboxEntry
	for _, de := range dirEntries {
		name := de.Name()
		if strings.HasPrefix(name, ".") || de.IsDir() || !strings.EqualFold(filepath.Ext(name), ".md") {
			continue
		}
		fullPath := filepath.Join(resolvedInbox, name)
		fi, err := os.Lstat(fullPath)
		if err != nil {
			return nil, fmt.Errorf("stat inbox file %s: %w", name, err)
		}
		if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
			return nil, fmt.Errorf("inbox entry %s must be a regular non-symlink file", name)
		}
		if fi.Size() > maxInboxFileBytes {
			return nil, fmt.Errorf("inbox file %s exceeds %d bytes", name, maxInboxFileBytes)
		}
		resolvedFile, err := filepath.EvalSymlinks(fullPath)
		if err != nil || filepath.Dir(resolvedFile) != resolvedInbox {
			return nil, fmt.Errorf("inbox file %s escapes inbox directory", name)
		}
		raw, err := os.ReadFile(resolvedFile)
		if err != nil {
			return nil, fmt.Errorf("read inbox file %s: %w", name, err)
		}
		if !utf8.Valid(raw) {
			return nil, fmt.Errorf("inbox file %s must be valid UTF-8", name)
		}
		sum := sha256.Sum256(raw)
		content := strings.TrimSpace(string(raw))
		out = append(out, inboxEntry{
			filename:   name,
			revisionID: "sha256:" + hex.EncodeToString(sum[:]),
			title:      extractMarkdownTitle(name, content),
			content:    content,
		})
	}
	return out, nil
}

func extractMarkdownTitle(filename, content string) string {
	for _, line := range strings.Split(content, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "#") {
			trimmed = strings.TrimSpace(strings.TrimLeft(trimmed, "#"))
		}
		if trimmed != "" {
			runes := []rune(trimmed)
			if len(runes) > 160 {
				return string(runes[:160])
			}
			return trimmed
		}
	}
	return strings.TrimSuffix(filename, filepath.Ext(filename))
}

func processInboxEntry(ctx context.Context, cases *workflowcase.Service, execSvc *execution.Service, evidenceStore *evidence.Store, cfg InboxObserveConfig, entry inboxEntry, res *ObserveInboxResult) error {
	sourceID := cfg.Slug + "/" + entry.filename
	objectID := board.SourceLocalInbox + ":" + sourceID

	payload, err := json.Marshal(map[string]any{
		"source":       board.SourceLocalInbox,
		"project_slug": cfg.Slug,
		"filename":     entry.filename,
		"source_id":    sourceID,
		"revision":     entry.revisionID,
		"title":        entry.title,
	})
	if err != nil {
		return fmt.Errorf("marshal inbox task payload: %w", err)
	}

	existing, found, err := cases.Find(ctx, cfg.MissionID, board.SourceLocalInbox, objectID, entry.revisionID)
	if err != nil {
		return err
	}
	if found {
		if existing.State == workflowcase.Active && existing.NextWork.Kind == LocalInboxWorkKind {
			tk, err := cases.MaterializeTask(ctx, execSvc, existing.ID, existing.CurrentWorkID, execution.TaskRequest{
				Objective:          fmt.Sprintf("Handle local inbox item %s (%s)", sourceID, entry.title),
				PayloadJSON:        payload,
				AcceptanceCriteria: []string{"inbox note triaged for " + entry.revisionID},
				ResourceEnvelopeID: cfg.ResourceEnvelopeID,
			})
			if err != nil {
				return err
			}
			res.Ensured = append(res.Ensured, existing.ID)
			res.Materialized = append(res.Materialized, tk.ID)
		}
		if cases.Board() != nil {
			card, err := syncInboxBoardCard(ctx, cases.Board(), cfg, entry)
			if err != nil {
				return err
			}
			res.Cards = append(res.Cards, card.ID)
		}
		return nil
	}

	snapRaw, err := json.Marshal(InboxItemSnapshot{
		Schema:      "local.inbox.snapshot.v1",
		ProjectSlug: cfg.Slug,
		Filename:    entry.filename,
		SourceID:    sourceID,
		RevisionID:  entry.revisionID,
		Title:       entry.title,
		Content:     entry.content,
	})
	if err != nil {
		return fmt.Errorf("marshal inbox snapshot: %w", err)
	}
	evObj, err := putInboxSnapshot(ctx, evidenceStore, snapRaw)
	if err != nil {
		return fmt.Errorf("store inbox snapshot evidence: %w", err)
	}

	created, task, err := cases.EnsureAndMaterialize(ctx, execSvc, workflowcase.Observation{
		MissionID:  cfg.MissionID,
		Source:     board.SourceLocalInbox,
		ObjectID:   objectID,
		RevisionID: entry.revisionID,
		EvidenceID: string(evObj.ID),
		FirstWork: workflow.WorkProposal{
			Kind:                 LocalInboxWorkKind,
			RequiredCapabilities: append([]string(nil), cfg.WorkCapabilities...),
			AuthorityCeiling:     append([]string(nil), cfg.Grant.Capabilities...),
		},
		Grant:           cfg.Grant,
		MaxSteps:        cfg.MaxSteps,
		RemainingBudget: cfg.RemainingBudget,
	}, execution.TaskRequest{
		Objective:          fmt.Sprintf("Handle local inbox item %s (%s)", sourceID, entry.title),
		PayloadJSON:        payload,
		AcceptanceCriteria: []string{"inbox note triaged for " + entry.revisionID},
		ResourceEnvelopeID: cfg.ResourceEnvelopeID,
	})
	if err != nil {
		return fmt.Errorf("ensure local inbox case %s: %w", sourceID, err)
	}
	res.Ensured = append(res.Ensured, created.ID)
	res.Materialized = append(res.Materialized, task.ID)

	if cases.Board() != nil {
		card, err := syncInboxBoardCard(ctx, cases.Board(), cfg, entry)
		if err != nil {
			return err
		}
		res.Cards = append(res.Cards, card.ID)
	}
	return nil
}

func putInboxSnapshot(ctx context.Context, store *evidence.Store, raw []byte) (evidence.EvidenceObject, error) {
	sum := sha256.Sum256(raw)
	digest := hex.EncodeToString(sum[:])
	existing, _, found, err := store.FindByKind(ctx, KindLocalInboxSnapshot, 1000, func(obj evidence.EvidenceObject, _ []byte) bool {
		return obj.ContentHash == digest
	})
	if err == nil && found {
		return existing, nil
	}
	return store.Put(ctx, bytes.NewReader(raw), evidence.Metadata{
		MediaType: "application/json",
		Kind:      KindLocalInboxSnapshot,
	})
}

func syncInboxBoardCard(ctx context.Context, b *board.Service, cfg InboxObserveConfig, entry inboxEntry) (board.Card, error) {
	item, err := board.NewLocalInboxConnector().ToItem(cfg.MissionID, map[string]any{
		"project_slug": cfg.Slug,
		"project_id":   cfg.ProjectID,
		"filename":     entry.filename,
		"revision_id":  entry.revisionID,
		"title":        entry.title,
		"description":  entry.content,
	})
	if err != nil {
		return board.Card{}, err
	}
	item.RequiredCapabilities = append([]string(nil), cfg.WorkCapabilities...)
	item.Grant = cfg.Grant
	card, _, err := b.SyncItem(ctx, item)
	return card, err
}
