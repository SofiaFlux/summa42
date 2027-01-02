package ghtriage

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/SofiaFlux/summa42/internal/domain"
	"github.com/SofiaFlux/summa42/internal/repoworkspace"
)

// KindPlanEstimate is the shadow large-work estimate record (F58a Part
// 1). The first record for a work ID is linked under the work ID
// itself; a later, different record (a retry with new inputs) goes
// under "<workID>#<n>", the way KindPlanFailure numbers its records, so
// the latest record is the retry's, never a stale first attempt. It is
// never projected into a model prompt; only the case report and the
// large-work report read it.
const KindPlanEstimate = "github.issue.plan.estimate"

// MaxEstimateRecordsPerWork bounds the numbered estimate records one
// work ID can accumulate. Planning attempts are already capped well
// below this; the bound keeps evidence growth finite when a case is
// retried with ever-changing inputs, and hitting it is reported in
// EstimateFailures instead of silently dropping the record. Readers
// that cannot import this package (casereport) mirror the number.
const MaxEstimateRecordsPerWork = 16

// EstimateSubject is the subject link of the n-th estimate record for
// a work ID (n from 1).
func EstimateSubject(workID string, n int) string {
	if n <= 1 {
		return workID
	}
	return workID + "#" + strconv.Itoa(n)
}

// EstimateSchema is the canonical JSON schema of an estimate record.
const EstimateSchema = "large_work.estimate.v1"

// EstimatorVersion identifies the signal definitions a record used, so
// shadow data from different definitions is never mixed silently.
// Version 2: signals 1 and 3 measure the manifest scope only, and the
// greenfield scaffold measurement applies only inside the F27 bounds.
// Version 3: the manifest scope includes agentic: off Projects (F64),
// so their records no longer read as "no manifest".
const EstimatorVersion = "3"

// EstimateInput is everything the estimator may look at. It is loaded by
// the planner before any model call; nothing is fetched here. The
// lockfile module names are passed in by the caller, so this file
// imports no network, model or teb package.
type EstimateInput struct {
	CaseID     domain.ID
	WorkID     domain.ID
	Revision   string
	Repository string
	Commit     string
	Title      string
	Body       string
	Tree       []repoworkspace.TreeEntry

	// ManifestPresent distinguishes "no verified manifest binds the
	// repository" (no manifest constraint) from a manifest whose scope
	// lists are empty (nothing is in scope).
	ManifestPresent         bool
	ManifestAllowedPaths    []string
	ManifestAllowedPrefixes []string
	PipelinePaths           []string
	Greenfield              bool

	GroundingAllowedPaths    []string
	GroundingAllowedPrefixes []string
	GroundingGreenfield      bool
	PinnedPaths              []string
	ContextBytes             int

	RegistryMode    string
	Modules         map[string]bool
	ModulesError    string
	MaxChangedPaths int
	MaxDiffBytes    int
}

// PathList is a bounded path list: at most 64 entries, with the total.
type PathList struct {
	Paths []string `json:"paths"`
	Total int      `json:"total"`
}

func makePathList(paths []string) PathList {
	sorted := slices.Clone(paths)
	slices.Sort(sorted)
	sorted = slices.Compact(sorted)
	total := len(sorted)
	if len(sorted) > 64 {
		sorted = sorted[:64]
	}
	if sorted == nil {
		sorted = []string{}
	}
	return PathList{Paths: sorted, Total: total}
}

