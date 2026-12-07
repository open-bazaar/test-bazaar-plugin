package bcnacceptance

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/BurntSushi/toml"
)

// PackageEmbedFS deterministically zips all files under subdir of fsys into outZip.
func PackageEmbedFS(fsys fs.FS, subdir, outZip string) ([]string, error) {
	sub, err := fs.Sub(fsys, subdir)
	if err != nil {
		return nil, fmt.Errorf("sub fs %s: %w", subdir, err)
	}
	var rels []string
	if err := fs.WalkDir(sub, ".", func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() || p == "." {
			return nil
		}
		rels = append(rels, p)
		return nil
	}); err != nil {
		return nil, fmt.Errorf("walk embed %s: %w", subdir, err)
	}
	sort.Strings(rels)

	if err := os.MkdirAll(filepath.Dir(outZip), 0o755); err != nil {
		return nil, fmt.Errorf("mkdir zip parent: %w", err)
	}
	f, err := os.Create(outZip)
	if err != nil {
		return nil, fmt.Errorf("create zip %s: %w", outZip, err)
	}
	zw := zip.NewWriter(f)
	for _, rel := range rels {
		data, err := fs.ReadFile(sub, rel)
		if err != nil {
			_ = zw.Close()
			_ = f.Close()
			return nil, fmt.Errorf("read %s: %w", rel, err)
		}
		hdr := &zip.FileHeader{
			Name:     rel,
			Method:   zip.Deflate,
			Modified: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		}
		hdr.SetMode(0o644)
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			_ = zw.Close()
			_ = f.Close()
			return nil, fmt.Errorf("zip create %s: %w", rel, err)
		}
		if _, err := w.Write(data); err != nil {
			_ = zw.Close()
			_ = f.Close()
			return nil, fmt.Errorf("zip write %s: %w", rel, err)
		}
	}
	if err := zw.Close(); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("close zip writer: %w", err)
	}
	if err := f.Close(); err != nil {
		return nil, fmt.Errorf("close zip file: %w", err)
	}
	return rels, nil
}

// DataDir is where a node started with --home homeDir keeps its data:
// config.toml, bcn.sock, node.sqlite3 and the agent workspaces.
func DataDir(homeDir string) string {
	return filepath.Join(homeDir, ".bcn")
}

// CopyFixtureAttachment writes fixtures/harness/attachment.txt into the agent's workspace.
func CopyFixtureAttachment(fsys fs.FS, homeDir, agentID string) ([]byte, error) {
	raw, err := fs.ReadFile(fsys, "harness/attachment.txt")
	if err != nil {
		return nil, fmt.Errorf("read embedded fixture attachment: %w", err)
	}
	wsDir := filepath.Join(DataDir(homeDir), "workspaces", agentID)
	if err := os.MkdirAll(wsDir, 0o700); err != nil {
		return nil, fmt.Errorf("mkdir agent workspace: %w", err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "attachment.txt"), raw, 0o600); err != nil {
		return nil, fmt.Errorf("write workspace attachment: %w", err)
	}
	return raw, nil
}

// FixtureChannel and FixtureHarness are the plugin names of the shared fixtures.
const (
	FixtureChannel = "e2e-channel"
	FixtureHarness = "e2e-harness"
)

// NodeAgent is one [[agents]] entry of the node's config.toml. Each channel and
// harness entry names its plugin under "kind"; its other keys are that plugin's
// options.
type NodeAgent struct {
	ID          string           `toml:"id"`
	Name        string           `toml:"name"`
	Mode        string           `toml:"mode"`
	Sandbox     string           `toml:"sandbox,omitempty"`
	IdleTimeout float64          `toml:"idle_timeout"`
	Harness     []map[string]any `toml:"harness"`
	Channel     []map[string]any `toml:"channel"`
}

// Provider is a channel or harness entry for plugin kind with options.
func Provider(kind string, options map[string]any) map[string]any {
	p := map[string]any{"kind": kind}
	for k, v := range options {
		if v != nil {
			p[k] = v
		}
	}
	return p
}

// WriteNodeConfig writes the node's config.toml for agents. Logs go to the node's
// stderr as JSON lines; with a tap, the e2e-audit-tap starlink forwards the audit
// records and harness events to it.
func WriteNodeConfig(homeDir string, tap *AuditTap, agents ...NodeAgent) error {
	doc := struct {
		Version  string           `toml:"version"`
		Logging  map[string]any   `toml:"logging"`
		Agents   []NodeAgent      `toml:"agents"`
		Starlink []map[string]any `toml:"starlink,omitempty"`
	}{
		Version: "6",
		Logging: map[string]any{"format": "json", "level": "info"},
		Agents:  agents,
	}
	if tap != nil {
		doc.Starlink = []map[string]any{Provider(FixtureAuditTap, map[string]any{"server": tap.URL()})}
	}
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(doc); err != nil {
		return fmt.Errorf("encode config.toml: %w", err)
	}
	if err := os.MkdirAll(DataDir(homeDir), 0o700); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(DataDir(homeDir), "config.toml"), buf.Bytes(), 0o600)
}

// WriteChannelNodeConfig writes a config.toml whose agent speaks through the channel
// plugin channelName, configured with opts, and answers with the e2e-harness fixture.
func WriteChannelNodeConfig(homeDir, agentID, agentName, channelName string, opts map[string]any) error {
	if agentName == "" {
		agentName = "Channel Test"
	}
	return WriteNodeConfig(homeDir, nil, NodeAgent{
		ID: agentID, Name: agentName, Mode: "dangerous_individual", Sandbox: "danger-full-access",
		Channel: []map[string]any{Provider(channelName, opts)},
		Harness: []map[string]any{Provider(FixtureHarness, nil)},
	})
}

// WriteHarnessNodeConfig writes a config.toml whose agent runs the harness plugin
// harnessName with opts and speaks through the e2e-channel fixture at serverURL, with
// the node's audit records and harness events forwarded to tap.
func WriteHarnessNodeConfig(homeDir, agentID, harnessName, serverURL, sandbox string, idleTimeout float64, opts map[string]any, tap *AuditTap) error {
	if sandbox == "" {
		sandbox = "workspace-write"
	}
	return WriteNodeConfig(homeDir, tap, NodeAgent{
		ID: agentID, Name: "Assistant", Mode: "session", Sandbox: sandbox, IdleTimeout: idleTimeout,
		Channel: []map[string]any{Provider(FixtureChannel, map[string]any{"server": serverURL})},
		Harness: []map[string]any{Provider(harnessName, opts)},
	})
}
