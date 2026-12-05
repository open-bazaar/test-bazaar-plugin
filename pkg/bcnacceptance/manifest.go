package bcnacceptance

import (
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"

	"github.com/BurntSushi/toml"
)

// PluginManifest is a plugin's plugin.toml.
type PluginManifest struct {
	Name        string                  `toml:"name"`
	Version     string                  `toml:"version"`
	Kind        string                  `toml:"kind"`
	Main        string                  `toml:"main"`
	Description string                  `toml:"description"`
	Permissions PluginPermissions       `toml:"permissions"`
	Options     map[string]PluginOption `toml:"options"`
	Locales     map[string]string       `toml:"locales"`
}

// PluginPermissions are what a package asks to do.
type PluginPermissions struct {
	Network      []string `toml:"network"`
	PrivateHosts []string `toml:"private_hosts"`
	Exec         []string `toml:"exec"`
	FSRead       []string `toml:"fs_read"`
	Env          []string `toml:"env"`
	Attachments  bool     `toml:"attachments"`
	HostAPI      []string `toml:"host_api"`
}

// PluginOption is one option an agent's configuration gives the plugin.
type PluginOption struct {
	Type        string `toml:"type"`
	Description string `toml:"description"`
	Default     any    `toml:"default"`
	Enum        []any  `toml:"enum"`
	Required    bool   `toml:"required"`
	WriteOnly   bool   `toml:"write_only"`
}

var (
	namePattern   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	semverPattern = regexp.MustCompile(`^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)(?:-[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?$`)
	execPattern   = regexp.MustCompile(`^[A-Za-z0-9._+-]+$`)
)

// ParsePluginManifest reads and checks pluginDir/plugin.toml the way `bcn plugin
// install` does, so a manifest the node would refuse fails here with the same reason.
func ParsePluginManifest(pluginDir string) (PluginManifest, error) {
	file := filepath.Join(pluginDir, "plugin.toml")
	data, err := os.ReadFile(file)
	if err != nil {
		return PluginManifest{}, err
	}
	m, err := ParseManifest(data)
	if err != nil {
		return m, err
	}
	if m.Main != "" {
		if _, err := os.Stat(filepath.Join(pluginDir, filepath.FromSlash(m.Main))); err != nil {
			return m, fmt.Errorf("plugin.toml: main %s is not in the plugin directory", m.Main)
		}
	}
	return m, nil
}

// ParseManifest decodes plugin.toml, refusing unknown keys and permissions the kind
// may not ask for.
func ParseManifest(data []byte) (PluginManifest, error) {
	var m PluginManifest
	meta, err := toml.Decode(string(data), &m)
	if err != nil {
		return m, fmt.Errorf("plugin.toml: %w", err)
	}
	if undecoded := meta.Undecoded(); len(undecoded) > 0 {
		return m, fmt.Errorf("plugin.toml: unknown key %s", undecoded[0])
	}
	switch {
	case !namePattern.MatchString(m.Name):
		return m, fmt.Errorf("plugin.toml: name %q must be lower case letters, digits and hyphens", m.Name)
	case !semverPattern.MatchString(m.Version):
		return m, fmt.Errorf("plugin.toml: version %q is not semantic", m.Version)
	case !slices.Contains([]string{"channel", "harness", "starlink", "locale"}, m.Kind):
		return m, fmt.Errorf("plugin.toml: kind %q is not channel, harness, starlink or locale", m.Kind)
	case m.Kind == "locale" && (m.Main != "" || len(m.Locales) == 0 || len(m.Options) != 0):
		return m, fmt.Errorf("plugin.toml: locale packages require catalogs and cannot declare main or options")
	case m.Kind != "locale" && (!fs.ValidPath(m.Main) || path.Ext(m.Main) != ".lua"):
		return m, fmt.Errorf("plugin.toml: main %q must be a .lua file in the package", m.Main)
	}
	for _, name := range m.Locales {
		if !fs.ValidPath(name) || path.Ext(name) != ".json" {
			return m, fmt.Errorf("plugin.toml: locale %q must be a JSON file in the package", name)
		}
	}
	for _, field := range m.Permissions.Env {
		if _, ok := m.Options[field]; !ok {
			return m, fmt.Errorf("plugin.toml: env %q is not one of its options", field)
		}
	}
	p := m.Permissions
	refuse := func(name string) error {
		return fmt.Errorf("plugin.toml: a %s plugin cannot ask for %s", m.Kind, name)
	}
	if m.Kind == "locale" && (len(p.Network)+len(p.PrivateHosts)+len(p.Exec)+len(p.FSRead)+len(p.Env)+len(p.HostAPI) > 0 || p.Attachments) {
		return m, refuse("permissions")
	}
	if m.Kind != "harness" && len(p.Exec) > 0 {
		return m, refuse("exec")
	}
	if m.Kind != "harness" && m.Kind != "starlink" && len(p.FSRead) > 0 {
		return m, refuse("fs_read")
	}
	if m.Kind != "channel" && p.Attachments {
		return m, refuse("attachments")
	}
	if m.Kind != "starlink" && len(p.HostAPI) > 0 {
		return m, refuse("host_api")
	}
	for _, name := range p.Exec {
		if !execPattern.MatchString(name) {
			return m, fmt.Errorf("plugin.toml: exec %q must be a bare executable name", name)
		}
	}
	return m, nil
}
