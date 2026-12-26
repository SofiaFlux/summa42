package ghtriage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/evidence"
	"github.com/SofiaFlux/summa42/internal/repoworkspace"
	"path/filepath"
	"slices"
	"sort"
	"strings"
)

const PlanSchemaV2 = "github.issue.plan.v2"
const KindSourceContext = "github.issue.source.context"

// GroundingConfig is either exact (AllowedPaths plus Source.Paths) or prefix mode
// (AllowedPrefixes; a per-issue model selection picks files under them, Source.Paths pins extras).
// With Greenfield the whole scaffold tree is the context and the plan names
// its own allowed paths; AllowedPaths or AllowedPrefixes then only narrow
// that naming (and stand by as the normal mode if the tree outgrows
// greenfield grounding), and neither list means a free layout. The flag is
// a request only: the signed manifest is the authority (F27 decision 3).
type GroundingConfig struct {
	Source             repoworkspace.Config
	AllowedPaths       []string
	AllowedPrefixes    []string
	ValidationCommands [][]string
	// ContextBytes caps the files a model selects for the context, below
	// repoworkspace.MaxContextBytes (0 keeps that maximum). A producer whose
	// harness truncates long input (agy keeps about 119 KB) needs it.
	ContextBytes int
	ReadMode     bool
	Greenfield   bool
}

func (cfg GroundingConfig) Validate() error {
	if cfg.ContextBytes < 0 || cfg.ContextBytes > repoworkspace.MaxContextBytes || (cfg.ContextBytes != 0 && cfg.ContextBytes < 4096) {
		return errors.New("context byte budget must be 0 or between 4096 and the repository context maximum")
	}
	prefixMode := len(cfg.AllowedPrefixes) > 0
	if cfg.ReadMode && !prefixMode {
		return errors.New("read mode is valid only in prefix mode")
	}
	if !filepath.IsAbs(cfg.Source.LocalPath) || !repoworkspace.FullCommit(cfg.Source.Commit) || strings.Count(cfg.Source.Repository, "/") != 1 || (!prefixMode && !cfg.Greenfield && len(cfg.Source.Paths) < 1) || len(cfg.Source.Paths) > repoworkspace.MaxFiles {
		return errors.New("explicit repository, full commit and context selection required")
	}
	seen := map[string]bool{}
	for _, p := range cfg.Source.Paths {
		if !repoworkspace.SafePath(p) || seen[p] {
			return errors.New("unsafe or duplicate context selection")
		}
		seen[p] = true
	}
	if cfg.Greenfield && !prefixMode && len(cfg.AllowedPaths) == 0 {
		// Free layout: no paths and no prefixes; the plan names its own.
		return validateCommands(cfg.ValidationCommands)
	}
	if !prefixMode {
		return validateContract(cfg.AllowedPaths, cfg.ValidationCommands)
	}
	if len(cfg.AllowedPaths) > 0 {
		return errors.New("allowed prefixes and exact allowed paths are mutually exclusive")
	}
	if len(cfg.AllowedPrefixes) > 16 {
		return errors.New("at most 16 allowed prefixes")
	}
	seen = map[string]bool{}
	for _, prefix := range cfg.AllowedPrefixes {
		dir, ok := strings.CutSuffix(prefix, "/")
		if !ok || !repoworkspace.SafePath(dir) || seen[prefix] {
			return errors.New("allowed prefix must be a safe, unique directory ending in /")
		}
		seen[prefix] = true
	}
	return validateCommands(cfg.ValidationCommands)
}

type PlanSource struct {
	BaseSHA            string     `json:"base_sha"`
	ContextEvidenceID  domain.ID  `json:"context_evidence_id"`
	ContextHash        string     `json:"context_hash"`
	AllowedPaths       []string   `json:"allowed_paths"`
	ValidationCommands [][]string `json:"validation_commands"`
}
type GroundedInput struct {
	Context  repoworkspace.Snapshot `json:"context"`
	Contract PlanSource             `json:"contract"`
}

