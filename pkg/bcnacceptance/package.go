package bcnacceptance

import (
	"archive/zip"
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
)

var excludedTopLevel = map[string]bool{
	"README.md":         true,
	"CHANGELOG.md":      true,
	"screenshots":       true,
	"docs":              true,
	"dist":              true,
	"scripts":           true,
	"tests":             true,
	"test":              true,
	"node_modules":      true,
	"package.json":      true,
	"package-lock.json": true,
	"tsconfig.json":     true,
	"plugin.zip":        true,
	"plugin.zip.sha256": true,
	"SHA256SUMS.txt":    true,
}

var (
	readmeRe       = regexp.MustCompile(`(?i)^README(?:\.[^.]+)?\.md$`)
	ansiRe         = regexp.MustCompile(`\x1b\[[0-9;]*[a-zA-Z]`)
	approvalHashRe = regexp.MustCompile(`Approval Hash:?\s+([0-9a-f]{64})`)
)

// PluginManifest holds top-level metadata parsed from plugin.toml.
type PluginManifest struct {
	ID             string
	Name           string
	Version        string
	Kind           string
	Entry          string
	MinHostVersion string
}

// ParsePluginManifest reads top-level string fields from plugin.toml.
func ParsePluginManifest(pluginDir string) (PluginManifest, error) {
	path := filepath.Join(pluginDir, "plugin.toml")
	f, err := os.Open(path)
	if err != nil {
		return PluginManifest{}, fmt.Errorf("open %s: %w", path, err)
	}
	defer f.Close()

	var m PluginManifest
	inSection := false
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") {
			inSection = true
			continue
		}
		if inSection {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key := strings.TrimSpace(k)
		val := strings.TrimSpace(v)
		// Strip trailing inline comment outside quotes.
		if strings.HasPrefix(val, `"`) {
			if unq, err := strconv.Unquote(extractQuoted(val)); err == nil {
				val = unq
			}
		} else if strings.HasPrefix(val, `'`) {
			if end := strings.IndexByte(val[1:], '\''); end >= 0 {
				val = val[1 : end+1]
			}
		}
		switch key {
		case "id":
			m.ID = val
		case "name":
			m.Name = val
		case "version":
			m.Version = val
		case "kind":
			m.Kind = val
		case "main", "entry":
			m.Entry = val
		case "min_host_version":
			m.MinHostVersion = val
		}
	}
	if err := sc.Err(); err != nil {
		return PluginManifest{}, fmt.Errorf("scan %s: %w", path, err)
	}
	if m.ID == "" {
		return PluginManifest{}, fmt.Errorf("%s missing top-level id", path)
	}
	if m.Kind == "" {
		return PluginManifest{}, fmt.Errorf("%s missing top-level kind", path)
	}
	if m.Version == "" {
		return PluginManifest{}, fmt.Errorf("%s missing top-level version", path)
	}
	if m.Entry == "" {
		return PluginManifest{}, fmt.Errorf("%s missing top-level main", path)
	}
	return m, nil
}

func extractQuoted(s string) string {
	escaped := false
	for i := 1; i < len(s); i++ {
		if escaped {
			escaped = false
			continue
		}
		if s[i] == '\\' {
			escaped = true
			continue
		}
		if s[i] == '"' {
			return s[:i+1]
		}
	}
	return s
}

// IsExcludedRel reports whether relPosix is excluded from a plugin.zip package.
func IsExcludedRel(relPosix string) bool {
	parts := strings.Split(relPosix, "/")
	if len(parts) == 0 || relPosix == "" {
		return true
	}
	for _, p := range parts {
		if strings.HasPrefix(p, ".") {
			return true
		}
	}
	if excludedTopLevel[parts[0]] {
		return true
	}
	if len(parts) == 1 && readmeRe.MatchString(parts[0]) {
		return true
	}
	name := parts[len(parts)-1]
	for _, suffix := range []string{
		".test.lua", ".spec.lua", "_test.lua", "_spec.lua",
		".test.js", ".test.ts", ".spec.js",
	} {
		if strings.HasSuffix(name, suffix) {
			return true
		}
	}
	return false
}

