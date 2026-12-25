package repoworkspace

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A v1 snapshot's canonical bytes (and therefore its evidence hash) must not
// move when the greenfield fields are added to Snapshot (F27 decision 1).
func TestSnapshotV1BytesUnchanged(t *testing.T) {
	content := "package test\n"
	hash := sha256.Sum256([]byte(content))
	snap := Snapshot{
		Schema: Schema, Repository: "o/r", Commit: strings.Repeat("a", 40),
		Files: []File{{Path: "code.go", SHA256: hex.EncodeToString(hash[:]), Content: content}},
	}
	raw, err := snap.Canonical()
	if err != nil {
		t.Fatal(err)
	}
	want := `{"schema":"repository.context.v1","repository":"o/r","commit":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","files":[{"path":"code.go","sha256":"f17aa1bdd68a3dc8ff001668c0e37393bdad19978794c6a8878ab5fb77767aed","content":"package test\n"}]}`
	if string(raw) != want {
		t.Fatalf("v1 canonical bytes changed:\ngot  %s\nwant %s", raw, want)
	}
	sum := sha256.Sum256(raw)
	if got := hex.EncodeToString(sum[:]); got != "fe72bb30f77dc14858381bec25e9865cfe3b534c73cda4047e888022ea88efba" {
		t.Fatalf("v1 snapshot hash changed: %s", got)
	}
	// v1 with greenfield fields set is invalid, so old readers never see a
	// v1 snapshot carrying tree data they would ignore.
	bad := snap
	bad.TreeSHA = strings.Repeat("b", 40)
	if err := bad.Validate(); err == nil {
		t.Fatal("v1 snapshot with tree_sha accepted")
	}
	bad = snap
	bad.Omitted = []OmittedEntry{{Path: "x", Mode: "100644", ObjectSHA: strings.Repeat("c", 40), Reason: "sensitive"}}
	if err := bad.Validate(); err == nil {
		t.Fatal("v1 snapshot with omitted entries accepted")
	}
}

func greenfieldCaptureFixture(t *testing.T, setup func(dir string)) Config {
	t.Helper()
	dir := t.TempDir()
	gitTest(t, dir, "init", "-q", "-b", "main")
	gitTest(t, dir, "config", "user.name", "Test")
	gitTest(t, dir, "config", "user.email", "test@example.invalid")
	if setup != nil {
		setup(dir)
		gitTest(t, dir, "add", "-A")
		gitTest(t, dir, "commit", "-qm", "base")
	} else {
		gitTest(t, dir, "commit", "-q", "--allow-empty", "-m", "empty")
	}
	return Config{LocalPath: dir, Repository: "o/r", Commit: gitTest(t, dir, "rev-parse", "HEAD"), Greenfield: true}
}

func TestGreenfieldCaptureEmptyTree(t *testing.T) {
	cfg := greenfieldCaptureFixture(t, nil)
	snap, err := Capture(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Schema != GreenfieldSchema || len(snap.Files) != 0 || len(snap.Omitted) != 0 {
		t.Fatalf("empty snapshot = %+v", snap)
	}
	if snap.TreeSHA != "4b825dc642cb6eb9a060e54bf8d69288fbee4904" {
		t.Fatalf("tree_sha = %s, want git empty tree", snap.TreeSHA)
	}
	if _, err := snap.Canonical(); err != nil {
		t.Fatal(err)
	}
	// Greenfield together with an explicit path selection refuses.
	cfg.Paths = []string{"code.go"}
	if _, err := Capture(context.Background(), cfg); err == nil {
		t.Fatal("greenfield capture with paths accepted")
	}
}

func TestGreenfieldCaptureOmittedReasons(t *testing.T) {
	cfg := greenfieldCaptureFixture(t, func(dir string) {
		os.WriteFile(filepath.Join(dir, "README.md"), []byte("# app\n"), 0600)
		os.WriteFile(filepath.Join(dir, ".env.example"), []byte("SECRET=hunter2\n"), 0600)
		os.WriteFile(filepath.Join(dir, "blob.bin"), []byte{0, 1, 2, 3}, 0600)
		if err := os.Symlink("README.md", filepath.Join(dir, "link")); err != nil {
			t.Skip(err)
		}
	})
	snap, err := Capture(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Files) != 1 || snap.Files[0].Path != "README.md" {
		t.Fatalf("files = %+v", snap.Files)
	}
	want := map[string]string{".env.example": "sensitive", "blob.bin": "not_text", "link": "not_regular"}
	if len(snap.Omitted) != len(want) {
		t.Fatalf("omitted = %+v", snap.Omitted)
	}
	for _, o := range snap.Omitted {
		if want[o.Path] != o.Reason || !FullCommit(o.ObjectSHA) || o.Mode == "" {
			t.Fatalf("omitted entry = %+v, want reason %q", o, want[o.Path])
		}
	}
	raw, err := snap.Canonical()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "hunter2") {
		t.Fatal("omitted content entered the snapshot")
	}
	// Replay config recomputes the whole tree.
	replay := ReplayConfig(snap, cfg.LocalPath)
	if !replay.Greenfield || len(replay.Paths) != 0 || replay.Commit != cfg.Commit {
		t.Fatalf("replay config = %+v", replay)
	}
	again, err := Capture(context.Background(), replay)
	if err != nil {
		t.Fatal(err)
	}
	againRaw, _ := again.Canonical()
	if string(againRaw) != string(raw) {
		t.Fatal("replay capture differs from stored snapshot")
	}
}

func TestGreenfieldCaptureOutgrownIsTyped(t *testing.T) {
	many := greenfieldCaptureFixture(t, func(dir string) {
		for i := 0; i < MaxFiles+1; i++ {
			os.WriteFile(filepath.Join(dir, "f"+strings.Repeat("x", i)+".txt"), []byte("x\n"), 0600)
		}
	})
	if _, err := Capture(context.Background(), many); !errors.Is(err, ErrNotScaffold) {
		t.Fatalf("33 entries: err = %v, want ErrNotScaffold", err)
	}
	big := greenfieldCaptureFixture(t, func(dir string) {
		os.WriteFile(filepath.Join(dir, "big.txt"), []byte(strings.Repeat("x", MaxContextBytes+1)), 0600)
	})
	if _, err := Capture(context.Background(), big); !errors.Is(err, ErrNotScaffold) {
		t.Fatalf("oversized blob: err = %v, want ErrNotScaffold", err)
	}
}