func validateContract(paths []string, commands [][]string) error {
	if len(paths) < 1 || len(paths) > 64 {
		return errors.New("bounded allowed paths and validation commands required")
	}
	seen := map[string]bool{}
	for _, p := range paths {
		if !repoworkspace.SafePath(p) || seen[p] {
			return errors.New("unsafe or duplicate allowed path")
		}
		seen[p] = true
	}
	return validateCommands(commands)
}

// MaxValidationCommands bounds the validation argv list of a plan.
const MaxValidationCommands = 8

func validateCommands(commands [][]string) error {
	if len(commands) < 1 || len(commands) > MaxValidationCommands {
		return errors.New("bounded allowed paths and validation commands required")
	}
	total := 0
	for _, argv := range commands {
		if len(argv) < 1 || len(argv) > 32 {
			return errors.New("validation command must be a bounded argv array")
		}
		for _, arg := range argv {
			if strings.TrimSpace(arg) == "" || strings.ContainsRune(arg, 0) {
				return errors.New("empty or invalid validation argument")
			}
			total += len(arg)
		}
	}
	if total > 8192 {
		return errors.New("validation arguments exceed limit")
	}
	return nil
}
func (s PlanSource) Validate() error {
	hash, err := hex.DecodeString(s.ContextHash)
	if !repoworkspace.FullCommit(s.BaseSHA) || s.ContextEvidenceID == "" || err != nil || len(hash) != 32 || strings.ToLower(s.ContextHash) != s.ContextHash {
		return errors.New("pinned source citations are required")
	}
	return validateContract(s.AllowedPaths, s.ValidationCommands)
}
func cloneCommands(commands [][]string) [][]string {
	out := make([][]string, len(commands))
	for i, args := range commands {
		out[i] = append([]string(nil), args...)
	}
	return out
}

// SetGrounding freezes configuration before Tick. It must not race a running Tick.
func (p *Planner) SetGrounding(cfg GroundingConfig) error {
	if p == nil {
		return errors.New("planner is not configured")
	}
	if err := cfg.Validate(); err != nil {
		return err
	}
	cfg.Source.Paths = append([]string(nil), cfg.Source.Paths...)
	cfg.AllowedPaths = append([]string(nil), cfg.AllowedPaths...)
	cfg.AllowedPrefixes = append([]string(nil), cfg.AllowedPrefixes...)
	cfg.ValidationCommands = cloneCommands(cfg.ValidationCommands)
	p.grounding = &cfg
	return nil
}
func (p *Planner) captureGrounding(ctx context.Context, cfg *GroundingConfig, repository string, issue Snapshot) (*GroundedInput, error) {
	if cfg == nil {
		return nil, nil
	}
	if cfg.Source.Repository != repository {
		return nil, errors.New("configured source repository differs from issue repository")
	}
	capture, allowed := cfg.Source, cfg.AllowedPaths
	if len(cfg.AllowedPrefixes) > 0 {
		selection, err := p.selectFiles(ctx, cfg, issue)
		if err != nil {
			return nil, err
		}
		// The model sees paths, not sizes: drop the selected files that would
		// overflow the context instead of failing the case on size alone.
		if capture.Paths, err = repoworkspace.FitContext(ctx, capture.LocalPath, capture.Commit, contextPaths(cfg.Source.Paths, selection.ContextFiles), len(cfg.Source.Paths), cfg.ContextBytes); err != nil {
			return nil, err
		}
		allowed = selection.AllowedPaths
	}
	snapshot, err := repoworkspace.Capture(ctx, capture)
	if err != nil {
		return nil, err
	}
	return p.storeGrounding(ctx, snapshot, allowed, cfg.ValidationCommands)
}

// storeGrounding stores a captured snapshot as KindSourceContext,
// deduplicated by content hash, and returns it with its plan contract.
func (p *Planner) storeGrounding(ctx context.Context, snapshot repoworkspace.Snapshot, allowed []string, commands [][]string) (*GroundedInput, error) {
	raw, err := snapshot.Canonical()
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(raw)
	object, found, err := p.evidence.FindByContentHash(ctx, hex.EncodeToString(sum[:]), KindSourceContext)
	if err != nil {
		return nil, err
	}
	if !found {
		if object, err = p.evidence.Put(ctx, bytes.NewReader(raw), evidence.Metadata{MediaType: "application/json", Kind: KindSourceContext}); err != nil {
			return nil, err
		}
	}
	source := PlanSource{BaseSHA: snapshot.Commit, ContextEvidenceID: object.ID, ContextHash: object.ContentHash, AllowedPaths: append([]string(nil), allowed...), ValidationCommands: cloneCommands(commands)}
	return &GroundedInput{Context: snapshot, Contract: source}, nil
}

