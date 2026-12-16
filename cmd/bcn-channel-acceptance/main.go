package main

import (
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/open-bazaar/test-bazaar-plugin/pkg/bcnacceptance"
)

func main() {
	pluginDirFlag := flag.String("plugin-dir", ".", "Path to channel plugin directory containing plugin.toml")
	bcnBinFlag := flag.String("bcn-bin", "", "Path to bcn binary (defaults to BCN_BIN or PATH)")
	repoRootFlag := flag.String("repo-root", "", "Root of test-bazaar-plugin repository (contains fixtures/harness)")
	driverCmdFlag := flag.String("driver-cmd", "", "Shell command executing the channel's live E2E driver")
	driverGoDirFlag := flag.String("driver-go-dir", "", "Go module directory containing live E2E tests (runs `go test -v -count=1 -run <pattern> ./...`)")
	driverGoRunFlag := flag.String("driver-go-run", "TestLive", "Test regex passed to `go test -run` when --driver-go-dir is set")
	skipFlag := flag.String("skip-scenarios", os.Getenv("BCN_SKIP_SCENARIOS"), "CSV list of channel scenarios to skip")
	artifactsFlag := flag.String("artifacts", os.Getenv("BCN_E2E_ARTIFACTS"), "Artifacts directory")
	flag.Parse()

	absPluginDir, err := filepath.Abs(*pluginDirFlag)
	if err != nil {
		fatal("resolve plugin-dir: %v", err)
	}
	manifest, err := bcnacceptance.ParsePluginManifest(absPluginDir)
	if err != nil {
		fatal("parse manifest: %v", err)
	}
	if manifest.Kind != "channel" {
		fatal("plugin %s has kind=%q, expected channel", manifest.Name, manifest.Kind)
	}

	bcnBin, err := bcnacceptance.ResolveBCNBin(*bcnBinFlag)
	if err != nil {
		fatal("%v", err)
	}

	repoRoot := strings.TrimSpace(*repoRootFlag)
	if repoRoot == "" {
		if wd, err := os.Getwd(); err == nil {
			if _, statErr := os.Stat(filepath.Join(wd, "fixtures", "harness", "plugin.toml")); statErr == nil {
				repoRoot = wd
			}
		}
	}
	if repoRoot == "" {
		fatal("could not locate test-bazaar-plugin fixtures/harness; pass --repo-root")
	}
	fixtureHarnessDir := filepath.Join(repoRoot, "fixtures", "harness")
	fixtureAuditTapDir := filepath.Join(repoRoot, "fixtures", "starlink")

	artDir, err := bcnacceptance.ArtifactDir(*artifactsFlag, manifest.Name+"-e2e")
	if err != nil {
		fatal("%v", err)
	}

	env := append(os.Environ(),
		"BCN_BIN="+bcnBin,
		"BCN_REQUIRE_LIVE_E2E=1",
		"BCN_CHANNEL_PLUGIN_DIR="+absPluginDir,
		"BCN_CHANNEL_PLUGIN_NAME="+manifest.Name,
		"BCN_FIXTURE_HARNESS_DIR="+fixtureHarnessDir,
		"BCN_FIXTURE_AUDIT_TAP_DIR="+fixtureAuditTapDir,
		"BCN_SKIP_SCENARIOS="+strings.TrimSpace(*skipFlag),
		"BCN_E2E_ARTIFACTS="+artDir,
	)

	var (
		cmd     *exec.Cmd
		cleanup func()
	)
	if strings.TrimSpace(*driverCmdFlag) != "" {
		cmd = exec.Command("bash", "-euo", "pipefail", "-c", *driverCmdFlag)
		cmd.Dir = absPluginDir
	} else if strings.TrimSpace(*driverGoDirFlag) != "" {
		dir := *driverGoDirFlag
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(absPluginDir, dir)
		}
		if resolved, err := filepath.EvalSymlinks(dir); err == nil {
			dir = resolved
		}
		var workFile string
		workFile, cleanup, err = prepareGoWork(repoRoot, dir)
		if err != nil {
			fatal("prepare go.work: %v", err)
		}
		if workFile != "" {
			env = setEnv(env, "GOWORK", workFile)
		}
		cmd = exec.Command("go", "test", "-v", "-timeout", "0", "-count=1", "-run", *driverGoRunFlag, "./...")
		cmd.Dir = dir
	} else {
		fatal("either --driver-cmd or --driver-go-dir must be specified")
	}

	cmd.Env = env
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	runErr := cmd.Run()
	if cleanup != nil {
		cleanup()
	}
	if runErr != nil {
		fatal("channel acceptance driver failed: %v", runErr)
	}
	fmt.Printf("PASS: %s channel acceptance succeeded\n", manifest.Name)
}

func prepareGoWork(repoRoot, moduleDir string) (string, func(), error) {
	absRepo, err := filepath.Abs(repoRoot)
	if err != nil {
		return "", nil, err
	}
	if resolved, err := filepath.EvalSymlinks(absRepo); err == nil {
		absRepo = resolved
	}
	absMod, err := filepath.Abs(moduleDir)
	if err != nil {
		return "", nil, err
	}
	if resolved, err := filepath.EvalSymlinks(absMod); err == nil {
		absMod = resolved
	}
	if _, err := os.Stat(filepath.Join(absRepo, "go.mod")); err != nil {
		return "", nil, nil
	}
	if _, err := os.Stat(filepath.Join(absMod, "go.mod")); err != nil {
		return "", nil, nil
	}
	tmp, err := os.MkdirTemp("", "bcn-channel-gowork-*")
	if err != nil {
		return "", nil, err
	}
	if resolved, err := filepath.EvalSymlinks(tmp); err == nil {
		tmp = resolved
	}
	cleanup := func() { _ = os.RemoveAll(tmp) }
	args := []string{"work", "init", absRepo}
	if absMod != absRepo {
		args = append(args, absMod)
	}
	initCmd := exec.Command("go", args...)
	initCmd.Dir = tmp
	if out, err := initCmd.CombinedOutput(); err != nil {
		cleanup()
		return "", nil, fmt.Errorf("go %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return filepath.Join(tmp, "go.work"), cleanup, nil
}

func setEnv(env []string, key, value string) []string {
	out := make([]string, 0, len(env)+1)
	for _, entry := range env {
		if k, _, ok := strings.Cut(entry, "="); ok && strings.EqualFold(k, key) {
			continue
		}
		out = append(out, entry)
	}
	return append(out, key+"="+value)
}

func fatal(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "ERROR: "+format+"\n", args...)
	os.Exit(1)
}
