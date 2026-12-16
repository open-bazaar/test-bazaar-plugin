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

	var cmd *exec.Cmd
	if strings.TrimSpace(*driverCmdFlag) != "" {
		cmd = exec.Command("bash", "-euo", "pipefail", "-c", *driverCmdFlag)
		cmd.Dir = absPluginDir
	} else if strings.TrimSpace(*driverGoDirFlag) != "" {
		dir := *driverGoDirFlag
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(absPluginDir, dir)
		}
		cmd = exec.Command("go", "test", "-v", "-timeout", "0", "-count=1", "-run", *driverGoRunFlag, "./...")
		cmd.Dir = dir
	} else {
		fatal("either --driver-cmd or --driver-go-dir must be specified")
	}

	cmd.Env = env
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		fatal("channel acceptance driver failed: %v", err)
	}
	fmt.Printf("PASS: %s channel acceptance succeeded\n", manifest.Name)
}

func fatal(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "ERROR: "+format+"\n", args...)
	os.Exit(1)
}
