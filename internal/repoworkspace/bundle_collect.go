package repoworkspace

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/SofiaFlux/summa42/internal/texthygiene"
)

const (
	defaultMaxBundleBytes   int64 = 64 << 20
	defaultMaxBundleObjects int   = 10000
	defaultMaxBlobBytes     int   = MaxContextBytes
	defaultGitTimeout             = 60 * time.Second
)

// CollectBundleOptions controls host-side verification and Box-side Candidate construction
// from an exported Step-2 /out/candidate.bundle.
type CollectBundleOptions struct {
	SourceRepo           string
	BaseSHA              string
	ExportDir            string
	WorkRepoDir          string
	AllowedPaths         []string
	AllowedPrefixes      []string
	ExtraPipelinePaths   []string
	AllowExecutableEdits bool
	Greenfield           bool
	MaxBundleSize        int64
	MaxObjects           int
	MaxBlobBytes         int
	CommandTimeout       time.Duration
}

// CollectBundleResult holds the verified Box-built single-parent Candidate and size summary.
type CollectBundleResult struct {
	Candidate      Candidate `json:"candidate"`
	TipSHA         string    `json:"tip_sha"`
	ChangedPaths   []string  `json:"changed_paths"`
	CommitMessages []string  `json:"commit_messages,omitempty"`
	TotalDiffBytes int       `json:"total_diff_bytes"`
	Oversized      bool      `json:"oversized"`
}

// CheckTreeHygiene checks every changed file between baseSHA and tipSHA for path
// hygiene and newly introduced invisible/bidirectional runes.
func CheckTreeHygiene(ctx context.Context, dir, baseSHA, tipSHA string) error {
	if !FullCommit(baseSHA) || !FullCommit(tipSHA) {
		return errors.New("CheckTreeHygiene requires full commits")
	}
	rawNames, err := runSafeGit(ctx, defaultGitTimeout, dir, "diff", "--no-ext-diff", "--no-textconv", "--no-renames", "--name-only", "-z", baseSHA, tipSHA, "--")
	if err != nil {
		return fmt.Errorf("list changed paths for hygiene: %w", err)
	}
	trimmed := strings.TrimSuffix(string(rawNames), "\x00")
	if trimmed == "" {
		return nil
	}
	for _, p := range strings.Split(trimmed, "\x00") {
		if err := texthygiene.Check("path of an edit", p); err != nil {
			return err
		}
		candFile, err := ReadFile(ctx, dir, tipSHA, p, MaxContextBytes)
		if err != nil {
			if strings.Contains(err.Error(), "not found") || strings.Contains(err.Error(), "bad file") || strings.Contains(err.Error(), "does not exist") {
				continue // Deleted file
			}
			// Check ls-tree to confirm deletion vs unreadable blob.
			entry, lsErr := runSafeGit(ctx, defaultGitTimeout, dir, "ls-tree", "-z", tipSHA, "--", p)
			if lsErr == nil && len(entry) == 0 {
				continue
			}
			return err
		}
		have := texthygiene.HiddenRunes(candFile.Content)
		if len(have) == 0 {
			continue
		}
		baseEntry, err := runSafeGit(ctx, defaultGitTimeout, dir, "ls-tree", "-z", baseSHA, "--", p)
		if err != nil {
			return err
		}
		if len(baseEntry) == 0 {
			if err := texthygiene.Check("edit "+strconv.Quote(p), candFile.Content); err != nil {
				return err
			}
			continue
		}
		baseFile, err := ReadFile(ctx, dir, baseSHA, p, MaxContextBytes)
		if err != nil {
			return fmt.Errorf("cannot read base version of %s: %w", strconv.Quote(p), err)
		}
		allowed := texthygiene.HiddenRunes(baseFile.Content)
		for r, n := range have {
			if n > allowed[r] {
				return fmt.Errorf("edit %s contains hidden content: U+%04X appears %d times, base has %d", strconv.Quote(p), r, n, allowed[r])
			}
		}
	}
	return nil
}

