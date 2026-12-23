package repoworkspace

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var ErrBranchConflict = errors.New("remote branch already exists with a different commit")

var pushSafeRefRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_./-]{0,199}$`)

// PushBranchOptions configures a Box-only create-only `git push` of a verified Candidate.
type PushBranchOptions struct {
	WorkRepoDir string
	Candidate   Candidate
	RemoteURL   string
	HeadBranch  string
	Token       string
	Timeout     time.Duration
}

// PushCandidateBranch verifies Candidate integrity in WorkRepoDir and pushes CandidateSHA to
// refs/heads/HeadBranch using an isolated ephemeral GIT_ASKPASS script without touching .git/config.
func PushCandidateBranch(ctx context.Context, opts PushBranchOptions) error {
	if ctx == nil {
		return errors.New("push context is required")
	}
	opts.WorkRepoDir = strings.TrimSpace(opts.WorkRepoDir)
	opts.RemoteURL = strings.TrimSpace(opts.RemoteURL)
	opts.HeadBranch = strings.TrimSpace(opts.HeadBranch)
	if !filepath.IsAbs(opts.WorkRepoDir) || opts.RemoteURL == "" || !validPushRef(opts.HeadBranch) {
		return errors.New("absolute work_repo_dir, remote_url, and safe head_branch are required")
	}
	if opts.Token == "" || strings.ContainsAny(opts.Token, "\r\n\x00") {
		return errors.New("invalid push credential")
	}
	if err := VerifyCandidate(ctx, opts.WorkRepoDir, opts.Candidate); err != nil {
		return err
	}
	allowedProto, err := validatePushRemote(opts.RemoteURL)
	if err != nil {
		return err
	}
	if opts.Timeout <= 0 {
		opts.Timeout = defaultGitTimeout
	}

	askpassDir, err := os.MkdirTemp("", "s42-askpass-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(askpassDir)

	askpassPath := filepath.Join(askpassDir, "askpass.sh")
	script := "#!/bin/sh\ncase \"$1\" in\n  *Username*|*username*) printf '%s\\n' 'x-access-token' ;;\n  *) printf '%s\\n' \"$S42_GIT_PUSH_TOKEN\" ;;\nesac\n"
	if err := os.WriteFile(askpassPath, []byte(script), 0o700); err != nil {
		return err
	}

	extraEnv := []string{
		"GIT_ASKPASS=" + askpassPath,
		"S42_GIT_PUSH_TOKEN=" + opts.Token,
		"GIT_ALLOW_PROTOCOL=" + allowedProto,
	}

	// Create-only check: verify remote ref does not already exist with a different commit.
	lsOut, err := runPushGit(ctx, opts.Timeout, opts.WorkRepoDir, extraEnv, "ls-remote", "--heads", opts.RemoteURL, "refs/heads/"+opts.HeadBranch)
	if err != nil {
		return fmt.Errorf("check remote ref before push: %w", err)
	}
	if existingSHA := parseLSRemoteSHA(string(lsOut), "refs/heads/"+opts.HeadBranch); existingSHA != "" {
		if existingSHA == opts.Candidate.CandidateSHA {
			return nil
		}
		return fmt.Errorf("%w: remote %s is at %s, want %s", ErrBranchConflict, opts.HeadBranch, existingSHA, opts.Candidate.CandidateSHA)
	}

	refspec := opts.Candidate.CandidateSHA + ":refs/heads/" + opts.HeadBranch
	// Zero-expected lease makes the create-only check atomic: a branch
	// created after the ls-remote above, even at an ancestor of the
	// candidate that a plain push would fast-forward, refuses the push.
	// (An empty expected value, "--force-with-lease=<ref>:", does not
	// refuse in git 2.43; the all-zero SHA is the must-not-exist form.)
	lease := "--force-with-lease=refs/heads/" + opts.HeadBranch + ":0000000000000000000000000000000000000000"
	if _, err := runPushGit(ctx, opts.Timeout, opts.WorkRepoDir, extraEnv, "push", "--no-verify", lease, opts.RemoteURL, refspec); err != nil {
		// Classify a lease refusal the same way as the ls-remote check
		// above: a branch that appeared meanwhile at the candidate SHA is
		// the idempotent outcome, at any other SHA it is the terminal
		// conflict, and only an absent branch keeps the original error.
		if lsOut, lsErr := runPushGit(ctx, opts.Timeout, opts.WorkRepoDir, extraEnv, "ls-remote", "--heads", opts.RemoteURL, "refs/heads/"+opts.HeadBranch); lsErr == nil {
			if existingSHA := parseLSRemoteSHA(string(lsOut), "refs/heads/"+opts.HeadBranch); existingSHA != "" {
				if existingSHA == opts.Candidate.CandidateSHA {
					return nil
				}
				return fmt.Errorf("%w: remote %s is at %s, want %s", ErrBranchConflict, opts.HeadBranch, existingSHA, opts.Candidate.CandidateSHA)
			}
		}
		return fmt.Errorf("git push %s failed: %w", opts.HeadBranch, err)
	}
	return nil
}

// CandidateDiffBytes sums the new blob sizes of the candidate's changed
// paths, the same total collection records as TotalDiffBytes. Sizes come
// from tree metadata only, never file contents, so a changed path that
// context exposure would refuse (a deleted .env.example, say) still
// counts correctly: deleted paths contribute nothing, and any other
// lookup failure refuses rather than guessing a size.
func CandidateDiffBytes(ctx context.Context, dir string, c Candidate) (int, error) {
	if ctx == nil || !filepath.IsAbs(dir) || !FullCommit(c.CandidateSHA) {
		return 0, errors.New("absolute work repo dir and full candidate SHA required")
	}
	total := 0
	for _, p := range c.ChangedPaths {
		if !candidatePath(p) {
			return 0, fmt.Errorf("forbidden candidate path %q", p)
		}
		raw, err := git(ctx, dir, "ls-tree", "-z", c.CandidateSHA, "--", p)
		if err != nil {
			return 0, err
		}
		if len(raw) == 0 {
			continue
		}
		header, name, ok := strings.Cut(strings.TrimSuffix(string(raw), "\x00"), "\t")
		fields := strings.Fields(header)
		if !ok || name != p || len(fields) != 3 || fields[1] != "blob" || (fields[0] != "100644" && fields[0] != "100755") {
			return 0, fmt.Errorf("candidate path %q is not a regular file blob", p)
		}
		sizeRaw, err := git(ctx, dir, "cat-file", "-s", fields[2])
		if err != nil {
			return 0, err
		}
		size, err := strconv.Atoi(strings.TrimSpace(string(sizeRaw)))
		if err != nil || size < 0 {
			return 0, fmt.Errorf("candidate path %q has unreadable blob size", p)
		}
		total += size
	}
	return total, nil
}

func validPushRef(s string) bool {
	return pushSafeRefRE.MatchString(s) &&
		!strings.Contains(s, "..") &&
		!strings.Contains(s, "//") &&
		!strings.HasSuffix(s, "/") &&
		!strings.HasSuffix(s, ".") &&
		!strings.HasSuffix(s, ".lock")
}

func validatePushRemote(raw string) (string, error) {
	if filepath.IsAbs(raw) {
		return "file", nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Host == "" {
		return "", errors.New("remote_url must be https:// without embedded credentials or an absolute local bare repo path")
	}
	switch u.Scheme {
	case "https":
		return "https", nil
	case "http":
		// Local test servers on loopback only.
		host := u.Hostname()
		if host == "127.0.0.1" || host == "localhost" || host == "::1" {
			return "http", nil
		}
		return "", errors.New("cleartext http remote permitted on loopback only")
	default:
		return "", fmt.Errorf("unsupported push remote scheme %q", u.Scheme)
	}
}

func parseLSRemoteSHA(out, targetRef string) string {
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if line == "" {
			continue
		}
		sha, ref, ok := strings.Cut(line, "\t")
		if ok && strings.TrimSpace(ref) == targetRef {
			return strings.TrimSpace(sha)
		}
	}
	return ""
}

func runPushGit(ctx context.Context, timeout time.Duration, dir string, extraEnv []string, args ...string) ([]byte, error) {
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	fullArgs := append([]string{
		"-c", "core.hooksPath=/dev/null",
		"-c", "gc.auto=0",
		"-c", "gc.autoDetach=false",
		"-c", "maintenance.auto=false",
		"-c", "maintenance.autoDetach=false",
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
		// Strip any accidental credential echo from error text.
		return nil, fmt.Errorf("git %s: %w (%s)", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}
