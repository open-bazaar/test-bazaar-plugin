package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/open-bazaar/test-bazaar-plugin/pkg/bcnacceptance"
)

func main() {
	pluginDir := flag.String("plugin-dir", ".", "Path to plugin directory containing plugin.toml")
	bcnBinFlag := flag.String("bcn-bin", "", "Path to bcn binary (defaults to BCN_BIN or PATH)")
	flag.Parse()

	absPluginDir, err := filepath.Abs(*pluginDir)
	if err != nil {
		fatal("resolve plugin-dir: %v", err)
	}

	manifest, err := bcnacceptance.ParsePluginManifest(absPluginDir)
	if err != nil {
		fatal("parse manifest: %v", err)
	}
	fmt.Printf("Manifest: name=%s version=%s kind=%s main=%s\n", manifest.Name, manifest.Version, manifest.Kind, manifest.Main)

	bcnBin, err := bcnacceptance.ResolveBCNBin(*bcnBinFlag)
	if err != nil {
		fatal("%v", err)
	}

	tmpDir, err := os.MkdirTemp("", "bcn-plugin-check-*")
	if err != nil {
		fatal("mkdirtemp: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	zipPath := filepath.Join(tmpDir, "plugin.zip")
	files, err := bcnacceptance.PackagePluginDir(absPluginDir, zipPath)
	if err != nil {
		fatal("package plugin: %v", err)
	}
	if len(files) == 0 {
		fatal("packaged plugin archive is empty")
	}

	hasManifest := false
	hasEntry := false
	entryPosix := manifest.Main
	for _, f := range files {
		if f == "plugin.toml" {
			hasManifest = true
		}
		if f == entryPosix {
			hasEntry = true
		}
		if strings.HasPrefix(f, "tests/") || strings.HasPrefix(f, "test/") || strings.HasPrefix(f, ".github/") {
			fatal("unexpected non-runtime file in plugin.zip: %s", f)
		}
	}
	if !hasManifest {
		fatal("plugin.toml missing from packaged zip: %v", files)
	}
	if manifest.Main != "" && !hasEntry {
		fatal("main %q missing from packaged zip: %v", entryPosix, files)
	}
	fmt.Printf("Packaged %d files cleanly into %s\n", len(files), filepath.Base(zipPath))

	homeDir := filepath.Join(tmpDir, "home")
	out, err := bcnacceptance.InstallPluginZip(bcnBin, homeDir, zipPath)
	if err != nil {
		fatal("bcn plugin install: %v", err)
	}
	fmt.Print(out)
	listOut, err := bcnacceptance.RunBCN(bcnBin, homeDir, nil, "plugin", "list")
	if err != nil {
		fatal("bcn plugin list: %v", err)
	}
	if !strings.Contains(listOut, manifest.Name) || !strings.Contains(listOut, manifest.Version) {
		fatal("bcn plugin list misses %s %s:\n%s", manifest.Name, manifest.Version, listOut)
	}
	showOut, err := bcnacceptance.RunBCN(bcnBin, homeDir, nil, "plugin", "show", manifest.Name)
	if err != nil {
		fatal("bcn plugin show: %v", err)
	}
	if !strings.Contains(showOut, manifest.Name+" "+manifest.Version+" ("+manifest.Kind+")") {
		fatal("bcn plugin show misses %s %s (%s):\n%s", manifest.Name, manifest.Version, manifest.Kind, showOut)
	}
	fmt.Print(showOut)
	fmt.Printf("Verified install + list + show for %s %s\n", manifest.Name, manifest.Version)
}

func fatal(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "ERROR: "+format+"\n", args...)
	os.Exit(1)
}