// CollectBundleCandidate safely opens candidate.bundle via O_NOFOLLOW|O_NONBLOCK, copies it
// into Box scratch storage, verifies header + fsck + linear history + tree diff + hygiene,
// and collapses the result into a single Box-authored Candidate commit on BaseSHA.
func CollectBundleCandidate(ctx context.Context, opts CollectBundleOptions) (CollectBundleResult, error) {
	if ctx == nil {
		return CollectBundleResult{}, errors.New("collection context is required")
	}
	opts.SourceRepo = strings.TrimSpace(opts.SourceRepo)
	opts.BaseSHA = strings.TrimSpace(opts.BaseSHA)
	opts.ExportDir = strings.TrimSpace(opts.ExportDir)
	opts.WorkRepoDir = strings.TrimSpace(opts.WorkRepoDir)
	if !filepath.IsAbs(opts.SourceRepo) || !FullCommit(opts.BaseSHA) || opts.ExportDir == "" || opts.WorkRepoDir == "" {
		return CollectBundleResult{}, errors.New("source_repo (abs), full base_sha, export_dir, and work_repo_dir are required")
	}
	if opts.MaxBundleSize <= 0 {
		opts.MaxBundleSize = defaultMaxBundleBytes
	}
	if opts.MaxObjects <= 0 {
		opts.MaxObjects = defaultMaxBundleObjects
	}
	if opts.MaxBlobBytes <= 0 {
		opts.MaxBlobBytes = defaultMaxBlobBytes
	}
	if opts.CommandTimeout <= 0 {
		opts.CommandTimeout = defaultGitTimeout
	}

	scratchDir, err := os.MkdirTemp("", "s42-bundle-scratch-")
	if err != nil {
		return CollectBundleResult{}, fmt.Errorf("create bundle scratch dir: %w", err)
	}
	defer os.RemoveAll(scratchDir)

	bundleCopyPath := filepath.Join(scratchDir, "candidate.bundle")
	if err := copyBundleSafely(filepath.Join(opts.ExportDir, "candidate.bundle"), bundleCopyPath, opts.MaxBundleSize); err != nil {
		return CollectBundleResult{}, err
	}

	if err := os.RemoveAll(opts.WorkRepoDir); err != nil {
		return CollectBundleResult{}, err
	}
	if err := os.MkdirAll(opts.WorkRepoDir, 0o755); err != nil {
		return CollectBundleResult{}, err
	}
	if _, err := runSafeGit(ctx, opts.CommandTimeout, opts.WorkRepoDir, "init", "-q"); err != nil {
		return CollectBundleResult{}, fmt.Errorf("init Box collection repo: %w", err)
	}
	if _, err := runSafeGit(ctx, opts.CommandTimeout, opts.WorkRepoDir, "fetch", "--no-tags", "--no-recurse-submodules", opts.SourceRepo, opts.BaseSHA); err != nil {
		return CollectBundleResult{}, fmt.Errorf("seed collection repo with base commit: %w", err)
	}
	if _, err := runSafeGit(ctx, opts.CommandTimeout, opts.WorkRepoDir, "update-ref", "refs/heads/base", opts.BaseSHA); err != nil {
		return CollectBundleResult{}, err
	}
	if _, err := runSafeGit(ctx, opts.CommandTimeout, opts.WorkRepoDir, "checkout", "-q", "--detach", opts.BaseSHA); err != nil {
		return CollectBundleResult{}, err
	}
	if _, err := runSafeGit(ctx, opts.CommandTimeout, opts.WorkRepoDir, "bundle", "verify", bundleCopyPath); err != nil {
		return CollectBundleResult{}, fmt.Errorf("bundle verification failed: %w", err)
	}
	if _, err := runSafeGit(ctx, opts.CommandTimeout, opts.WorkRepoDir, "fetch", "--no-tags", "--no-recurse-submodules", bundleCopyPath, "HEAD:refs/untrusted/tip"); err != nil {
		return CollectBundleResult{}, fmt.Errorf("fetch bundle HEAD failed: %w", err)
	}

	tipRaw, err := runSafeGit(ctx, opts.CommandTimeout, opts.WorkRepoDir, "rev-parse", "--verify", "refs/untrusted/tip^{commit}")
	if err != nil {
		return CollectBundleResult{}, fmt.Errorf("resolve untrusted tip commit: %w", err)
	}
	tipSHA := strings.TrimSpace(string(tipRaw))
	if _, err := runSafeGit(ctx, opts.CommandTimeout, opts.WorkRepoDir, "merge-base", "--is-ancestor", opts.BaseSHA, tipSHA); err != nil {
		return CollectBundleResult{}, errors.New("bundle tip does not descend from base commit")
	}
	mergeCountRaw, err := runSafeGit(ctx, opts.CommandTimeout, opts.WorkRepoDir, "rev-list", "--merges", "--count", opts.BaseSHA+".."+tipSHA)
	if err != nil {
		return CollectBundleResult{}, err
	}
	if merges, _ := strconv.Atoi(strings.TrimSpace(string(mergeCountRaw))); merges != 0 {
		return CollectBundleResult{}, fmt.Errorf("bundle history must be linear; found %d merge commits", merges)
	}
	objCountRaw, err := runSafeGit(ctx, opts.CommandTimeout, opts.WorkRepoDir, "rev-list", "--count", "--objects", opts.BaseSHA+".."+tipSHA)
	if err != nil {
		return CollectBundleResult{}, err
	}
	if objCount, _ := strconv.Atoi(strings.TrimSpace(string(objCountRaw))); objCount > opts.MaxObjects {
		return CollectBundleResult{}, fmt.Errorf("bundle object count %d exceeds cap %d", objCount, opts.MaxObjects)
	}

	if _, err := runSafeGit(ctx, opts.CommandTimeout, opts.WorkRepoDir,
		"-c", "fsck.zeroPaddedFilemode=error",
		"-c", "fsck.gitmodulesSymlink=error",
		"-c", "fsck.badName=error",
		"-c", "fsck.duplicateEntries=error",
		"fsck", "--strict", "--full",
	); err != nil {
		return CollectBundleResult{}, fmt.Errorf("strict git fsck failed: %w", err)
	}

	changedPaths, totalDiffBytes, err := inspectCollectedDiffTree(ctx, opts, tipSHA)
	if err != nil {
		return CollectBundleResult{}, err
	}
	if err := CheckTreeHygiene(ctx, opts.WorkRepoDir, opts.BaseSHA, tipSHA); err != nil {
		return CollectBundleResult{}, err
	}
	commitMessages, err := extractSanitizedCommitMessages(ctx, opts.CommandTimeout, opts.WorkRepoDir, opts.BaseSHA, tipSHA)
	if err != nil {
		return CollectBundleResult{}, err
	}

	tipTreeRaw, err := runSafeGit(ctx, opts.CommandTimeout, opts.WorkRepoDir, "rev-parse", tipSHA+"^{tree}")
	if err != nil {
		return CollectBundleResult{}, err
	}
	candRaw, err := runSafeGitWithEnv(ctx, opts.CommandTimeout, opts.WorkRepoDir, []string{
		"GIT_AUTHOR_NAME=Summa42",
		"GIT_AUTHOR_EMAIL=summa42@localhost.invalid",
		"GIT_COMMITTER_NAME=Summa42",
		"GIT_COMMITTER_EMAIL=summa42@localhost.invalid",
	}, "commit-tree", strings.TrimSpace(string(tipTreeRaw)), "-p", opts.BaseSHA, "-m", "Prepare agentic implementation candidate")
	if err != nil {
		return CollectBundleResult{}, fmt.Errorf("build Box candidate commit: %w", err)
	}
	candSHA := strings.TrimSpace(string(candRaw))
	if _, err := runSafeGit(ctx, opts.CommandTimeout, opts.WorkRepoDir, "reset", "--hard", "-q", candSHA); err != nil {
		return CollectBundleResult{}, err
	}
	if _, err := runSafeGit(ctx, opts.CommandTimeout, opts.WorkRepoDir, "update-ref", "-d", "refs/untrusted/tip"); err != nil {
		return CollectBundleResult{}, err
	}

	cand, err := inspectCandidate(ctx, opts.WorkRepoDir, opts.BaseSHA, candSHA)
	if err != nil {
		return CollectBundleResult{}, err
	}
	return CollectBundleResult{
		Candidate:      cand,
		TipSHA:         tipSHA,
		ChangedPaths:   changedPaths,
		CommitMessages: commitMessages,
		TotalDiffBytes: totalDiffBytes,
		Oversized:      len(changedPaths) > MaxExportPaths || totalDiffBytes > MaxContextBytes,
	}, nil
}

