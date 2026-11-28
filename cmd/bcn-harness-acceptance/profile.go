package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/open-bazaar/test-bazaar-plugin/pkg/bcnacceptance"
)

// HarnessProfile defines plugin-specific configuration for the shared harness acceptance suite.
type HarnessProfile struct {
	SkipScenarios         []string       `json:"skip_scenarios,omitempty"`
	FullAccessScenarios   []string       `json:"full_access_scenarios,omitempty"`
	APIKeyEnv             string         `json:"api_key_env,omitempty"`
	APIKeyOption          string         `json:"api_key_option,omitempty"`
	ModelOption           string         `json:"model_option,omitempty"`
	PluginOptions         map[string]any `json:"plugin_options,omitempty"`
	InspectMCPTool        bool           `json:"inspect_mcp_tool,omitempty"`
	MCPPromptTool         string         `json:"mcp_prompt_tool,omitempty"`
	MCPApprovalAction     string         `json:"mcp_approval_action,omitempty"`
	CommandApprovalAction string         `json:"command_approval_action,omitempty"`
	SteerInput            string         `json:"steer_input,omitempty"`
	ProcessMatch          []string       `json:"process_match,omitempty"`
	ProcessEnvKey         string         `json:"process_env_key,omitempty"`
	InstructionFiles      []string       `json:"instruction_files,omitempty"`
	RefreshFile           string         `json:"refresh_file,omitempty"`
	RefreshWaitSeconds    int            `json:"refresh_wait_seconds,omitempty"`
	BackgroundHint        string         `json:"background_hint,omitempty"`
	PrepareScript         string         `json:"prepare_script,omitempty"`
}

func defaultProfile() HarnessProfile {
	return HarnessProfile{
		FullAccessScenarios:   []string{"full-access"},
		APIKeyOption:          "apiKey",
		ModelOption:           "model",
		MCPPromptTool:         "mcp__test__get_value",
		CommandApprovalAction: "command_execution",
		SteerInput:            "Please keep your reply brief.",
		InstructionFiles:      []string{"AGENTS.md"},
		RefreshFile:           "AGENTS.md",
		RefreshWaitSeconds:    3,
		BackgroundHint:        "with the Bash tool's `run_in_background` option, without a trailing `&`. Keep that background task running after this turn.",
	}
}

func loadProfile(pluginDir, profilePath string) (HarnessProfile, error) {
	p := defaultProfile()
	if strings.TrimSpace(profilePath) == "" {
		candidate := filepath.Join(pluginDir, "tests", "acceptance.json")
		if _, err := os.Stat(candidate); err == nil {
			profilePath = candidate
		}
	}
	if strings.TrimSpace(profilePath) == "" {
		return p, nil
	}
	if !filepath.IsAbs(profilePath) {
		joined := filepath.Join(pluginDir, profilePath)
		if _, err := os.Stat(joined); err == nil {
			profilePath = joined
		}
	}
	raw, err := os.ReadFile(profilePath)
	if err != nil {
		return p, fmt.Errorf("read profile %s: %w", profilePath, err)
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return p, fmt.Errorf("parse profile %s: %w", profilePath, err)
	}
	if p.APIKeyOption == "" {
		p.APIKeyOption = "apiKey"
	}
	if p.ModelOption == "" {
		p.ModelOption = "model"
	}
	if p.MCPPromptTool == "" {
		p.MCPPromptTool = "mcp__test__get_value"
	}
	if p.CommandApprovalAction == "" {
		p.CommandApprovalAction = "command_execution"
	}
	if p.SteerInput == "" {
		p.SteerInput = "Please keep your reply brief."
	}
	if len(p.InstructionFiles) == 0 {
		p.InstructionFiles = []string{"AGENTS.md"}
	}
	if p.RefreshFile == "" {
		p.RefreshFile = p.InstructionFiles[len(p.InstructionFiles)-1]
	}
	if p.RefreshWaitSeconds <= 0 {
		p.RefreshWaitSeconds = 3
	}
	if p.BackgroundHint == "" {
		p.BackgroundHint = "with the Bash tool's `run_in_background` option, without a trailing `&`. Keep that background task running after this turn."
	}
	if len(p.FullAccessScenarios) == 0 {
		p.FullAccessScenarios = []string{"full-access"}
	}
	return p, nil
}

func (p HarnessProfile) isFullAccess(scenario string) bool {
	for _, s := range p.FullAccessScenarios {
		if strings.EqualFold(strings.TrimSpace(s), scenario) {
			return true
		}
	}
	return false
}

func (p HarnessProfile) skipSet(extraCSV string) map[string]bool {
	out := bcnacceptance.ParseCSVSet(extraCSV)
	for _, s := range p.SkipScenarios {
		k := strings.ToLower(strings.TrimSpace(s))
		if k != "" {
			out[k] = true
		}
	}
	return out
}

func writeNodeConfig(homeDir, agentID, pluginID, channelURL, sandbox string, idleTimeout int, opts map[string]any) error {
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
