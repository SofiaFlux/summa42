// Package repoworkspace prepares pinned source and supervised local candidates.
package repoworkspace

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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
	"time"
	"unicode/utf8"
)

const Schema = "repository.context.v1"
const MaxContextBytes = 256 * 1024

// MaxLockfileBytes bounds lockfile reads (go.sum / package-lock.json
// routinely exceed MaxContextBytes); only the registry allowlist
// loader asks for it.
const MaxLockfileBytes = 32 << 20

// ErrNotTrackedFile marks a path absent at the pinned commit, as
// opposed to a read failure.
var ErrNotTrackedFile = errors.New("not a regular tracked file")

const MaxFiles = 32

type Config struct {
	LocalPath, Repository, Commit string
	Paths                         []string
}
type File struct {
	Path    string `json:"path"`
	SHA256  string `json:"sha256"`
	Content string `json:"content"`
}
type Snapshot struct {
	Schema     string `json:"schema"`
	Repository string `json:"repository"`
	Commit     string `json:"commit"`
	Files      []File `json:"files"`
}

func SafePath(p string) bool {
	return p != "" && len(p) <= 240 && utf8.ValidString(p) && !strings.ContainsAny(p, "\\\x00\r\n:") && !path.IsAbs(p) && path.Clean(p) == p && p != "." && p != ".." && !strings.HasPrefix(p, "../") && p != ".git" && !strings.HasPrefix(p, ".git/")
}
func FullCommit(s string) bool {
	if len(s) != 40 || s != strings.ToLower(s) {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}
func (s Snapshot) Validate() error {
	if s.Schema != Schema || strings.Count(s.Repository, "/") != 1 || strings.TrimSpace(s.Repository) != s.Repository || strings.HasPrefix(s.Repository, "/") || strings.HasSuffix(s.Repository, "/") || !FullCommit(s.Commit) || len(s.Files) < 1 || len(s.Files) > MaxFiles {
		return errors.New("invalid repository context identity or size")
	}
	total := 0
	previous := ""
	for _, f := range s.Files {
		hash := sha256.Sum256([]byte(f.Content))
		if !SafePath(f.Path) || f.Path <= previous || !utf8.ValidString(f.Content) || strings.ContainsRune(f.Content, 0) || f.SHA256 != hex.EncodeToString(hash[:]) {
			return errors.New("invalid context file, order or hash")
		}
		total += len(f.Content)
		previous = f.Path
	}
	if total > MaxContextBytes {
		return errors.New("repository context exceeds byte limit")
	}
	return nil
}
func (s Snapshot) Canonical() ([]byte, error) {
	if err := s.Validate(); err != nil {
		return nil, err
	}
	return json.Marshal(s)
}

// boundedBuffer consumes the entire pipe but retains only the bounded prefix.
type boundedBuffer struct {
	buffer   bytes.Buffer
	limit    int
	overflow bool
}

func (b *boundedBuffer) Len() int       { return b.buffer.Len() }
func (b *boundedBuffer) Bytes() []byte  { return b.buffer.Bytes() }
func (b *boundedBuffer) String() string { return b.buffer.String() }

func (b *boundedBuffer) Write(p []byte) (int, error) {
	n := len(p)
	remaining := b.limit - b.Len()
	if n > remaining {
		b.overflow = true
		p = p[:remaining]
	}
	_, err := b.buffer.Write(p)
	return n, err
}
func git(ctx context.Context, dir string, args ...string) ([]byte, error) {
	out := &boundedBuffer{limit: MaxContextBytes + 1}
	if err := gitStream(ctx, dir, out, args...); err != nil {
		return nil, err
	}
	if out.overflow {
		return nil, errors.New("Git output exceeds context limit")
	}
	return out.Bytes(), nil
}
func gitStream(ctx context.Context, dir string, out io.Writer, args ...string) error {
	return gitStreamTimeout(ctx, dir, out, 30*time.Second, args...)
}

// gitStreamTimeout is gitStream with its own limit, for the slow candidate
// archive stream.
func gitStreamTimeout(ctx context.Context, dir string, out io.Writer, timeout time.Duration, args ...string) error {
	binary, err := exec.LookPath("git")
	if err != nil {
		return err
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	fixed := []string{"--no-replace-objects", "--literal-pathspecs", "-c", "core.hooksPath=" + os.DevNull, "-c", "core.fsmonitor=false", "-c", "core.autocrlf=false", "-c", "gc.auto=0", "-c", "gc.autoDetach=false", "-c", "maintenance.auto=false", "-c", "maintenance.autoDetach=false", "-c", "protocol.allow=never", "-c", "protocol.file.allow=always"}
	cmd := exec.CommandContext(runCtx, binary, append(fixed, args...)...)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.TempDir(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_CONFIG_SYSTEM=" + os.DevNull, "GIT_TERMINAL_PROMPT=0", "GIT_NO_REPLACE_OBJECTS=1", "GIT_NO_LAZY_FETCH=1"}
	allowedProtocols := ""
	if len(args) > 0 && args[0] == "clone" {
		allowedProtocols = "file"
	}
	cmd.Env = append(cmd.Env, "GIT_ALLOW_PROTOCOL="+allowedProtocols)
	stderr := &boundedBuffer{limit: 4096}
	cmd.Stdout = out
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		if runCtx.Err() != nil {
			return runCtx.Err()
		}
		return fmt.Errorf("git failed: %w: %s", err, stderr.String())
	}
	return nil
}

func Capture(ctx context.Context, cfg Config) (Snapshot, error) {
	snapshot := Snapshot{Schema: Schema, Repository: cfg.Repository, Commit: cfg.Commit}
	if !FullCommit(cfg.Commit) || len(cfg.Paths) < 1 || len(cfg.Paths) > MaxFiles || !filepath.IsAbs(cfg.LocalPath) {
		return Snapshot{}, errors.New("explicit absolute local repository, full commit and bounded file selection required")
	}
	paths := append([]string(nil), cfg.Paths...)
	objectType, err := git(ctx, cfg.LocalPath, "cat-file", "-t", cfg.Commit)
	if err != nil {
		return Snapshot{}, err
	}
	if strings.TrimSpace(string(objectType)) != "commit" {
		return Snapshot{}, errors.New("source SHA must identify a commit")
	}
	sort.Strings(paths)
	total := 0
	for i, p := range paths {
		if !SafePath(p) || (i > 0 && paths[i-1] == p) {
			return Snapshot{}, errors.New("unsafe or duplicate context path")
		}
		entry, err := git(ctx, cfg.LocalPath, "ls-tree", "-z", cfg.Commit, "--", p)
		if err != nil {
			return Snapshot{}, err
		}
		parts := bytes.Split(entry, []byte{'\t'})
		if len(parts) != 2 || string(parts[1]) != p+"\x00" {
			return Snapshot{}, fmt.Errorf("context file %q is not a regular tracked file", p)
		}
		fields := strings.Fields(string(parts[0]))
		if len(fields) != 3 || (fields[0] != "100644" && fields[0] != "100755") || fields[1] != "blob" {
			return Snapshot{}, fmt.Errorf("context file %q must not be a symlink or submodule", p)
		}
		raw, err := git(ctx, cfg.LocalPath, "cat-file", "blob", fields[2])
		if err != nil {
			return Snapshot{}, err
		}
		total += len(raw)
		if total > MaxContextBytes {
			return Snapshot{}, errors.New("repository context exceeds byte limit")
		}
		hash := sha256.Sum256(raw)
		snapshot.Files = append(snapshot.Files, File{Path: p, SHA256: hex.EncodeToString(hash[:]), Content: string(raw)})
	}
	if err := snapshot.Validate(); err != nil {
		return Snapshot{}, err
	}
	return snapshot, nil
}

func Checkout(ctx context.Context, cfg Config, destination string) (Snapshot, error) {
	snapshot, err := Capture(ctx, cfg)
	if err != nil {
		return Snapshot{}, err
	}
	if !filepath.IsAbs(destination) {
		return Snapshot{}, errors.New("absolute fresh checkout destination required")
	}
	if _, err := os.Lstat(destination); !os.IsNotExist(err) {
		return Snapshot{}, errors.New("checkout destination already exists or cannot be inspected")
	}
	if _, err := git(ctx, "", "clone", "--no-hardlinks", "--dissociate", "--no-checkout", "--template=", "--", cfg.LocalPath, destination); err != nil {
		return Snapshot{}, err
	}
	// Keep the isolated clone for diagnosis on failure; never overwrite an existing workspace.
	if _, err := git(ctx, destination, "checkout", "--detach", cfg.Commit, "--"); err != nil {
		return Snapshot{}, err
	}
	head, err := git(ctx, destination, "rev-parse", "HEAD")
	if err != nil {
		return Snapshot{}, err
	}
	if strings.TrimSpace(string(head)) != cfg.Commit {
		return Snapshot{}, errors.New("checkout commit differs from pinned source")
	}
	return snapshot, nil
}

// GC removes the attempt directories directly under root for which keep returns false.
// Non-directory entries are left alone.
func GC(root string, keep func(attemptDir string) bool) error {
	if !filepath.IsAbs(root) {
		return errors.New("absolute workspace root required")
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	var errs []error
	for _, entry := range entries {
		dir := filepath.Join(root, entry.Name())
		if entry.IsDir() && !keep(dir) {
			errs = append(errs, os.RemoveAll(dir))
		}
	}
	return errors.Join(errs...)
}

// TrackedFiles lists the paths tracked under prefixes at commit, mapped to
// whether each is a regular file (not a symlink or submodule). Each prefix and
// every ancestor must be a tracked directory, and each prefix must hold entries.
// ponytail: the listing shares the 256 KiB Git output cap; an oversized prefix fails closed.
func TrackedFiles(ctx context.Context, localPath, commit string, prefixes []string) (map[string]bool, error) {
	if !FullCommit(commit) || !filepath.IsAbs(localPath) || len(prefixes) < 1 {
		return nil, errors.New("explicit absolute local repository, full commit and prefixes required")
	}
	for _, prefix := range prefixes {
		dir := strings.TrimSuffix(prefix, "/")
		for p := dir; p != "."; p = path.Dir(p) {
			entry, err := git(ctx, localPath, "ls-tree", "-z", commit, "--", p)
			if err != nil {
				return nil, err
			}
			if !strings.HasPrefix(string(entry), "040000 tree ") || !strings.HasSuffix(string(entry), "\t"+p+"\x00") {
				return nil, fmt.Errorf("prefix %q: %q is not a tracked directory", prefix, p)
			}
		}
	}
	raw, err := git(ctx, localPath, append([]string{"ls-tree", "-r", "-z", commit, "--"}, prefixes...)...)
	if err != nil {
		return nil, err
	}
	files := map[string]bool{}
	for _, entry := range bytes.Split(bytes.TrimSuffix(raw, []byte{0}), []byte{0}) {
		if len(entry) == 0 {
			continue
		}
		meta, name, ok := strings.Cut(string(entry), "\t")
		fields := strings.Fields(meta)
		if !ok || len(fields) != 3 {
			return nil, errors.New("unexpected git ls-tree output")
		}
		files[name] = (fields[0] == "100644" || fields[0] == "100755") && fields[1] == "blob"
	}
	for _, prefix := range prefixes {
		empty := true
		for name := range files {
			if strings.HasPrefix(name, prefix) {
				empty = false
				break
			}
		}
		if empty {
			return nil, fmt.Errorf("prefix %q holds no tracked entries", prefix)
		}
	}
	return files, nil
}

// FitContext returns paths in order without the ones that would push the
// context past budget (MaxContextBytes when budget is 0), so a model's file selection never fails the
// capture on size alone. The first keep paths (owner-pinned) are always kept;
// if they alone overflow, Capture still refuses.
func FitContext(ctx context.Context, localPath, commit string, paths []string, keep, budget int) ([]string, error) {
	if budget <= 0 || budget > MaxContextBytes {
		budget = MaxContextBytes
	}
	if !FullCommit(commit) || !filepath.IsAbs(localPath) {
		return nil, errors.New("explicit absolute local repository and full commit required")
	}
	if len(paths) == 0 {
		return nil, nil
	}
	raw, err := git(ctx, localPath, append([]string{"ls-tree", "-l", "-z", commit, "--"}, paths...)...)
	if err != nil {
		return nil, err
	}
	sizes := map[string]int{}
	for _, entry := range bytes.Split(bytes.TrimSuffix(raw, []byte{0}), []byte{0}) {
		meta, name, ok := strings.Cut(string(entry), "\t")
		fields := strings.Fields(meta)
		if !ok || len(fields) != 4 {
			continue
		}
		if size, err := strconv.Atoi(fields[3]); err == nil {
			sizes[name] = size
		}
	}
	out, total := []string{}, 0
	for i, p := range paths {
		if i < keep || total+sizes[p] <= budget {
			out = append(out, p)
			total += sizes[p]
		}
	}
	return out, nil
}

// SensitivePatterns defines glob patterns for paths/filenames that are considered sensitive
// and must never be exposed through ReadFile.
var SensitivePatterns = []string{
	".env*",
	"*.pem",
	"*.key",
	"id_rsa*",
	"*credentials*",
	"*secret*",
	"*token*",
	".netrc",
	".npmrc",
	".pypirc",
}

func isSensitivePath(relPath string) bool {
	for _, seg := range strings.Split(relPath, "/") {
		lower := strings.ToLower(seg)
		for _, pat := range SensitivePatterns {
			if m, _ := path.Match(pat, seg); m {
				return true
			}
			if m, _ := path.Match(pat, lower); m {
				return true
			}
		}
	}
	return false
}

// ReadFile safely retrieves the contents of a single regular file from the repository
// at the pinned commit without reading from the working tree.
func ReadFile(ctx context.Context, localPath, commit, relPath string, maxBytes int) (File, error) {
	if !filepath.IsAbs(localPath) || !FullCommit(commit) {
		return File{}, errors.New("explicit absolute local repository and full commit required")
	}
	if !SafePath(relPath) {
		return File{}, errors.New("unsafe context path")
	}
	for _, part := range strings.Split(relPath, "/") {
		if strings.EqualFold(part, ".git") {
			return File{}, errors.New("cannot access .git directory")
		}
	}
	if isSensitivePath(relPath) {
		return File{}, fmt.Errorf("access to sensitive path %q denied", relPath)
	}

	if maxBytes <= 0 {
		maxBytes = MaxContextBytes
	}
	if maxBytes > MaxLockfileBytes {
		maxBytes = MaxLockfileBytes
	}

	entry, err := git(ctx, localPath, "ls-tree", "-z", commit, "--", relPath)
	if err != nil {
		return File{}, err
	}
	parts := bytes.Split(entry, []byte{'\t'})
	if len(parts) != 2 || string(parts[1]) != relPath+"\x00" {
		return File{}, fmt.Errorf("context file %q is not a regular tracked file: %w", relPath, ErrNotTrackedFile)
	}
	fields := strings.Fields(string(parts[0]))
	if len(fields) != 3 || (fields[0] != "100644" && fields[0] != "100755") || fields[1] != "blob" {
		return File{}, fmt.Errorf("context file %q must not be a symlink, submodule or directory", relPath)
	}

	out := &boundedBuffer{limit: maxBytes + 1}
	if err := gitStream(ctx, localPath, out, "cat-file", "blob", fields[2]); err != nil {
		return File{}, err
	}
	if out.overflow || out.Len() > maxBytes {
		return File{}, fmt.Errorf("file %q exceeds byte limit of %d", relPath, maxBytes)
	}

	raw := out.Bytes()
	if !utf8.Valid(raw) {
		return File{}, fmt.Errorf("file %q is not valid UTF-8", relPath)
	}
	if bytes.IndexByte(raw, 0) >= 0 {
		return File{}, fmt.Errorf("file %q contains NUL byte (binary file)", relPath)
	}

	hash := sha256.Sum256(raw)
	return File{
		Path:    relPath,
		SHA256:  hex.EncodeToString(hash[:]),
		Content: string(raw),
	}, nil
}
