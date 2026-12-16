package channeltest

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-bazaar/test-bazaar-plugin/pkg/bcnacceptance"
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

func TestResolveAuditTapDir(t *testing.T) {
	t.Run("env override", func(t *testing.T) {
		want := filepath.Join(t.TempDir(), "custom-tap")
		t.Setenv("BCN_FIXTURE_AUDIT_TAP_DIR", want)
		got, err := resolveAuditTapDir(t.TempDir(), "")
		if err != nil {
			t.Fatalf("resolveAuditTapDir: %v", err)
		}
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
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
		if err := os.MkdirAll(starlinkDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(starlinkDir, "plugin.toml"), []byte("name = \"e2e-audit-tap\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := resolveAuditTapDir(t.TempDir(), harnessDir)
		if err != nil {
			t.Fatalf("resolveAuditTapDir: %v", err)
		}
		if got != starlinkDir {
			t.Fatalf("got %q, want %q", got, starlinkDir)
		}
	})

	t.Run("embedded fallback", func(t *testing.T) {
		t.Setenv("BCN_FIXTURE_AUDIT_TAP_DIR", "")
		tmp := t.TempDir()
		got, err := resolveAuditTapDir(tmp, filepath.Join(tmp, "standalone-harness"))
		if err != nil {
			t.Fatalf("resolveAuditTapDir: %v", err)
		}
		manifest, err := bcnacceptance.ParsePluginManifest(got)
		if err != nil {
			t.Fatalf("ParsePluginManifest(%q): %v", got, err)
		}
		if manifest.Name != bcnacceptance.FixtureAuditTap || manifest.Kind != "starlink" {
			t.Fatalf("unexpected manifest: %+v", manifest)
		}
		zipPath := filepath.Join(tmp, "tap.zip")
		if _, err := bcnacceptance.PackagePluginDir(got, zipPath); err != nil {
			t.Fatalf("PackagePluginDir: %v", err)
		}
	})
}