// captureGreenfieldGrounding captures the whole tree once (F27 decision 4):
// the configured context files are not passed, the tree already holds them.
// A smaller ContextBytes than the readable contents is ErrNotScaffold, like
// the capture bounds. The contract's allowed paths are filled in once the
// plan has named (or the Owner has fixed) them.
func (p *Planner) captureGreenfieldGrounding(ctx context.Context, cfg *GroundingConfig) (*GroundedInput, error) {
	source := cfg.Source
	source.Paths = nil
	source.Greenfield = true
	snapshot, err := repoworkspace.Capture(ctx, source)
	if err != nil {
		return nil, err
	}
	if cfg.ContextBytes > 0 {
		total := 0
		for _, f := range snapshot.Files {
			total += len(f.Content)
		}
		if total > cfg.ContextBytes {
			return nil, fmt.Errorf("%w: readable contents exceed the configured context byte budget", repoworkspace.ErrNotScaffold)
		}
	}
	return p.storeGrounding(ctx, snapshot, nil, cfg.ValidationCommands)
}

// greenfieldExactPaths is the Owner-fixed contract when exact allowed_paths
// are configured in the grounding or the manifest: the intersection, in
// grounding order, so either list only narrows. Nil means the plan names
// its own paths.
func greenfieldExactPaths(cfg *GroundingConfig, manifest *AgenticConfig) []string {
	var lists [][]string
	if len(cfg.AllowedPaths) > 0 {
		lists = append(lists, cfg.AllowedPaths)
	}
	if manifest != nil && len(manifest.AllowedPaths) > 0 {
		lists = append(lists, manifest.AllowedPaths)
	}
	if len(lists) == 0 {
		return nil
	}
	out := []string{}
	for _, p := range lists[0] {
		if len(lists) == 1 || slices.Contains(lists[1], p) {
			out = append(out, p)
		}
	}
	return out
}

// greenfieldPrefixLists is the prefix narrowing a greenfield plan must
// satisfy: the grounding list and the manifest list, each of which the path
// must be under one prefix of. Manifest prefixes are not validated to end
// in "/", so matching and display both normalise the trailing slash.
func greenfieldPrefixLists(cfg *GroundingConfig, manifest *AgenticConfig) [][]string {
	var lists [][]string
	if len(cfg.AllowedPrefixes) > 0 {
		lists = append(lists, cfg.AllowedPrefixes)
	}
	if manifest != nil && len(manifest.AllowedPrefixes) > 0 {
		lists = append(lists, manifest.AllowedPrefixes)
	}
	return lists
}

// greenfieldPrefixGuidance names the effective prefixes for the planner
// question and refusal text, normalised to end in "/"; empty when the
// Owner configured none.
func greenfieldPrefixGuidance(cfg *GroundingConfig, manifest *AgenticConfig) string {
	var lists []string
	seen := map[string]bool{}
	for _, prefixes := range greenfieldPrefixLists(cfg, manifest) {
		shown := make([]string, len(prefixes))
		for i, prefix := range prefixes {
			shown[i] = strings.TrimSuffix(strings.TrimSpace(prefix), "/") + "/"
		}
		joined := strings.Join(shown, ", ")
		if !seen[joined] {
			seen[joined] = true
			lists = append(lists, joined)
		}
	}
	switch len(lists) {
	case 0:
		return ""
	case 1:
		return "under one of these Owner allowed_prefixes: " + lists[0]
	default:
		for i := range lists {
			lists[i] = "[" + lists[i] + "]"
		}
		return "under one prefix from each of these Owner allowed_prefixes lists: " + strings.Join(lists, " and ")
	}
}

