package channeltest

import (
	"archive/zip"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func writeProfile(t *testing.T, p Profile) string {
	t.Helper()
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "acceptance.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadProfileConversationKey(t *testing.T) {
	base := func() Profile {
		p := Profile{
			Openings:    []string{"root"},
			Scenarios:   []string{"reply", "conversation-key"},
			Unavailable: map[string]string{},
		}
		for _, name := range Scenarios {
			if name != "reply" && name != "conversation-key" {
				p.Unavailable[name] = "n/a"
			}
		}
		return p
	}

	if _, err := LoadProfile(writeProfile(t, base())); err != nil {
		t.Fatalf("LoadProfile with conversation-key enabled: %v", err)
	}

	missing := base()
	missing.Scenarios = []string{"reply"}
	if _, err := LoadProfile(writeProfile(t, missing)); err == nil || !strings.Contains(err.Error(), "conversation-key") {
		t.Fatalf("LoadProfile missing conversation-key = %v, want error mentioning conversation-key", err)
	}
}

func TestVerifyConversationKeys(t *testing.T) {
	targets := []Target{
		{ID: "root", ProviderThread: "telegram:1:-100:0", ConversationKey: "[-100, 0]"},
		{ID: "topic", ProviderThread: "telegram:1:-100:42", ConversationKey: "[-100, 42]"},
	}
	matches := func(target Target, provider string) bool {
		return provider == target.ProviderThread
	}
	makeConvs := func() ([]map[string]any, map[string]map[string]any) {
		convs := []map[string]any{
			{"thread_id": "t-root", "kind": "group", "provider_thread_id": "telegram:1:-100:0", "conversation_key": "[-100, 0]"},
			{"thread_id": "t-topic", "kind": "group", "provider_thread_id": "telegram:1:-100:42", "conversation_key": "[-100, 42]"},
			{"thread_id": "t-dm", "kind": "dm", "provider_thread_id": "telegram:1:99:0", "conversation_key": nil},
		}
		details := map[string]map[string]any{
			"t-root":  {"thread_id": "t-root", "kind": "group", "conversation_key": "[-100, 0]"},
			"t-topic": {"thread_id": "t-topic", "kind": "group", "conversation_key": "[-100, 42]"},
			"t-dm":    {"thread_id": "t-dm", "kind": "dm", "conversation_key": nil},
		}
		return convs, details
	}

	t.Run("valid group and dm", func(t *testing.T) {
		convs, details := makeConvs()
		err := verifyConversationKeys(targets, true, matches, convs, func(tid string) (map[string]any, error) {
			return details[tid], nil
		})
		if err != nil {
			t.Fatalf("verifyConversationKeys: %v", err)
		}
	})

	for name, tc := range map[string]struct {
		mutate func(targets *[]Target, expectDM *bool, convs *[]map[string]any, details map[string]map[string]any)
		want   string
	}{
		"no group targets": {
			mutate: func(tg *[]Target, _ *bool, _ *[]map[string]any, _ map[string]map[string]any) { *tg = nil },
			want:   "no recorded group targets",
		},
		"empty expected key": {
			mutate: func(tg *[]Target, _ *bool, _ *[]map[string]any, _ map[string]map[string]any) { (*tg)[0].ConversationKey = "" },
			want:   "requires Target.ConversationKey",
		},
		"missing target in page": {
			mutate: func(_ *[]Target, _ *bool, convs *[]map[string]any, _ map[string]map[string]any) { *convs = (*convs)[:1] },
			want:   "not found",
		},
		"wrong page key": {
			mutate: func(_ *[]Target, _ *bool, convs *[]map[string]any, _ map[string]map[string]any) { (*convs)[1]["conversation_key"] = "[-100, 99]" },
			want:   "page conversation_key",
		},
		"wrong detail key": {
			mutate: func(_ *[]Target, _ *bool, _ *[]map[string]any, details map[string]map[string]any) { details["t-topic"]["conversation_key"] = nil },
			want:   "detail conversation_key",
		},
		"non-nil dm page key": {
			mutate: func(_ *[]Target, _ *bool, convs *[]map[string]any, _ map[string]map[string]any) { (*convs)[2]["conversation_key"] = "[99, 0]" },
			want:   "dm \"t-dm\" page conversation_key",
		},
		"non-nil dm detail key": {
			mutate: func(_ *[]Target, _ *bool, _ *[]map[string]any, details map[string]map[string]any) { details["t-dm"]["conversation_key"] = "[99, 0]" },
			want:   "dm \"t-dm\" detail conversation_key",
		},
		"missing expected dm": {
			mutate: func(_ *[]Target, _ *bool, convs *[]map[string]any, _ map[string]map[string]any) { *convs = (*convs)[:2] },
			want:   "expected at least one DM",
		},
	} {
		t.Run(name, func(t *testing.T) {
			tg := append([]Target(nil), targets...)
			expectDM := true
			convs, details := makeConvs()
			tc.mutate(&tg, &expectDM, &convs, details)
			err := verifyConversationKeys(tg, expectDM, matches, convs, func(tid string) (map[string]any, error) {
				return details[tid], nil
			})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func zipEntries(t *testing.T, zipPath string) []string {
	t.Helper()
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		t.Fatalf("open zip %s: %v", zipPath, err)
	}
	defer zr.Close()
	var names []string
	for _, f := range zr.File {
		names = append(names, f.Name)
	}
	return names
}

func TestPackageAuditTap(t *testing.T) {
	writeMinimalTap := func(t *testing.T, dir string) {
		t.Helper()
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		manifest := "name = \"e2e-audit-tap\"\nversion = \"0.5.0\"\nkind = \"starlink\"\nmain = \"main.lua\"\n"
		if err := os.WriteFile(filepath.Join(dir, "plugin.toml"), []byte(manifest), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "main.lua"), []byte("return {}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "marker.lua"), []byte("-- custom\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("env override", func(t *testing.T) {
		customDir := filepath.Join(t.TempDir(), "custom-tap")
		writeMinimalTap(t, customDir)
		t.Setenv("BCN_FIXTURE_AUDIT_TAP_DIR", customDir)
		outZip := filepath.Join(t.TempDir(), "tap.zip")
		if err := packageAuditTap("", outZip); err != nil {
			t.Fatalf("packageAuditTap: %v", err)
		}
		entries := zipEntries(t, outZip)
		if !slices.Contains(entries, "marker.lua") {
			t.Fatalf("entries = %v, want custom marker.lua", entries)
		}
	})

	t.Run("sibling starlink dir", func(t *testing.T) {
		t.Setenv("BCN_FIXTURE_AUDIT_TAP_DIR", "")
		root := t.TempDir()
		harnessDir := filepath.Join(root, "harness")
		starlinkDir := filepath.Join(root, "starlink")
		if err := os.MkdirAll(harnessDir, 0o700); err != nil {
			t.Fatal(err)
		}
		writeMinimalTap(t, starlinkDir)
		outZip := filepath.Join(t.TempDir(), "tap.zip")
		if err := packageAuditTap(harnessDir, outZip); err != nil {
			t.Fatalf("packageAuditTap: %v", err)
		}
		entries := zipEntries(t, outZip)
		if !slices.Contains(entries, "marker.lua") {
			t.Fatalf("entries = %v, want sibling marker.lua", entries)
		}
	})

	t.Run("embedded fallback", func(t *testing.T) {
		t.Setenv("BCN_FIXTURE_AUDIT_TAP_DIR", "")
		tmp := t.TempDir()
		outZip := filepath.Join(tmp, "tap.zip")
		if err := packageAuditTap(filepath.Join(tmp, "standalone-harness"), outZip); err != nil {
			t.Fatalf("packageAuditTap: %v", err)
		}
		entries := zipEntries(t, outZip)
		if !slices.Contains(entries, "plugin.toml") || !slices.Contains(entries, "main.lua") {
			t.Fatalf("entries = %v, want plugin.toml and main.lua", entries)
		}
	})
}
