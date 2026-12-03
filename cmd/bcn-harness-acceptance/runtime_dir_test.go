package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPrepareRuntimeDirDefaultCreatesTempDir(t *testing.T) {
	dir, err := prepareRuntimeDir("")
	if err != nil {
		t.Fatalf("prepareRuntimeDir(\"\") error = %v", err)
	}
	defer os.RemoveAll(dir)
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		t.Fatalf("expected created directory at %q, err=%v", dir, err)
	}
}

func TestPrepareRuntimeDirExplicitCleansAndReusesPath(t *testing.T) {
	base := t.TempDir()
	target := filepath.Join(base, "bcn-harness-e2e")
	stale := filepath.Join(target, "stale.txt")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatalf("mkdir stale dir: %v", err)
	}
	if err := os.WriteFile(stale, []byte("old"), 0o644); err != nil {
		t.Fatalf("write stale file: %v", err)
	}

	got, err := prepareRuntimeDir(target)
	if err != nil {
		t.Fatalf("prepareRuntimeDir(%q) error = %v", target, err)
	}
	want, _ := filepath.Abs(target)
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("expected stale file to be removed, stat err=%v", err)
	}
	info, err := os.Stat(got)
	if err != nil || !info.IsDir() {
		t.Fatalf("expected recreated directory at %q, err=%v", got, err)
	}
}

func TestPrepareRuntimeDirRejectsUnsafePaths(t *testing.T) {
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("home: %v", err)
	}
	for _, unsafe := range []string{
		string(filepath.Separator),
		os.TempDir(),
		cwd,
		filepath.Dir(cwd),
		home,
		filepath.Dir(home),
	} {
		if _, err := prepareRuntimeDir(unsafe); err == nil {
			t.Errorf("prepareRuntimeDir(%q) unexpectedly succeeded", unsafe)
		}
	}
}
