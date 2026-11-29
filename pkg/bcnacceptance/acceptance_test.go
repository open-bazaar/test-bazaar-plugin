package bcnacceptance

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestParsePluginManifestAndPackaging(t *testing.T) {
	dir := t.TempDir()
	manifest := `id = "harness-demo"
name = "Demo Harness"
version = "0.4.0-rc.1"
kind = "harness"
main = "index.lua"
min_host_version = "0.4.0-rc.1"

[permissions]
exec = ["demo"]
`
	if err := os.WriteFile(filepath.Join(dir, "plugin.toml"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "index.lua"), []byte("return {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# docs\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "tests"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tests", "acceptance.json"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	m, err := ParsePluginManifest(dir)
	if err != nil {
		t.Fatalf("ParsePluginManifest: %v", err)
	}
	if m.ID != "harness-demo" || m.Kind != "harness" || m.Version != "0.4.0-rc.1" || m.Entry != "index.lua" {
		t.Fatalf("unexpected manifest: %+v", m)
	}

	zipPath := filepath.Join(t.TempDir(), "demo.zip")
	files, err := PackagePluginDir(dir, zipPath)
	if err != nil {
		t.Fatalf("PackagePluginDir: %v", err)
	}
	want := []string{"index.lua", "plugin.toml"}
	if !reflect.DeepEqual(files, want) {
		t.Fatalf("packaged files = %v, want %v", files, want)
	}
}

func TestFilterScenarios(t *testing.T) {
	skip := ParseCSVSet("mcp-session, mcp-always\n")
	got := FilterScenarios(AllHarnessScenarios, skip)
	want := []string{"mcp-once", "bcc", "full-access", "recovery", "refresh", "background", "startup-recovery"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("FilterScenarios = %v, want %v", got, want)
	}
}
