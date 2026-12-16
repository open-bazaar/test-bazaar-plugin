package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestPrepareGoWorkResolvesUnpinnedTestBazaarPlugin(t *testing.T) {
	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	modDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(modDir, "go.mod"), []byte("module example.com/channel-test-probe\n\ngo 1.27\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	testSrc := `package probe_test

import (
	"testing"

	"github.com/open-bazaar/test-bazaar-plugin/pkg/channeltest"
)

func TestProbeImport(t *testing.T) {
	if len(channeltest.Scenarios) == 0 {
		t.Fatal("expected non-empty channeltest.Scenarios")
	}
}
`
	if err := os.WriteFile(filepath.Join(modDir, "probe_test.go"), []byte(testSrc), 0o600); err != nil {
		t.Fatal(err)
	}

	workFile, cleanup, err := prepareGoWork(repoRoot, modDir)
	if err != nil {
		t.Fatalf("prepareGoWork: %v", err)
	}
	defer cleanup()
	if workFile == "" {
		t.Fatal("expected non-empty go.work path")
	}

	cmd := exec.Command("go", "test", "-v", "-count=1", "./...")
	cmd.Dir = modDir
	cmd.Env = setEnv(setEnv(os.Environ(), "GOWORK", workFile), "PWD", modDir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go test with GOWORK failed: %v\n%s", err, string(out))
	}
	if !strings.Contains(string(out), "PASS: TestProbeImport") {
		t.Fatalf("unexpected test output:\n%s", string(out))
	}
}

func TestPrepareGoWorkIgnoresInheritedGoWork(t *testing.T) {
	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	existingDir := t.TempDir()
	existingWork := filepath.Join(existingDir, "go.work")
	existingContent := "go 1.27\n\nuse " + repoRoot + "\n"
	if err := os.WriteFile(existingWork, []byte(existingContent), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOWORK", existingWork)

	modDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(modDir, "go.mod"), []byte("module example.com/channel-test-inherited-gowork\n\ngo 1.27\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	testSrc := `package probe_test

import (
	"testing"

	"github.com/open-bazaar/test-bazaar-plugin/pkg/channeltest"
)

func TestProbeInheritedGoWork(t *testing.T) {
	if len(channeltest.Scenarios) == 0 {
		t.Fatal("expected non-empty channeltest.Scenarios")
	}
}
`
	if err := os.WriteFile(filepath.Join(modDir, "probe_test.go"), []byte(testSrc), 0o600); err != nil {
		t.Fatal(err)
	}

	workFile, cleanup, err := prepareGoWork(repoRoot, modDir)
	if err != nil {
		t.Fatalf("prepareGoWork with inherited GOWORK failed: %v", err)
	}
	defer cleanup()
	if workFile == existingWork {
		t.Fatalf("prepareGoWork reused inherited GOWORK %q", existingWork)
	}

	gotExisting, err := os.ReadFile(existingWork)
	if err != nil {
		t.Fatalf("read inherited go.work: %v", err)
	}
	if string(gotExisting) != existingContent {
		t.Fatalf("inherited go.work was mutated:\ngot:\n%s\nwant:\n%s", string(gotExisting), existingContent)
	}

	cmd := exec.Command("go", "test", "-v", "-count=1", "./...")
	cmd.Dir = modDir
	cmd.Env = setEnv(setEnv(os.Environ(), "GOWORK", workFile), "PWD", modDir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go test with temporary GOWORK failed: %v\n%s", err, string(out))
	}
	if !strings.Contains(string(out), "PASS: TestProbeInheritedGoWork") {
		t.Fatalf("unexpected test output:\n%s", string(out))
	}
}

func TestSetEnvReplacesCaseInsensitively(t *testing.T) {
	got := setEnv([]string{"FOO=1", "gowork=/old", "GOWORK=/old2"}, "GOWORK", "/new/go.work")
	count := 0
	for _, entry := range got {
		if strings.HasPrefix(strings.ToUpper(entry), "GOWORK=") {
			count++
			if entry != "GOWORK=/new/go.work" {
				t.Fatalf("entry = %q, want GOWORK=/new/go.work", entry)
			}
		}
	}
	if count != 1 {
		t.Fatalf("GOWORK count = %d, want 1 (%v)", count, got)
	}
}