// EstimateSignals are the recorded signals of F58a Part 1. Signals with
// an existing hard limit can fire a reason; the rest are calibration
// data recorded without a threshold.
type EstimateSignals struct {
	ScopeFiles          int       `json:"scope_files"`
	ScopeBytes          int64     `json:"scope_bytes"`
	NamedPaths          PathList  `json:"named_paths"`
	NamedAreas          int       `json:"named_areas"`
	NamedOutsideScope   *PathList `json:"named_outside_scope,omitempty"`
	GroundingFiles      int       `json:"grounding_files"`
	GroundingBytes      int64     `json:"grounding_bytes"`
	GroundingOverflow   bool      `json:"grounding_overflow"`
	MissingPinned       PathList  `json:"missing_pinned"`
	PathCount           int       `json:"path_count"`
	PathLimit           int       `json:"path_limit"`
	PathsOverLimit      bool      `json:"paths_over_limit"`
	NamedBytes          int64     `json:"named_bytes"`
	ByteLimit           int       `json:"byte_limit"`
	LockfilesOverLimit  PathList  `json:"lockfiles_over_limit"`
	DepsNamed           PathList  `json:"deps_named"`
	RegistryMode        string    `json:"registry_mode"`
	ModulesKnown        bool      `json:"modules_known"`
	ModulesCount        int       `json:"modules_count"`
	ModulesError        string    `json:"modules_error,omitempty"`
	Greenfield          bool      `json:"greenfield"`
	GroundingGreenfield bool      `json:"grounding_greenfield"`
	TokensTruncated     bool      `json:"tokens_truncated,omitempty"`
}

// EstimateReason is one fired hard-limit signal, with the value and the
// threshold it crossed.
type EstimateReason struct {
	Signal    string `json:"signal"`
	Value     int64  `json:"value"`
	Threshold int64  `json:"threshold"`
}

// EstimateRecord is one shadow estimate. Mode is always "shadow" in
// Part 1: the record holds nothing.
type EstimateRecord struct {
	Schema           string           `json:"schema"`
	EstimatorVersion string           `json:"estimator_version"`
	Mode             string           `json:"mode"`
	CaseID           domain.ID        `json:"case_id"`
	WorkID           domain.ID        `json:"work_id"`
	Revision         string           `json:"revision"`
	Repository       string           `json:"repository"`
	Commit           string           `json:"commit"`
	ScopeHash        string           `json:"scope_hash"`
	Signals          EstimateSignals  `json:"signals"`
	Verdict          string           `json:"verdict"`
	Reasons          []EstimateReason `json:"reasons"`
	FailedSignal     string           `json:"failed_signal,omitempty"`
	Error            string           `json:"error,omitempty"`
}

func emptySignals() EstimateSignals {
	return EstimateSignals{
		NamedPaths:         makePathList(nil),
		MissingPinned:      makePathList(nil),
		LockfilesOverLimit: makePathList(nil),
		DepsNamed:          makePathList(nil),
		RegistryMode:       "none",
	}
}

// UnknownEstimateRecord records that a signal could not be computed.
// In shadow mode planning continues; the gap counts against the exit
// criteria instead of looking like agreement.
func UnknownEstimateRecord(caseID, workID domain.ID, revision, repository, commit, failedSignal string, err error) EstimateRecord {
	record := EstimateRecord{
		Schema: EstimateSchema, EstimatorVersion: EstimatorVersion, Mode: "shadow",
		CaseID: caseID, WorkID: workID, Revision: revision, Repository: repository,
		Commit: commit, Signals: emptySignals(), Verdict: "unknown", Reasons: []EstimateReason{},
		FailedSignal: failedSignal,
	}
	if err != nil {
		record.Error = err.Error()
	}
	return record
}

// Canonical returns the record's deterministic JSON bytes. Identical
// inputs give identical bytes, which is what lets plan repair reuse the
// stored record by content hash.
func (r EstimateRecord) Canonical() ([]byte, error) {
	if r.Schema != EstimateSchema || r.Mode != "shadow" ||
		(r.Verdict != "small" && r.Verdict != "large" && r.Verdict != "unknown") {
		return nil, errors.New("invalid estimate record identity or verdict")
	}
	if r.Reasons == nil {
		r.Reasons = []EstimateReason{}
	}
	slices.SortFunc(r.Reasons, func(a, b EstimateReason) int {
		if a.Signal != b.Signal {
			return strings.Compare(a.Signal, b.Signal)
		}
		return int(a.Threshold - b.Threshold)
	})
	return json.Marshal(r)
}