// PackagePluginDir deterministically zips a plugin directory into outZip.
func PackagePluginDir(rootDir, outZip string) ([]string, error) {
	var rels []string
	err := filepath.WalkDir(rootDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == rootDir {
			return nil
		}
		rel, err := filepath.Rel(rootDir, path)
		if err != nil {
			return err
		}
		relPosix := filepath.ToSlash(rel)
		if IsExcludedRel(relPosix) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		rels = append(rels, relPosix)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("walk plugin dir %s: %w", rootDir, err)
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
		data, err := os.ReadFile(filepath.Join(rootDir, filepath.FromSlash(rel)))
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

// ResolveBCNBin locates the bcn binary from explicit override, BCN_BIN, or PATH.
func ResolveBCNBin(explicit string) (string, error) {
	if explicit != "" {
		if _, err := os.Stat(explicit); err != nil {
			return "", fmt.Errorf("bcn binary %q not accessible: %w", explicit, err)
		}
		return explicit, nil
	}
	if envBin := strings.TrimSpace(os.Getenv("BCN_BIN")); envBin != "" {
		if _, err := os.Stat(envBin); err != nil {
			return "", fmt.Errorf("BCN_BIN=%q not accessible: %w", envBin, err)
		}
		return envBin, nil
	}
	p, err := exec.LookPath("bcn")
	if err != nil {
		return "", fmt.Errorf("bcn binary not found in PATH and BCN_BIN is unset: %w", err)
	}
	return p, nil
}

// BuildGoBinary compiles a Go package directory into outPath (appending .exe on Windows).
func BuildGoBinary(srcDir, outPath string) (string, error) {
	if runtime.GOOS == "windows" && !strings.HasSuffix(strings.ToLower(outPath), ".exe") {
		outPath += ".exe"
	}
	cmd := exec.Command("go", "build", "-o", outPath, ".")
	cmd.Dir = srcDir
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("go build %s failed: %w\n%s", srcDir, err, string(out))
	}
	return outPath, nil
}

// CleanEnv strips host BCN/harness provider environment variables and applies extra overrides.
func CleanEnv(extra map[string]string) []string {
	overrideUpper := make(map[string]bool, len(extra))
	for k := range extra {
		overrideUpper[strings.ToUpper(k)] = true
	}
	var out []string
	for _, kv := range os.Environ() {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		ku := strings.ToUpper(k)
		if overrideUpper[ku] {
			continue
		}
		if strings.HasPrefix(ku, "BCN_") ||
			strings.HasPrefix(ku, "BCC_") ||
			strings.HasPrefix(ku, "CODEX_") ||
			strings.HasPrefix(ku, "CLAUDE_") ||
			strings.HasPrefix(ku, "ANTHROPIC_") ||
			strings.HasPrefix(ku, "OPENAI_") ||
			strings.HasPrefix(ku, "AGY_") ||
			strings.HasPrefix(ku, "GEMINI_") ||
			strings.HasPrefix(ku, "GOOGLE_") {
			continue
		}
		out = append(out, kv)
	}
	out = append(out, "NO_COLOR=1")
	for k, v := range extra {
		out = append(out, k+"="+v)
	}
	return out
}

// RunBCN executes a synchronous bcn CLI command with a clean environment.
func RunBCN(bcnBin, homeDir string, extraEnv map[string]string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	fullArgs := append([]string{"--home", homeDir}, args...)
	cmd := exec.CommandContext(ctx, bcnBin, fullArgs...)
	cmd.Env = CleanEnv(extraEnv)
	out, err := cmd.CombinedOutput()
	plain := ansiRe.ReplaceAllString(string(out), "")
	if err != nil {
		return plain, fmt.Errorf("bcn %v failed: %w\noutput:\n%s", args, err, plain)
	}
	return plain, nil
}

// InstallPluginZip inspects and installs a packaged plugin.zip with its approval hash.
func InstallPluginZip(bcnBin, homeDir, zipPath string) (string, error) {
	insp, err := RunBCN(bcnBin, homeDir, nil, "plugin", "inspect", "--dry-run", zipPath)
	if err != nil {
		return "", err
	}
	m := approvalHashRe.FindStringSubmatch(insp)
	if len(m) != 2 {
		return insp, fmt.Errorf("could not parse Approval Hash from bcn plugin inspect:\n%s", insp)
	}
	if _, err := RunBCN(bcnBin, homeDir, nil, "plugin", "install", zipPath, "--approve-hash", m[1]); err != nil {
		return insp, err
	}
	return insp, nil
}

// ReceiptOverrides allows tests to inject local overrides into receipts.json.
type ReceiptOverrides struct {
	ExecOverrides map[string]string `json:"execOverrides,omitempty"`
	Network       []string          `json:"network,omitempty"`
	PrivateHosts  []string          `json:"privateHosts,omitempty"`
}

// PatchReceiptOverrides updates overrides for pluginID in homeDir/plugins/receipts.json.
func PatchReceiptOverrides(homeDir, pluginID string, ov ReceiptOverrides) error {
	receiptsPath := filepath.Join(homeDir, "plugins", "receipts.json")
	raw, err := os.ReadFile(receiptsPath)
	if err != nil {
		return fmt.Errorf("read receipts.json: %w", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return fmt.Errorf("parse receipts.json: %w", err)
	}
	receipts, ok := doc["receipts"].(map[string]any)
	if !ok {
		return fmt.Errorf("receipts.json missing receipts map")
	}
	rec, ok := receipts[pluginID].(map[string]any)
	if !ok {
		return fmt.Errorf("receipts.json missing plugin %q", pluginID)
	}
	ovBytes, _ := json.Marshal(ov)
	var ovMap map[string]any
	_ = json.Unmarshal(ovBytes, &ovMap)
	rec["overrides"] = ovMap
	updated, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal receipts.json: %w", err)
	}
	if err := os.WriteFile(receiptsPath, append(updated, '\n'), 0o600); err != nil {
		return fmt.Errorf("write receipts.json: %w", err)
	}
	return nil
}

// RandomHex generates n random bytes formatted as lowercase hex.
func RandomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// ArtifactDir resolves and creates an artifact directory under base (or BCN_E2E_ARTIFACTS, or temp).
func ArtifactDir(base, subdir string) (string, error) {
	if strings.TrimSpace(base) == "" {
		base = strings.TrimSpace(os.Getenv("BCN_E2E_ARTIFACTS"))
	}
	if base == "" {
		return os.MkdirTemp("", "bcn-acceptance-"+subdir+"-*")
	}
	dir := filepath.Join(base, subdir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("mkdir artifact dir %s: %w", dir, err)
	}
	return dir, nil
}
