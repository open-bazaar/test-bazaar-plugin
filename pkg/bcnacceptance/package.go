package bcnacceptance

import (
	"archive/zip"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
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
	readmeRe = regexp.MustCompile(`(?i)^README(?:\.[^.]+)?\.md$`)
	ansiRe   = regexp.MustCompile(`\x1b\[[0-9;]*[a-zA-Z]`)
)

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
		if ku == "PATH" {
			_, v, _ := strings.Cut(kv, "=")
			var kept []string
			for _, seg := range filepath.SplitList(v) {
				norm := filepath.ToSlash(filepath.Clean(seg))
				if strings.HasSuffix(norm, "/.bcn/bin") || norm == ".bcn/bin" {
					continue
				}
				kept = append(kept, seg)
			}
			out = append(out, k+"="+strings.Join(kept, string(os.PathListSeparator)))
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

// InstallPluginZip installs a packaged plugin.zip with `bcn plugin install --approve`,
// approving the permissions its manifest asks for, and returns what bcn printed.
func InstallPluginZip(bcnBin, homeDir, zipPath string) (string, error) {
	return RunBCN(bcnBin, homeDir, nil, "plugin", "install", zipPath, "--approve")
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

// RandomUUID generates a random RFC 4122 version 4 UUID.
func RandomUUID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}