func estimateScopeHash(input EstimateInput) string {
	sorted := func(values []string) []string {
		out := slices.Clone(values)
		slices.Sort(out)
		if out == nil {
			out = []string{}
		}
		return out
	}
	raw, _ := json.Marshal(struct {
		Commit                  string   `json:"commit"`
		ManifestPresent         bool     `json:"manifest_present"`
		ManifestAllowedPaths    []string `json:"manifest_allowed_paths"`
		ManifestAllowedPrefixes []string `json:"manifest_allowed_prefixes"`
		PipelinePaths           []string `json:"pipeline_paths"`
		Greenfield              bool     `json:"greenfield"`
		GroundingAllowedPaths   []string `json:"grounding_allowed_paths"`
		GroundingPrefixes       []string `json:"grounding_allowed_prefixes"`
		GroundingGreenfield     bool     `json:"grounding_greenfield"`
		PinnedPaths             []string `json:"pinned_paths"`
		ContextBytes            int      `json:"context_bytes"`
		RegistryMode            string   `json:"registry_mode"`
		MaxChangedPaths         int      `json:"max_changed_paths"`
		MaxDiffBytes            int      `json:"max_diff_bytes"`
	}{
		input.Commit, input.ManifestPresent,
		sorted(input.ManifestAllowedPaths), sorted(input.ManifestAllowedPrefixes),
		sorted(input.PipelinePaths), input.Greenfield,
		sorted(input.GroundingAllowedPaths), sorted(input.GroundingAllowedPrefixes),
		input.GroundingGreenfield, sorted(input.PinnedPaths), input.ContextBytes,
		input.RegistryMode, input.MaxChangedPaths, input.MaxDiffBytes,
	})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// issueTokens splits untrusted issue text into candidate path tokens.
// Nothing in the text is executed or obeyed; tokens are only compared
// with tree paths, exactly and case-sensitively.
// maxIssueTokens bounds the token scan; a longer issue is truncated
// and the record says so, instead of the scan growing with the text.
const maxIssueTokens = 8192

func issueTokens(title, body string) ([]string, bool) {
	fields := strings.FieldsFunc(title+"\n"+body, func(r rune) bool {
		switch r {
		case ' ', '\t', '\n', '\r', '`', '"', '\'', '(', ')', '[', ']', '{', '}', '<', '>', '|', ',', ';':
			return true
		}
		return false
	})
	seen := map[string]bool{}
	var out []string
	for _, field := range fields {
		token := strings.TrimRight(field, ".:;!?")
		token = strings.TrimSuffix(token, "/")
		if token == "" || seen[token] {
			continue
		}
		if len(out) >= maxIssueTokens {
			return out, true
		}
		seen[token] = true
		out = append(out, token)
	}
	return out, false
}

// EstimateLargeWork classifies one case from the recorded signals. The
// Part 1 rule: large when signal 3, 4, 5 or lockfile_over_limit fires
// against an existing hard limit, else small. It never holds, fails or
// changes anything; the caller records the verdict as evidence.
func EstimateLargeWork(input EstimateInput) EstimateRecord {
	record := EstimateRecord{
		Schema: EstimateSchema, EstimatorVersion: EstimatorVersion, Mode: "shadow",
		CaseID: input.CaseID, WorkID: input.WorkID, Revision: input.Revision,
		Repository: input.Repository, Commit: input.Commit,
		ScopeHash: estimateScopeHash(input), Signals: emptySignals(),
		Verdict: "small", Reasons: []EstimateReason{},
	}
	signals := &record.Signals
	signals.Greenfield = input.Greenfield
	signals.GroundingGreenfield = input.GroundingGreenfield
	signals.RegistryMode = input.RegistryMode
	signals.ModulesError = input.ModulesError
	signals.ModulesKnown = input.Modules != nil && input.ModulesError == ""
	signals.ModulesCount = len(input.Modules)

	// Signals 1 and 3 measure the manifest scope: allowed_prefixes
	// union allowed_paths, minus pipeline paths (a greenfield manifest
	// replaces that part, spec §7 item 1, so every non-pipeline path
	// is in scope). The grounding flags narrow signal 4 only; they
	// must not shrink the manifest scope, or a file the manifest
	// allows reads as outside scope merely because this run's
	// grounding contract did not pin it.
	manifestScope := func(p string) bool {
		if repoworkspace.IsProtectedPipelinePath(p, input.PipelinePaths) {
			return false
		}
		if !input.ManifestPresent {
			return true
		}
		manifest := &AgenticConfig{
			AllowedPaths: input.ManifestAllowedPaths, AllowedPrefixes: input.ManifestAllowedPrefixes,
			Greenfield: input.Greenfield,
		}
		return inManifestScope(p, manifest)
	}
	// Signal 4 measures the grounding selection planning will really
	// capture: the grounding prefixes or exact paths when configured,
	// else the manifest scope (the outgrown-greenfield fallback picks
	// from the manifest lists the same way).
	groundingScope := func(p string) bool {
		if repoworkspace.IsProtectedPipelinePath(p, input.PipelinePaths) {
			return false
		}
		if len(input.GroundingAllowedPrefixes) > 0 {
			return slices.ContainsFunc(input.GroundingAllowedPrefixes, func(prefix string) bool { return prefixCovers(prefix, p) })
		}
		if len(input.GroundingAllowedPaths) > 0 {
			return slices.Contains(input.GroundingAllowedPaths, p)
		}
		return manifestScope(p)
	}

	byPath := map[string]repoworkspace.TreeEntry{}
	directories := map[string]bool{}
	for _, entry := range input.Tree {
		byPath[entry.Path] = entry
		for dir := path.Dir(entry.Path); dir != "." && dir != "/"; dir = path.Dir(dir) {
			directories[dir] = true
		}
		if entry.Regular && manifestScope(entry.Path) {
			signals.ScopeFiles++
			if entry.Size > 0 {
				signals.ScopeBytes += entry.Size
			}
		}
	}

	tokens, truncated := issueTokens(input.Title, input.Body)
	signals.TokensTruncated = truncated
	var named []string
	areas := map[string]bool{}
	for _, token := range tokens {
		if _, isFile := byPath[token]; isFile {
			named = append(named, token)
			areas[path.Dir(token)] = true
		} else if directories[token] {
			named = append(named, token)
			areas[token] = true
		}
	}
	signals.NamedPaths = makePathList(named)
	signals.NamedAreas = len(areas)

	// Distinct regular files the issue names, directly or through a
	// named directory.
	namedSet := map[string]bool{}
	for _, name := range named {
		namedSet[name] = true
	}
	namedFiles := map[string]bool{}
	for _, entry := range input.Tree {
		if !entry.Regular {
			continue
		}
		if namedSet[entry.Path] {
			namedFiles[entry.Path] = true
			continue
		}
		for dir := path.Dir(entry.Path); dir != "." && dir != "/"; dir = path.Dir(dir) {
			if namedSet[dir] {
				namedFiles[entry.Path] = true
				break
			}
		}
	}
	for p := range namedFiles {
		if size := byPath[p].Size; size > 0 {
			signals.NamedBytes += size
		}
	}

	if !input.Greenfield {
		inScopeDirs := map[string]bool{}
		for _, entry := range input.Tree {
			if entry.Regular && manifestScope(entry.Path) {
				for dir := path.Dir(entry.Path); dir != "." && dir != "/"; dir = path.Dir(dir) {
					inScopeDirs[dir] = true
				}
			}
		}
		var outside []string
		for _, name := range named {
			if _, isFile := byPath[name]; isFile {
				if !manifestScope(name) {
					outside = append(outside, name)
				}
				continue
			}
			if !inScopeDirs[name] {
				outside = append(outside, name)
			}
		}
		list := makePathList(outside)
		signals.NamedOutsideScope = &list
		if list.Total > 0 {
			record.Reasons = append(record.Reasons, EstimateReason{
				Signal: "named_outside_scope", Value: int64(list.Total), Threshold: 0,
			})
		}
	}

	budget := input.ContextBytes
	if budget <= 0 || budget > repoworkspace.MaxContextBytes {
		budget = repoworkspace.MaxContextBytes
	}
	// The F27 scaffold measurement applies only while the greenfield
	// grounding contract actually does: the manifest marks the
	// repository greenfield, this run grounds greenfield, and the
	// tree is still inside the scaffold bounds Capture pins (at most
	// MaxFiles entries, regular contents within the byte budget). A
	// greenfield repository that has outgrown the scaffold falls back
	// to normal grounding in the planner, so signal 4 measures that
	// normal selection instead of making every issue large by tree
	// size alone; the same holds when normal grounding was configured
	// for a greenfield manifest.
	var treeBytes int64
	for _, entry := range input.Tree {
		if entry.Regular && entry.Size > 0 {
			treeBytes += entry.Size
		}
	}
	scaffold := input.Greenfield && input.GroundingGreenfield &&
		len(input.Tree) <= repoworkspace.MaxFiles && treeBytes <= int64(budget)
	if scaffold {
		signals.GroundingFiles = len(input.Tree)
		signals.GroundingBytes = treeBytes
	} else {
		grounding := map[string]bool{}
		var missing []string
		for _, pinned := range input.PinnedPaths {
			if _, ok := byPath[pinned]; ok {
				grounding[pinned] = true
			} else {
				missing = append(missing, pinned)
				grounding[pinned] = true
			}
		}
		signals.MissingPinned = makePathList(missing)
		for p := range namedFiles {
			if groundingScope(p) {
				grounding[p] = true
			}
		}
		signals.GroundingFiles = len(grounding)
		for p := range grounding {
			if size := byPath[p].Size; size > 0 {
				signals.GroundingBytes += size
			}
		}
	}
	if signals.GroundingFiles > repoworkspace.MaxFiles {
		signals.GroundingOverflow = true
		record.Reasons = append(record.Reasons, EstimateReason{
			Signal: "grounding_overflow", Value: int64(signals.GroundingFiles), Threshold: repoworkspace.MaxFiles,
		})
	}
	if signals.GroundingBytes > int64(budget) {
		signals.GroundingOverflow = true
		record.Reasons = append(record.Reasons, EstimateReason{
			Signal: "grounding_overflow", Value: signals.GroundingBytes, Threshold: int64(budget),
		})
	}

	// The shared implement/review path limit (F26), narrowed by the
	// manifest when it sets a smaller one, the way candidateLimits
	// applies it; the 64-path selection cap is the same constant.
	signals.PathLimit = repoworkspace.MaxCandidatePaths
	if input.MaxChangedPaths > 0 && input.MaxChangedPaths < signals.PathLimit {
		signals.PathLimit = input.MaxChangedPaths
	}
	signals.ByteLimit = repoworkspace.MaxCandidateBytes
	if input.MaxDiffBytes > 0 {
		signals.ByteLimit = input.MaxDiffBytes
	}
	signals.PathCount = len(namedFiles)
	if signals.PathCount > signals.PathLimit {
		signals.PathsOverLimit = true
		record.Reasons = append(record.Reasons, EstimateReason{
			Signal: "paths_over_limit", Value: int64(signals.PathCount), Threshold: int64(signals.PathLimit),
		})
	}

	var lockfiles []string
	var largestLockfile int64
	for _, name := range []string{"go.mod", "go.sum", "package-lock.json"} {
		if entry, ok := byPath[name]; ok && entry.Regular && entry.Size > repoworkspace.MaxLockfileBytes {
			lockfiles = append(lockfiles, name)
			largestLockfile = max(largestLockfile, entry.Size)
		}
	}
	signals.LockfilesOverLimit = makePathList(lockfiles)
	if len(lockfiles) > 0 {
		record.Reasons = append(record.Reasons, EstimateReason{
			Signal: "lockfile_over_limit", Value: largestLockfile, Threshold: repoworkspace.MaxLockfileBytes,
		})
	}

	var deps []string
	for _, token := range tokens {
		if _, isManifest := repoworkspace.LookupDependencyManifest(token); isManifest || input.Modules[token] {
			deps = append(deps, token)
		}
	}
	signals.DepsNamed = makePathList(deps)

	if len(record.Reasons) > 0 {
		record.Verdict = "large"
	}
	return record
}
