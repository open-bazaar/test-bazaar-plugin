package bcnacceptance

import (
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
)

func TestParsePluginManifestAndPackaging(t *testing.T) {
	dir := t.TempDir()
	manifest := `name = "demo"
version = "0.4.0-rc.1"
kind = "harness"
main = "main.lua"
description = "Demo harness"

[permissions]
exec = ["demo"]
env = ["api_key"]

[options.api_key]
type = "string"
write_only = true
`
	write := func(rel, data string) {
		t.Helper()
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("plugin.toml", manifest)
	write("main.lua", "return {}\n")
	write("README.md", "# docs\n")
	write("tests/acceptance.json", "{}\n")

	m, err := ParsePluginManifest(dir)
	if err != nil {
		t.Fatalf("ParsePluginManifest: %v", err)
	}
	if m.Name != "demo" || m.Kind != "harness" || m.Version != "0.4.0-rc.1" || m.Main != "main.lua" {
		t.Fatalf("unexpected manifest: %+v", m)
	}
	if !m.Options["api_key"].WriteOnly {
		t.Fatalf("options not decoded: %+v", m.Options)
	}

	zipPath := filepath.Join(t.TempDir(), "demo.zip")
	files, err := PackagePluginDir(dir, zipPath)
	if err != nil {
		t.Fatalf("PackagePluginDir: %v", err)
	}
	want := []string{"main.lua", "plugin.toml"}
	if !reflect.DeepEqual(files, want) {
		t.Fatalf("packaged files = %v, want %v", files, want)
	}
}

func TestParseManifestRefusals(t *testing.T) {
	for name, tc := range map[string]struct{ manifest, want string }{
		"old id field":      {"id = \"x\"\nname = \"x\"\nversion = \"1.0.0\"\nkind = \"harness\"\nmain = \"main.lua\"\n", "unknown key id"},
		"bad name":          {"name = \"X\"\nversion = \"1.0.0\"\nkind = \"harness\"\nmain = \"main.lua\"\n", "name"},
		"bad kind":          {"name = \"x\"\nversion = \"1.0.0\"\nkind = \"tool\"\nmain = \"main.lua\"\n", "kind"},
		"main not lua":      {"name = \"x\"\nversion = \"1.0.0\"\nkind = \"harness\"\nmain = \"index.js\"\n", "main"},
		"channel exec":      {"name = \"x\"\nversion = \"1.0.0\"\nkind = \"channel\"\nmain = \"main.lua\"\n[permissions]\nexec = [\"sh\"]\n", "cannot ask for exec"},
		"channel fs_read":   {"name = \"x\"\nversion = \"1.0.0\"\nkind = \"channel\"\nmain = \"main.lua\"\n[permissions]\nfs_read = [\"$BCN_HOME/workspaces\"]\n", "cannot ask for fs_read"},
		"starlink exec":     {"name = \"x\"\nversion = \"1.0.0\"\nkind = \"starlink\"\nmain = \"main.lua\"\n[permissions]\nexec = [\"sh\"]\n", "cannot ask for exec"},
		"env not an option": {"name = \"x\"\nversion = \"1.0.0\"\nkind = \"harness\"\nmain = \"main.lua\"\n[permissions]\nenv = [\"token\"]\n", "env \"token\""},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ParseManifest([]byte(tc.manifest))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to mention %q", err, tc.want)
			}
		})
	}
}

func TestStarlinkManifestAllowsFSRead(t *testing.T) {
	m, err := ParseManifest([]byte(`name = "starlink-demo"
version = "1.0.0"
kind = "starlink"
main = "main.lua"

[permissions]
fs_read = ["$BCN_HOME/workspaces"]
host_api = ["conversation.*"]
`))
	if err != nil {
		t.Fatalf("ParseManifest: %v", err)
	}
	want := []string{"$BCN_HOME/workspaces"}
	if !reflect.DeepEqual(m.Permissions.FSRead, want) {
		t.Fatalf("fs_read = %v, want %v", m.Permissions.FSRead, want)
	}
}

func TestCatalogPackages(t *testing.T) {
	for _, kind := range []string{"channel", "harness", "starlink", "locale"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			manifest := fmt.Sprintf("name = \"demo\"\nversion = \"1.0.0\"\nkind = %q\n", kind)
			files := map[string]string{"en.json": `{"hello":"Hello"}`}
			if kind != "locale" {
				manifest += "main = \"main.lua\"\n"
				files["main.lua"] = "return {}\n"
			}
			files["plugin.toml"] = manifest + "[locales]\nen = \"en.json\"\n"
			for name, data := range files {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			m, err := ParsePluginManifest(dir)
			if err != nil || m.Locales["en"] != "en.json" {
				t.Fatalf("manifest = %+v, err = %v", m, err)
			}
			packaged, err := PackagePluginDir(dir, filepath.Join(t.TempDir(), "plugin.zip"))
			if err != nil || len(packaged) != len(files) {
				t.Fatalf("packaged = %v, err = %v", packaged, err)
			}
			for name := range files {
				if !slices.Contains(packaged, name) {
					t.Fatalf("package missing %s", name)
				}
			}
		})
	}
}