// normalizeAllowedPrefixes validates manifest prefixes copied into a normal
// GroundingConfig (which never passes GroundingConfig.Validate) and returns
// them ending in "/", under the same rules Validate applies.
func normalizeAllowedPrefixes(prefixes []string) ([]string, error) {
	if len(prefixes) < 1 || len(prefixes) > 16 {
		return nil, errors.New("at most 16 allowed prefixes")
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(prefixes))
	for _, prefix := range prefixes {
		dir := strings.TrimSuffix(strings.TrimSpace(prefix), "/")
		if !repoworkspace.SafePath(dir) || seen[dir] {
			return nil, fmt.Errorf("allowed prefix %q is not a safe, unique directory", prefix)
		}
		seen[dir] = true
		out = append(out, dir+"/")
	}
	return out, nil
}

// greenfieldPathCollision reports whether two paths cannot coexist: one is
// an ancestor of the other, or a shared component differs only in letter
// case (SRC/new.go beside src/app.go, readme.MD/x.go beneath README.md).
// Identical paths do not collide; naming a tracked file itself is allowed.
func greenfieldPathCollision(p, other string) bool {
	if p == other {
		return false
	}
	parts, otherParts := strings.Split(p, "/"), strings.Split(other, "/")
	for i := 0; i < min(len(parts), len(otherParts)); i++ {
		if parts[i] == otherParts[i] {
			continue
		}
		return strings.EqualFold(parts[i], otherParts[i])
	}
	return true // every shared component is equal: one is an ancestor of the other
}

// checkGreenfieldPaths applies F27 decision 5 to the paths a greenfield plan
// names (or the Owner fixed): safe and unique, no .git component, no
// protected pipeline path, no omitted entry, no collision with a tracked
// entry or another named path (letter case included, directory components
// too), and under the configured prefixes when there are any. Prefix
// matching is prefixCovers, the OwnerScope semantics: a manifest prefix
// "internal" covers internal/x.go but never internal-evil/x.go. This only
// narrows the plan part; OwnerScope is unchanged.
func checkGreenfieldPaths(paths []string, snapshot repoworkspace.Snapshot, cfg *GroundingConfig, manifest *AgenticConfig) error {
	if len(paths) < 1 || len(paths) > 64 {
		return errors.New("greenfield plan must name 1 to 64 allowed paths")
	}
	var pipelinePaths []string
	if manifest != nil {
		pipelinePaths = manifest.PipelinePaths
	}
	omitted := map[string]bool{}
	var tracked []string
	for _, f := range snapshot.Files {
		tracked = append(tracked, f.Path)
	}
	for _, o := range snapshot.Omitted {
		omitted[o.Path] = true
		tracked = append(tracked, o.Path)
	}
	prefixLists := greenfieldPrefixLists(cfg, manifest)
	seen := map[string]bool{}
	var named []string
	for _, p := range paths {
		if !repoworkspace.SafePath(p) || seen[p] {
			return fmt.Errorf("unsafe or duplicate allowed path %q", p)
		}
		seen[p] = true
		for _, part := range strings.Split(p, "/") {
			if strings.EqualFold(part, ".git") {
				return fmt.Errorf("allowed path %q reaches Git metadata", p)
			}
		}
		if repoworkspace.IsProtectedPipelinePath(p, pipelinePaths) {
			return fmt.Errorf("allowed path %q is a protected pipeline path", p)
		}
		if omitted[p] {
			return fmt.Errorf("allowed path %q is an omitted tree entry whose content was not supplied", p)
		}
		for _, other := range named {
			if greenfieldPathCollision(p, other) {
				return fmt.Errorf("allowed path %q collides with %q", p, other)
			}
		}
		named = append(named, p)
		for _, existing := range tracked {
			if greenfieldPathCollision(p, existing) {
				return fmt.Errorf("allowed path %q collides with tracked path %q", p, existing)
			}
		}
		for _, prefixes := range prefixLists {
			if !slices.ContainsFunc(prefixes, func(prefix string) bool { return prefixCovers(prefix, p) }) {
				return fmt.Errorf("allowed path %q is outside the allowed prefixes; each allowed path must be %s",
					p, greenfieldPrefixGuidance(cfg, manifest))
			}
		}
	}
	return nil
}

