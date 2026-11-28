package bcnacceptance

import (
	"archive/zip"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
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

// WriteHarnessNodeConfig writes a minimal BCN config.toml binding channel-e2e and pluginID.
func WriteHarnessNodeConfig(homeDir, agentID, pluginID, channelURL, sandbox string, idleTimeout int, opts map[string]any) error {
	if sandbox == "" {
		sandbox = "workspace-write"
	}
	var hOpts strings.Builder
	keys := make([]string, 0, len(opts))
	for k := range opts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v := opts[k]
		if v == nil {
			continue
		}
		switch tv := v.(type) {
		case string:
			if tv != "" {
				fmt.Fprintf(&hOpts, "%s = %q\n", k, tv)
			}
		case bool:
			fmt.Fprintf(&hOpts, "%s = %t\n", k, tv)
		case float64:
			if tv == float64(int64(tv)) {
				fmt.Fprintf(&hOpts, "%s = %d\n", k, int64(tv))
			} else {
				fmt.Fprintf(&hOpts, "%s = %g\n", k, tv)
			}
		case int:
			fmt.Fprintf(&hOpts, "%s = %d\n", k, tv)
		default:
			fmt.Fprintf(&hOpts, "%s = %q\n", k, fmt.Sprint(tv))
		}
	}
	cfg := fmt.Sprintf(`version = 1
revision = 1

[[agents]]
id = %q
name = "Assistant"
mode = "session"
sandbox = %q
idle_timeout = %d

[[agents.channels]]
id = "channel-e2e-1"
plugin = "channel-e2e"

[agents.channels.options]
baseUrl = %q

[[agents.harnesses]]
id = "%s-1"
plugin = %q

[agents.harnesses.options]
%s`, agentID, sandbox, idleTimeout, channelURL, pluginID, pluginID, hOpts.String())
	return os.WriteFile(filepath.Join(homeDir, "config.toml"), []byte(cfg), 0o600)
}