func TestLocaleManifestRefusals(t *testing.T) {
	base := "name = \"demo\"\nversion = \"1.0.0\"\nkind = \"locale\"\n"
	catalog := "[locales]\nen = \"en.json\"\n"
	for name, extra := range map[string]string{
		"no catalogs": "",
		"main":        "main = \"main.lua\"\n" + catalog,
		"options":     catalog + "[options.token]\ntype = \"string\"\n",
		"permissions": catalog + "[permissions]\nnetwork = [\"example.com\"]\n",
		"not JSON":    "[locales]\nen = \"en.lua\"\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseManifest([]byte(base + extra)); err == nil {
				t.Fatal("accepted invalid locale manifest")
			}
		})
	}
}

func TestFixtureManifests(t *testing.T) {
	for _, dir := range []string{"channel", "harness", "starlink"} {
		m, err := ParsePluginManifest(filepath.Join("..", "..", "fixtures", dir))
		if err != nil {
			t.Fatalf("fixtures/%s: %v", dir, err)
		}
		if m.Kind != dir {
			t.Fatalf("fixtures/%s kind = %s", dir, m.Kind)
		}
	}
}

func TestWriteHarnessNodeConfig(t *testing.T) {
	home := t.TempDir()
	tap, err := NewAuditTap()
	if err != nil {
		t.Fatal(err)
	}
	defer tap.Close()
	if err := WriteHarnessNodeConfig(home, "assistant", "codex", "http://127.0.0.1:1", "danger-full-access", 2,
		map[string]any{"model": "m", "api_key": "k", "unset": nil}, tap); err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Logging  map[string]any
		Agents   []NodeAgent
		Starlink []map[string]any
	}
	if _, err := toml.DecodeFile(filepath.Join(DataDir(home), "config.toml"), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Logging["format"] != "json" || len(doc.Agents) != 1 || len(doc.Starlink) != 1 ||
		doc.Starlink[0]["kind"] != FixtureAuditTap || doc.Starlink[0]["server"] != tap.URL() {
		t.Fatalf("doc = %+v", doc)
	}
	a := doc.Agents[0]
	if a.ID != "assistant" || a.Mode != "session" || a.Sandbox != "danger-full-access" || a.IdleTimeout != 2 {
		t.Fatalf("agent = %+v", a)
	}
	if a.Channel[0]["kind"] != FixtureChannel || a.Channel[0]["server"] != "http://127.0.0.1:1" {
		t.Fatalf("channel = %+v", a.Channel)
	}
	if h := a.Harness[0]; h["kind"] != "codex" || h["model"] != "m" || h["api_key"] != "k" || h["unset"] != nil {
		t.Fatalf("harness = %+v", h)
	}
}

func TestAuditTapCollectsRecordsPerRun(t *testing.T) {
	tap, err := NewAuditTap()
	if err != nil {
		t.Fatal(err)
	}
	defer tap.Close()
	post := func(body string) {
		t.Helper()
		res, err := http.Post(tap.URL()+"/audit", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
	}
	post(`{"event_name":"harness.completed","context":{"session_id":"s0"},"payload":{}}`)
	run := &RunningBCN{tap: tap, base: tap.count()}
	post(`{"context":{"session_id":"s1"},"event_name":"harness.completed","payload":{"session_id":"s1","payload":{"type":"completed"}},"sequence":7}`)
	post(`not json`)
	post(`{"event_name":"harness.source.received","context":{"session_id":"s1"},"payload":{"sequence":1}}`)
	evs := run.Events()
	if len(evs) != 2 || evs[0].Name != "harness.completed" || evs[0].Seq != 7 || evs[0].Str("session_id") != "s1" ||
		evs[1].Name != "harness.source.received" {
		t.Fatalf("events = %+v", evs)
	}
}

func TestFilterScenarios(t *testing.T) {
	skip := ParseCSVSet("mcp-session, mcp-always\n")
	got := FilterScenarios(AllHarnessScenarios, skip)
	want := []string{"mcp-once", "bcc", "full-access", "recovery", "refresh", "background"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("FilterScenarios = %v, want %v", got, want)
	}
}

func TestPIDExistsLinuxTracksReaping(t *testing.T) {
	if PIDExistsLinux(0) || PIDExistsLinux(-1) {
		t.Fatal("non-positive PID must not report existing")
	}
	if runtime.GOOS != "linux" {
		if PIDExistsLinux(os.Getpid()) {
			t.Fatal("PIDExistsLinux should return false off Linux")
		}
		return
	}
	if !PIDExistsLinux(os.Getpid()) {
		t.Fatal("current PID must exist on Linux")
	}
	cmd := exec.Command("sh", "-c", "exit 0")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start child: %v", err)
	}
	pid := cmd.Process.Pid
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && PIDAliveLinux(pid) {
		time.Sleep(10 * time.Millisecond)
	}
	if PIDAliveLinux(pid) {
		_ = cmd.Wait()
		t.Fatalf("child %d stayed alive after exit", pid)
	}
	if !PIDExistsLinux(pid) {
		_ = cmd.Wait()
		t.Fatalf("unreaped zombie child %d should still report PIDExistsLinux=true", pid)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("wait child: %v", err)
	}
	if PIDExistsLinux(pid) {
		t.Fatalf("reaped child %d should report PIDExistsLinux=false", pid)
	}
}