// selectFiles asks the model for this issue's files under the owner prefixes and
// checks every path deterministically. A failed call counts as a model failure,
// an unusable selection as a validation failure.
func (p *Planner) selectFiles(ctx context.Context, cfg *GroundingConfig, issue Snapshot) (FileSelection, error) {
	selector, ok := p.model.(FileSelector)
	if !ok {
		return FileSelection{}, errors.New("allowed prefixes need a model that selects files")
	}
	tracked, err := repoworkspace.TrackedFiles(ctx, cfg.Source.LocalPath, cfg.Source.Commit, cfg.AllowedPrefixes)
	if err != nil {
		return FileSelection{}, err
	}
	regular := []string{}
	for path, isRegular := range tracked {
		if isRegular {
			regular = append(regular, path)
		}
	}
	sort.Strings(regular)
	selection, err := selector.SelectFiles(ctx, FileSelectionInput{
		Schema: FileSelectionSchema, Question: FileSelectionQuestion, Snapshot: issue,
		AllowedPrefixes: append([]string(nil), cfg.AllowedPrefixes...), TrackedFiles: regular,
	})
	if err != nil {
		return FileSelection{}, &planFailure{class: "model-exit", err: fmt.Errorf("file selection model: %w", err)}
	}
	selection = contextFallback(selection, cfg.Source.Paths, tracked)
	if err := checkSelection(selection, cfg, tracked); err != nil {
		return FileSelection{}, &planFailure{class: "validation", err: fmt.Errorf("file selection: %w", err)}
	}
	return selection, nil
}

func checkSelection(s FileSelection, cfg *GroundingConfig, tracked map[string]bool) error {
	if err := s.Validate(); err != nil {
		return err
	}
	under := func(p string) bool {
		for _, part := range strings.Split(p, "/") {
			if strings.EqualFold(part, ".git") {
				return false // never let a model-chosen path reach Git metadata
			}
		}
		for _, prefix := range cfg.AllowedPrefixes {
			if strings.HasPrefix(p, prefix) {
				return true
			}
		}
		return false
	}
	for _, p := range s.ContextFiles {
		if !under(p) || !tracked[p] {
			return fmt.Errorf("context file %q is not a tracked regular file under an allowed prefix", p)
		}
	}
	if n := len(contextPaths(cfg.Source.Paths, s.ContextFiles)); n < 1 || n > repoworkspace.MaxFiles {
		return fmt.Errorf("context selection must hold 1 to 32 files including pinned files: got %d (pinned %d, selected %d)",
			n, len(cfg.Source.Paths), len(s.ContextFiles))
	}
	for _, p := range s.AllowedPaths {
		if !under(p) {
			return fmt.Errorf("allowed path %q is outside the allowed prefixes", p)
		}
		if regular, exists := tracked[p]; exists {
			if !regular {
				return fmt.Errorf("allowed path %q is not a regular file", p)
			}
			continue
		}
		// A new file must not collide with a tracked directory or sit beneath a tracked file.
		for existing := range tracked {
			if strings.HasPrefix(existing, p+"/") || strings.HasPrefix(p, existing+"/") {
				return fmt.Errorf("allowed path %q collides with tracked path %q", p, existing)
			}
		}
	}
	return nil
}

// contextFallback reads the write boundary as context when nothing else is
// context: no pinned files and no context files chosen. Only tracked files
// qualify; a new file has nothing to read yet.
func contextFallback(s FileSelection, pinned []string, tracked map[string]bool) FileSelection {
	if len(pinned) > 0 || len(s.ContextFiles) > 0 {
		return s
	}
	for _, p := range s.AllowedPaths {
		if tracked[p] {
			s.ContextFiles = append(s.ContextFiles, p)
		}
	}
	return s
}

// contextPaths is the owner-pinned files followed by the selected ones not already pinned.
func contextPaths(pinned, selected []string) []string {
	out := append([]string(nil), pinned...)
	for _, p := range selected {
		if !slices.Contains(pinned, p) {
			out = append(out, p)
		}
	}
	return out
}