func copyBundleSafely(srcPath, dstPath string, maxBytes int64) error {
	fd, err := syscall.Open(srcPath, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return fmt.Errorf("open bundle safely: %w", err)
	}
	src := os.NewFile(uintptr(fd), srcPath)
	defer src.Close()

	info, err := src.Stat()
	if err != nil {
		return fmt.Errorf("stat bundle fd: %w", err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("bundle %s is not a regular file (mode=%s)", srcPath, info.Mode())
	}
	// A hardlinked bundle (nlink > 1) aliases an inode outside /out —
	// e.g. a workspace file the agent linked in — so its contents are
	// not solely the export container's product. Refuse it (F12);
	// the check runs on the already-open fd, so it cannot race a
	// path swap.
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Nlink != 1 {
		return fmt.Errorf("bundle %s must have exactly one hard link (nlink check failed)", srcPath)
	}
	if info.Size() == 0 || info.Size() > maxBytes {
		return fmt.Errorf("bundle size %d out of allowed bounds (1..%d)", info.Size(), maxBytes)
	}

	dst, err := os.OpenFile(dstPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	n, copyErr := io.Copy(dst, io.LimitReader(src, maxBytes+1))
	closeErr := dst.Close()
	if copyErr != nil {
		return fmt.Errorf("copy bundle: %w", copyErr)
	}
	if closeErr != nil {
		return closeErr
	}
	if n == 0 || n > maxBytes {
		return fmt.Errorf("copied bundle bytes %d exceeded limit %d", n, maxBytes)
	}

	headFile, err := os.Open(dstPath)
	if err != nil {
		return err
	}
	defer headFile.Close()
	var hdr [32]byte
	hn, _ := headFile.Read(hdr[:])
	header := string(hdr[:hn])
	if !strings.HasPrefix(header, "# v2 git bundle\n") && !strings.HasPrefix(header, "# v3 git bundle\n") {
		return errors.New("bundle missing valid '# v2 git bundle' or '# v3 git bundle' header")
	}
	return nil
}

func inspectCollectedDiffTree(ctx context.Context, opts CollectBundleOptions, tipSHA string) ([]string, int, error) {
	rawDiff, err := runSafeGit(ctx, opts.CommandTimeout, opts.WorkRepoDir, "diff-tree", "-r", "--no-renames", "-z", opts.BaseSHA, tipSHA)
	if err != nil {
		return nil, 0, fmt.Errorf("inspect diff-tree: %w", err)
	}
	if len(rawDiff) == 0 {
		return nil, 0, errors.New("bundle contains no file changes")
	}

	tokens := bytes.Split(bytes.TrimSuffix(rawDiff, []byte{0}), []byte{0})
	var paths []string
	seenLower := map[string]string{}
	totalDiffBytes := 0

	for i := 0; i < len(tokens); {
		meta := string(tokens[i])
		if i+1 >= len(tokens) {
			return nil, 0, errors.New("malformed diff-tree -z output")
		}
		p := string(tokens[i+1])
		i += 2

		if IsProtectedPipelinePath(p, opts.ExtraPipelinePaths) {
			return nil, 0, fmt.Errorf("protected pipeline path %q rejected", p)
		}
		if !candidatePath(p) || isSuspiciousRepoControlPath(p) {
			return nil, 0, fmt.Errorf("forbidden candidate path %q", p)
		}
		lower := strings.ToLower(p)
		if prev, dup := seenLower[lower]; dup && prev != p {
			return nil, 0, fmt.Errorf("case-colliding paths %q and %q", prev, p)
		}
		seenLower[lower] = p

		if !pathPermitted(p, opts) {
			return nil, 0, fmt.Errorf("candidate path %q exceeds allowed paths/prefixes", p)
		}

		// meta format: ":oldMode newMode oldSHA newSHA status"
		fields := strings.Fields(strings.TrimPrefix(meta, ":"))
		if len(fields) < 5 {
			return nil, 0, fmt.Errorf("unexpected diff-tree meta %q", meta)
		}
		oldMode, newMode, status := fields[0], fields[1], fields[4]
		if oldMode == "120000" || oldMode == "160000" || newMode == "120000" || newMode == "160000" {
			return nil, 0, fmt.Errorf("symlink or gitlink/submodule entry refused on path %q (%s -> %s)", p, oldMode, newMode)
		}
		if status != "D" {
			if newMode != "100644" && newMode != "100755" {
				return nil, 0, fmt.Errorf("unsupported file mode %s on %q", newMode, p)
			}
			if newMode == "100755" && oldMode != "100755" && !opts.AllowExecutableEdits {
				return nil, 0, fmt.Errorf("executable mode change refused on %q", p)
			}
			sizeRaw, err := runSafeGit(ctx, opts.CommandTimeout, opts.WorkRepoDir, "cat-file", "-s", tipSHA+":"+p)
			if err != nil {
				return nil, 0, err
			}
			blobSize, err := strconv.Atoi(strings.TrimSpace(string(sizeRaw)))
			if err != nil || blobSize < 0 || blobSize > opts.MaxBlobBytes {
				return nil, 0, fmt.Errorf("blob %q size %d exceeds cap %d", p, blobSize, opts.MaxBlobBytes)
			}
			blob, err := runSafeGit(ctx, opts.CommandTimeout, opts.WorkRepoDir, "cat-file", "blob", tipSHA+":"+p)
			if err != nil {
				return nil, 0, err
			}
			if !utf8.Valid(blob) || bytes.IndexByte(blob, 0) >= 0 {
				return nil, 0, fmt.Errorf("binary or non-UTF-8 content refused in %q", p)
			}
			totalDiffBytes += len(blob)
		}
		paths = append(paths, p)
	}
	sort.Strings(paths)
	return paths, totalDiffBytes, nil
}

func isSuspiciousRepoControlPath(p string) bool {
	base := strings.ToLower(path.Base(p))
	if base == ".gitmodules" || base == ".gitattributes" {
		return true
	}
	for _, seg := range strings.Split(p, "/") {
		low := strings.ToLower(seg)
		if low == ".git" || low == "git~1" {
			return true
		}
		for _, r := range seg {
			if r == '\u200c' || r == '\u200d' || r == '\u200e' || r == '\u200f' || r == '\ufeff' || r == '\u00ad' {
				return true
			}
		}
	}
	return false
}

func pathPermitted(p string, opts CollectBundleOptions) bool {
	// F02 (C5:22): an empty scope refuses everything — a bundle collected
	// with no allowed paths, no allowed prefixes and no greenfield has
	// nothing it may contain. Greenfield still allows every non-pipeline
	// path (pipeline paths are filtered where the bundle is collected,
	// not here).
	if opts.Greenfield {
		return true
	}
	for _, ap := range opts.AllowedPaths {
		if ap == p {
			return true
		}
	}
	for _, pref := range opts.AllowedPrefixes {
		clean := strings.TrimSuffix(strings.TrimSpace(pref), "/")
		if clean != "" && (p == clean || strings.HasPrefix(p, clean+"/")) {
			return true
		}
	}
	return false
}

func runSafeGit(ctx context.Context, timeout time.Duration, dir string, args ...string) ([]byte, error) {
	return runSafeGitWithEnv(ctx, timeout, dir, nil, args...)
}

func runSafeGitWithEnv(ctx context.Context, timeout time.Duration, dir string, extraEnv []string, args ...string) ([]byte, error) {
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	fullArgs := append([]string{
		"-c", "core.hooksPath=/dev/null",
		"-c", "transfer.fsckObjects=true",
		"-c", "receive.fsckObjects=true",
		"-c", "core.bigFileThreshold=1m",
		"-c", "gc.auto=0",
		"-c", "gc.autoDetach=false",
		"-c", "maintenance.auto=false",
		"-c", "maintenance.autoDetach=false",
		"-c", "fetch.writeCommitGraph=false",
	}, args...)

	cmd := exec.CommandContext(runCtx, "git", fullArgs...)
	cmd.Dir = dir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process != nil {
			return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		return nil
	}
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_NO_REPLACE_OBJECTS=1",
	}
	cmd.Env = append(env, extraEnv...)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("git %v: %w (%s)", args, err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}
