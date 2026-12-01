package repoworkspace

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/SofiaFlux/summa42/internal/texthygiene"
)

const (
	maxCheckpointMessages     = 64
	maxCheckpointMessageBytes = 512
)

func extractSanitizedCommitMessages(ctx context.Context, timeout time.Duration, repoDir, baseSHA, tipSHA string) ([]string, error) {
	raw, err := runSafeGit(ctx, timeout, repoDir, "log", "--reverse", "--format=%s%x00", baseSHA+".."+tipSHA)
	if err != nil {
		return nil, fmt.Errorf("read checkpoint commit messages: %w", err)
	}
	trimmed := bytes.TrimSuffix(raw, []byte{0})
	if len(trimmed) == 0 {
		return nil, nil
	}
	parts := bytes.Split(trimmed, []byte{0})
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if len(out) >= maxCheckpointMessages {
			break
		}
		if !utf8.Valid(p) {
			return nil, errors.New("checkpoint commit message is not valid UTF-8")
		}
		msg := strings.TrimSpace(string(p))
		if msg == "" {
			continue
		}
		if err := texthygiene.Check("checkpoint commit message", msg); err != nil {
			return nil, err
		}
		if len(msg) > maxCheckpointMessageBytes {
			msg = msg[:maxCheckpointMessageBytes]
		}
		out = append(out, msg)
	}
	return out, nil
}

// CreateCleanCheckpointBundle exports baseSHA..tipSHA from a verified Box repo
// into an isolated Git bundle byte slice suitable for checkpoint evidence storage.
func CreateCleanCheckpointBundle(ctx context.Context, repoDir, baseSHA, tipSHA string) ([]byte, error) {
	if ctx == nil {
		return nil, errors.New("checkpoint bundle context is required")
	}
	if !FullCommit(baseSHA) || !FullCommit(tipSHA) {
		return nil, errors.New("CreateCleanCheckpointBundle requires full base and tip commits")
	}
	tmpDir, err := os.MkdirTemp("", "s42-cp-bundle-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmpDir)

	headRaw, err := runSafeGit(ctx, defaultGitTimeout, repoDir, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return nil, fmt.Errorf("resolve checkpoint repo HEAD: %w", err)
	}
	if strings.TrimSpace(string(headRaw)) != tipSHA {
		if _, err := runSafeGit(ctx, defaultGitTimeout, repoDir, "checkout", "-q", "--detach", tipSHA); err != nil {
			return nil, fmt.Errorf("checkout checkpoint tip %s: %w", tipSHA, err)
		}
	}

	bundlePath := filepath.Join(tmpDir, "checkpoint.bundle")
	if _, err := runSafeGit(ctx, defaultGitTimeout, repoDir, "bundle", "create", bundlePath, baseSHA+"..HEAD"); err != nil {
		return nil, fmt.Errorf("create clean checkpoint bundle: %w", err)
	}
	info, err := os.Lstat(bundlePath)
	if err != nil {
		return nil, err
	}
	if info.Size() == 0 || info.Size() > defaultMaxBundleBytes {
		return nil, fmt.Errorf("checkpoint bundle size %d out of bounds", info.Size())
	}
	return os.ReadFile(bundlePath)
}

// PrepareAgentCheckoutFromCheckpoint initializes a clean agent checkout at cfg.Commit
// via PrepareAgentCheckout and advances it solely with a Box-verified checkpoint bundle
// and sanitized commit messages (never copying tainted .git config, hooks, or harness files).
func PrepareAgentCheckoutFromCheckpoint(ctx context.Context, cfg Config, destination string, bundleBytes []byte, commitMessages []string) (Snapshot, string, error) {
	snap, err := PrepareAgentCheckout(ctx, cfg, destination)
	if err != nil {
		return Snapshot{}, "", err
	}
	if len(bundleBytes) == 0 {
		return snap, cfg.Commit, nil
	}

	tmpDir, err := os.MkdirTemp("", "s42-cp-resume-")
	if err != nil {
		return Snapshot{}, "", err
	}
	defer os.RemoveAll(tmpDir)

	bundlePath := filepath.Join(tmpDir, "resume.bundle")
	if err := os.WriteFile(bundlePath, bundleBytes, 0o600); err != nil {
		return Snapshot{}, "", err
	}
	if _, err := runSafeGit(ctx, defaultGitTimeout, destination, "bundle", "verify", bundlePath); err != nil {
		return Snapshot{}, "", fmt.Errorf("verify resume checkpoint bundle: %w", err)
	}
	if _, err := runSafeGit(ctx, defaultGitTimeout, destination, "fetch", "--no-tags", "--no-recurse-submodules", bundlePath, "HEAD:refs/s42/checkpoint"); err != nil {
		return Snapshot{}, "", fmt.Errorf("fetch resume checkpoint bundle: %w", err)
	}
	cpTipRaw, err := runSafeGit(ctx, defaultGitTimeout, destination, "rev-parse", "--verify", "refs/s42/checkpoint^{commit}")
	if err != nil {
		return Snapshot{}, "", err
	}
	cpTip := strings.TrimSpace(string(cpTipRaw))
	if err := CheckTreeHygiene(ctx, destination, cfg.Commit, cpTip); err != nil {
		return Snapshot{}, "", err
	}
	treeRaw, err := runSafeGit(ctx, defaultGitTimeout, destination, "rev-parse", cpTip+"^{tree}")
	if err != nil {
		return Snapshot{}, "", err
	}

	cleanedMsgs := make([]string, 0, len(commitMessages))
	for _, m := range commitMessages {
		m = strings.TrimSpace(m)
		if m == "" {
			continue
		}
		if err := texthygiene.Check("resume checkpoint message", m); err != nil {
			return Snapshot{}, "", err
		}
		cleanedMsgs = append(cleanedMsgs, m)
	}
	commitMsg := "Resume from verified checkpoint"
	if len(cleanedMsgs) > 0 {
		commitMsg = "Resume from verified checkpoint\n\n" + strings.Join(cleanedMsgs, "\n")
	}

	newHeadRaw, err := runSafeGitWithEnv(ctx, defaultGitTimeout, destination, []string{
		"GIT_AUTHOR_NAME=Agent",
		"GIT_AUTHOR_EMAIL=agent@local.invalid",
		"GIT_COMMITTER_NAME=Agent",
		"GIT_COMMITTER_EMAIL=agent@local.invalid",
	}, "commit-tree", strings.TrimSpace(string(treeRaw)), "-p", cfg.Commit, "-m", commitMsg)
	if err != nil {
		return Snapshot{}, "", fmt.Errorf("materialize resumed checkpoint commit: %w", err)
	}
	newHead := strings.TrimSpace(string(newHeadRaw))
	if _, err := runSafeGit(ctx, defaultGitTimeout, destination, "reset", "--hard", "-q", newHead); err != nil {
		return Snapshot{}, "", err
	}
	_, _ = runSafeGit(ctx, defaultGitTimeout, destination, "update-ref", "-d", "refs/s42/checkpoint")
	return snap, newHead, nil
}
