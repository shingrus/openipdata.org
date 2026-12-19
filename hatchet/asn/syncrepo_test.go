package asn

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// TestSyncRepoRecoversFromStaleLock: a lock file left by a killed git process makes every
// fetch fail; syncRepo must then clone the copy again instead of failing every run.
func TestSyncRepoRecoversFromStaleLock(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	ctx := context.Background()
	origin := filepath.Join(t.TempDir(), "origin")
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", origin, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	commit := func(text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(origin, "f"), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		git("add", "f")
		git("commit", "-q", "-m", text)
	}
	if err := os.MkdirAll(origin, 0o755); err != nil {
		t.Fatal(err)
	}
	git("init", "-q")
	commit("one")

	p := &Pipeline{DataDir: t.TempDir()}
	url := "file://" + origin
	read := func() string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(p.repoDir(), "f"))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	if err := p.syncRepo(ctx, url); err != nil {
		t.Fatalf("clone: %v", err)
	}
	commit("two")
	if err := p.syncRepo(ctx, url); err != nil {
		t.Fatalf("update: %v", err)
	}
	if got := read(); got != "two" {
		t.Fatalf("after update: %q", got)
	}

	// A cancelled run (the task's timeout) must keep the copy.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := p.syncRepo(cancelled, url); err == nil {
		t.Fatal("a cancelled update returned no error")
	}
	if got := read(); got != "two" {
		t.Fatalf("after a cancelled update: %q", got)
	}

	lock := filepath.Join(p.repoDir(), ".git", "shallow.lock")
	if err := os.WriteFile(lock, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	commit("three")
	if err := p.syncRepo(ctx, url); err != nil {
		t.Fatalf("with a stale lock: %v", err)
	}
	if got := read(); got != "three" {
		t.Fatalf("after the stale lock: %q", got)
	}
	if _, err := os.Stat(lock); !os.IsNotExist(err) {
		t.Fatalf("the lock is still there: %v", err)
	}
}
