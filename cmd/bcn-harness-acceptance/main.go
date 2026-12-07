package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/open-bazaar/test-bazaar-plugin/pkg/bcnacceptance"
)

// mcpFeedbackLimit is how many times a turn that did not call the MCP tool is told to.
const mcpFeedbackLimit = 8

type mcpCallRecord struct {
	Server    string         `json:"server"`
	Tool      string         `json:"tool"`
	Arguments map[string]any `json:"arguments"`
	Result    map[string]any `json:"result"`
}

func readMCPCalls(path string) []mcpCallRecord {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []mcpCallRecord
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var r mcpCallRecord
		if err := json.Unmarshal(sc.Bytes(), &r); err == nil {
			out = append(out, r)
		}
	}
	return out
}

func parseEnvFile(path string) (map[string]string, error) {
	out := map[string]string{}
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return out, nil
		}
		return nil, err
	}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if ok && strings.TrimSpace(k) != "" {
			out[strings.TrimSpace(k)] = v
		}
	}
	return out, nil
}

func runPrepareScript(pluginDir, scriptPath string, env map[string]string) error {
	if strings.TrimSpace(scriptPath) == "" {
		return nil
	}
	resolved := scriptPath
	if !filepath.IsAbs(resolved) {
		resolved = filepath.Join(pluginDir, resolved)
	}
	cmd := exec.Command("bash", resolved)
	cmd.Dir = pluginDir
	cmd.Env = bcnacceptance.CleanEnv(env)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("prepare script %s failed: %w", resolved, err)
	}
	return nil
}

// bccCommand matches a shell command that invokes bcc.
var bccCommand = regexp.MustCompile(`(^|[^A-Za-z0-9_./-])bcc(\.cmd)?([\s"']|$)`)

// phase is what one wait for a turn observed.
type phase struct {
	Label            string                         `json:"phase"`
	SessionID        string                         `json:"session"`
	ProviderThreadID string                         `json:"provider_thread"`
	ProviderTurnID   string                         `json:"provider_turn"`
	State            string                         `json:"state"`
	Completion       string                         `json:"completion"`
	InputMessageID   string                         `json:"input_message_id,omitempty"`
	Entered          bool                           `json:"input_entered_native_turn"`
	BCCCalls         []string                       `json:"bcc_calls"`
	Outbound         []bcnacceptance.OutboundMsg    `json:"outbound"`
	Approvals        []bcnacceptance.ApprovalRecord `json:"interactions"`
	Tools            []bcnacceptance.TurnEvent      `json:"tools"`
	StartedTools     []bcnacceptance.TurnEvent      `json:"started_tools"`
	Steered          bool                           `json:"steered"`
	AcceptedSteering int                            `json:"accepted_steering"`
}

type finishOptions struct {
	steer          bool
	stopAtStarted  bool
	mcp            bool
	inputMessageID string
}

type turnTracker struct {
	inputMessageID string
	entered        bool
	received       bool
	requested      string
}

func newTurnTracker(inputMessageID string) *turnTracker {
	return &turnTracker{
		inputMessageID: inputMessageID,
		entered:        inputMessageID == "",
	}
}

func (t *turnTracker) observeAudit(ev bcnacceptance.AuditEvent) (steered bool) {
	switch ev.Name {
	case "channel.received":
		if t.inputMessageID != "" && ev.Str("provider_message_id") == t.inputMessageID {
			t.received = true
		}
	case "harness.turn.requested":
		if t.inputMessageID != "" && t.requested == "" {
			id, _ := ev.Payload["id"].(string)
			text, _ := ev.Payload["input_text"].(string)
			prefix := t.inputMessageID
			if len(prefix) > 8 {
				prefix = prefix[:8]
			}
			if id == "turn-"+t.inputMessageID || strings.Contains(text, "msg="+prefix) {
				t.requested = id
			}
		}
	case "harness.turn.steer.accepted":
		if t.received {
			t.entered = true
		}
		return true
	}
	return false
}

func (t *turnTracker) matchesTurn(turnID string) bool {
	if t.inputMessageID != "" && t.requested == "" && turnID == "turn-"+t.inputMessageID {
		t.requested = turnID
	}
	if t.requested != "" {
		if turnID != t.requested {
			return false
		}
		t.entered = true
		return true
	}
	return t.entered
}

func refreshFinishOptions(idx, total int, msgID string) finishOptions {
	return finishOptions{
		inputMessageID: msgID,
		stopAtStarted:  idx == total-1,
	}
}

func callString(call map[string]any, key string) string {
	v, _ := call[key].(string)
	return v
}

func callDetail(call map[string]any) map[string]any {
	d, _ := call["detail"].(map[string]any)
	return d
}

func pathContains(parent, target string) bool {
	rel, err := filepath.Rel(parent, target)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func resolveExisting(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return real
	}
	return abs
}

func prepareRuntimeDir(explicit string) (string, error) {
	explicit = strings.TrimSpace(explicit)
	if explicit == "" {
		return os.MkdirTemp("", "bcn-harness-e2e-*")
	}
	dir, err := filepath.Abs(explicit)
	if err != nil {
		return "", fmt.Errorf("resolve runtime-dir %q: %w", explicit, err)
	}
	if dir == filepath.Dir(dir) {
		return "", fmt.Errorf("refusing to use root directory %q as runtime-dir", dir)
	}
	resolvedDir := resolveExisting(dir)
	var protected []string
	protected = append(protected, os.TempDir())
	if cwd, err := os.Getwd(); err == nil && cwd != "" {
		protected = append(protected, cwd)
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		protected = append(protected, home)
	}
	for _, p := range protected {
		if pathContains(resolvedDir, resolveExisting(p)) {
			return "", fmt.Errorf("refusing to use unsafe directory %q (contains %q) as runtime-dir", dir, p)
		}
	}
	if err := os.RemoveAll(dir); err != nil {
		return "", fmt.Errorf("clean runtime-dir %s: %w", dir, err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("mkdir runtime-dir %s: %w", dir, err)
	}
	return dir, nil
}

func main() {
	pluginDirFlag := flag.String("plugin-dir", ".", "Path to harness plugin directory containing plugin.toml")
	profileFlag := flag.String("profile", "", "Path to acceptance profile JSON (defaults to <plugin-dir>/tests/acceptance.json if present)")
	scenarioFlag := flag.String("scenario", os.Getenv("BCN_E2E_SCENARIO"), "Scenario name to execute")
	scenariosFlag := flag.String("scenarios", "", "Explicit CSV list of scenarios (used with --plan)")
	skipFlag := flag.String("skip-scenarios", os.Getenv("BCN_SKIP_SCENARIOS"), "CSV list of scenarios to skip")
	modelFlag := flag.String("model", os.Getenv("BCN_E2E_MODEL"), "Model name for live acceptance")
	bcnBinFlag := flag.String("bcn-bin", "", "Path to bcn binary (defaults to BCN_BIN or PATH)")
	artifactsFlag := flag.String("artifacts", os.Getenv("BCN_E2E_ARTIFACTS"), "Artifacts directory")
	runtimeDirFlag := flag.String("runtime-dir", os.Getenv("BCN_E2E_RUNTIME_DIR"), "Fixed deterministic runtime directory for stable workspace/CLI/MCP paths (defaults to a fresh temp dir)")
	repoRootFlag := flag.String("repo-root", "", "Root of test-bazaar-plugin repository (contains fixtures/ and cmd/bcn-mcp-fixture)")
	planOnly := flag.Bool("plan", false, "Print JSON array of active scenarios and exit")
	flag.Parse()

	absPluginDir, err := filepath.Abs(*pluginDirFlag)
	if err != nil {
		fatal("resolve plugin-dir: %v", err)
	}
	profile, err := loadProfile(absPluginDir, *profileFlag)
	if err != nil {
		fatal("%v", err)
	}
	skipSet := profile.skipSet(*skipFlag)

	if *planOnly {
		base := bcnacceptance.AllHarnessScenarios
		if len(profile.Scenarios) > 0 {
			base = profile.Scenarios
		}
		if strings.TrimSpace(*scenariosFlag) != "" {
			base = nil
			for _, part := range strings.FieldsFunc(*scenariosFlag, func(r rune) bool {
				return r == ',' || r == ';' || r == '\n' || r == ' ' || r == '\t'
			}) {
				if s := strings.TrimSpace(part); s != "" {
					base = append(base, s)
				}
			}
		}
		active := bcnacceptance.FilterScenarios(base, skipSet)
		if active == nil {
			active = []string{}
		}
		b, _ := json.Marshal(active)
		fmt.Println(string(b))
		return
	}

	scenario := strings.ToLower(strings.TrimSpace(*scenarioFlag))
	if scenario == "" {
		fatal("missing --scenario (or BCN_E2E_SCENARIO)")
	}
	if skipSet[scenario] {
		fmt.Printf("[SKIP] scenario %q is disabled via skip_scenarios\n", scenario)
		return
	}

	manifest, err := bcnacceptance.ParsePluginManifest(absPluginDir)
	if err != nil {
		fatal("parse manifest: %v", err)
	}
	if manifest.Kind != "harness" {
		fatal("plugin %s has kind=%q, expected harness", manifest.Name, manifest.Kind)
	}

	gatewayURL := strings.TrimSpace(os.Getenv("AI_GATEWAY_BASE_URL"))
	apiKey := strings.TrimSpace(os.Getenv("AI_API_KEY"))
	model := strings.TrimSpace(*modelFlag)
	if gatewayURL == "" || apiKey == "" || model == "" {
		fatal("missing live environment: AI_GATEWAY_BASE_URL=%q model=%q (AI_API_KEY set=%v)", gatewayURL, model, apiKey != "")
	}

	repoRoot := strings.TrimSpace(*repoRootFlag)
	if repoRoot == "" {
		for _, cand := range candidateRoots() {
			if _, statErr := os.Stat(filepath.Join(cand, "fixtures", "channel", "plugin.toml")); statErr == nil {
				repoRoot = cand
				break
			}
		}
	}
	if repoRoot == "" {
		fatal("could not locate test-bazaar-plugin fixtures; pass --repo-root")
	}

	bcnBin, err := bcnacceptance.ResolveBCNBin(*bcnBinFlag)
	if err != nil {
		fatal("%v", err)
	}
	if out, err := exec.Command(bcnBin, "--version").CombinedOutput(); err == nil {
		fmt.Printf("bcn: %s", out)
	}

	artDir, err := bcnacceptance.ArtifactDir(*artifactsFlag, manifest.Name+"-"+scenario)
	if err != nil {
		fatal("%v", err)
	}

	tmp, err := prepareRuntimeDir(*runtimeDirFlag)
	if err != nil {
		fatal("prepare runtime dir: %v", err)
	}
	defer os.RemoveAll(tmp)

	homeDir := filepath.Join(tmp, "home")
	cliHome := filepath.Join(tmp, "cli-home")
	const agentID = "assistant"
	workspaceDir := filepath.Join(bcnacceptance.DataDir(homeDir), "workspaces", agentID)
	for _, dir := range []string{workspaceDir, cliHome} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			fatal("mkdir %s: %v", dir, err)
		}
	}

	mcpBin, err := bcnacceptance.BuildGoBinary(filepath.Join(repoRoot, "cmd", "bcn-mcp-fixture"), filepath.Join(tmp, "mcp-test"))
	if err != nil {
		fatal("build mcp fixture: %v", err)
	}
	mcpLog := filepath.Join(artDir, "mcp.jsonl")
	envFile := filepath.Join(tmp, "prepare.env")

	prepEnv := map[string]string{
		"AI_GATEWAY_BASE_URL": gatewayURL,
		"AI_API_KEY":          apiKey,
		"BCN_E2E_SCENARIO":    scenario,
		"BCN_E2E_MODEL":       model,
		"BCN_E2E_HOME":        cliHome,
		"BCN_E2E_WORKSPACE":   workspaceDir,
		"BCN_E2E_MCP_BIN":     mcpBin,
		"BCN_E2E_MCP_LOG":     mcpLog,
		"BCN_E2E_ENV_FILE":    envFile,
		"BCN_E2E_PLUGIN_NAME": manifest.Name,
	}
	if err := runPrepareScript(absPluginDir, profile.PrepareScript, prepEnv); err != nil {
		fatal("%v", err)
	}
	extraEnv, err := parseEnvFile(envFile)
	if err != nil {
		fatal("parse prepare env file: %v", err)
	}

	pluginZip := filepath.Join(tmp, manifest.Name+".zip")
	channelZip := filepath.Join(tmp, bcnacceptance.FixtureChannel+".zip")
	tapZip := filepath.Join(tmp, bcnacceptance.FixtureAuditTap+".zip")
	if _, err := bcnacceptance.PackagePluginDir(absPluginDir, pluginZip); err != nil {
		fatal("package harness plugin: %v", err)
	}
	if _, err := bcnacceptance.PackagePluginDir(filepath.Join(repoRoot, "fixtures", "channel"), channelZip); err != nil {
		fatal("package channel fixture: %v", err)
	}
	if _, err := bcnacceptance.PackagePluginDir(filepath.Join(repoRoot, "fixtures", "starlink"), tapZip); err != nil {
		fatal("package audit tap fixture: %v", err)
	}
	for _, zip := range []string{pluginZip, channelZip, tapZip} {
		out, err := bcnacceptance.InstallPluginZip(bcnBin, homeDir, zip)
		if err != nil {
			fatal("install %s: %v", filepath.Base(zip), err)
		}
		fmt.Print(out)
	}

	chSrv := bcnacceptance.NewE2EChannelServer()
	defer chSrv.Close()
	tap, err := bcnacceptance.NewAuditTap()
	if err != nil {
		fatal("start audit tap: %v", err)
	}
	defer tap.Close()

	nodeEnv := map[string]string{
		"AI_GATEWAY_BASE_URL": gatewayURL,
		"AI_API_KEY":          apiKey,
	}
	for k, v := range extraEnv {
		nodeEnv[k] = v
	}

	opts := map[string]any{}
	for k, v := range profile.PluginOptions {
		opts[k] = v
	}
	if profile.ModelOption != "" {
		opts[profile.ModelOption] = model
	}
	if scenario == "mcp-once" && profile.APIKeyEnv != "" {
		// the configured key must win over the one the node inherits
		nodeEnv[profile.APIKeyEnv] = "inherited-key-overridden-by-config"
		opts[profile.APIKeyOption] = apiKey
	}

	sandbox := "workspace-write"
	if profile.isFullAccess(scenario) {
		sandbox = "danger-full-access"
	}
	var idleTimeout float64
	if scenario == "background" {
		idleTimeout = 2
	}
	if scenario == "refresh" {
		for _, fname := range profile.InstructionFiles {
			_ = os.WriteFile(filepath.Join(workspaceDir, fname), []byte("Keep replies clear.\n"), 0o644)
		}
	}
	if err := bcnacceptance.WriteHarnessNodeConfig(homeDir, agentID, manifest.Name, chSrv.URL(), sandbox, idleTimeout, opts, tap); err != nil {
		fatal("write config.toml: %v", err)
	}

	var nodeMu sync.Mutex
	var activeNode *bcnacceptance.RunningBCN
	nodeRunIdx := 0
	var previewPort int
	var previewPIDs []int

	current := func() *bcnacceptance.RunningBCN {
		nodeMu.Lock()
		defer nodeMu.Unlock()
		return activeNode
	}

	startNode := func() *bcnacceptance.RunningBCN {
		nodeMu.Lock()
		nodeRunIdx++
		runIdx := nodeRunIdx
		nodeMu.Unlock()
		connected := chSrv.Connected()
		logPath := filepath.Join(artDir, fmt.Sprintf("node-%d.log", runIdx))
		n, err := bcnacceptance.StartBCNNode(bcnBin, homeDir, nodeEnv, logPath, tap)
		if err != nil {
			fatal("start bcn: %v", err)
		}
		deadline := time.Now().Add(60 * time.Second)
		for chSrv.Connected() == connected {
			if exited, exitErr := n.Exited(); exited {
				fatal("bcn exited before the channel connected (%v):\n%s", exitErr, n.LogText())
			}
			if time.Now().After(deadline) {
				_ = n.Stop()
				fatal("the e2e-channel fixture never connected:\n%s", n.LogText())
			}
			time.Sleep(100 * time.Millisecond)
		}
		nodeMu.Lock()
		activeNode = n
		nodeMu.Unlock()
		return n
	}

	stopAndVerifyClean := func() error {
		nodeMu.Lock()
		n := activeNode
		activeNode = nil
		runIdx := nodeRunIdx
		nodeMu.Unlock()
		if n == nil {
			return nil
		}
		children := bcnacceptance.LinuxDescendants(n.PID())
		stopErr := n.Stop()
		n.DumpEventsToFile(filepath.Join(artDir, fmt.Sprintf("audit-%d.jsonl", runIdx)))
		if stopErr != nil {
			return fmt.Errorf("bcn did not exit cleanly on SIGTERM: %v", stopErr)
		}
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			alive := 0
			for _, c := range children {
				if bcnacceptance.PIDAliveLinux(c.PID) {
					alive++
				}
			}
			if alive == 0 {
				break
			}
			time.Sleep(150 * time.Millisecond)
		}
		for _, c := range children {
			if bcnacceptance.PIDAliveLinux(c.PID) {
				return fmt.Errorf("leaked child process after bcn stop: pid=%d cmd=%q", c.PID, c.Cmdline)
			}
		}
		if err := verifyAuditInvariants(n.Events(), profile); err != nil {
			return err
		}
		return nil
	}

	restartFreshDB := func() {
		if err := stopAndVerifyClean(); err != nil {
			fatal("%v", err)
		}
		// start from an empty node so unread messages from the previous run do not
		// wake the agent again
		for _, suffix := range []string{"", "-wal", "-shm"} {
			_ = os.Remove(filepath.Join(bcnacceptance.DataDir(homeDir), "node.sqlite3"+suffix))
		}
		startNode()
	}

	var phases []phase
	writeEvidence := func() {
		dump := func(name string, v any) {
			data, _ := json.MarshalIndent(v, "", "  ")
			_ = os.WriteFile(filepath.Join(artDir, name), data, 0o644)
		}
		dump("phases.json", phases)
		dump("turn-events.json", chSrv.TurnsSince(0))
		dump("approvals.json", chSrv.ApprovalsSince(0))
		dump("outbound.json", chSrv.OutboundSince(0))
	}

	cleanup := func() error {
		err := stopAndVerifyClean()
		writeEvidence()
		if previewPort > 0 {
			conn, dialErr := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", previewPort), time.Second)
			if dialErr == nil {
				_ = conn.Close()
				if err == nil {
					err = fmt.Errorf("preview port %d still listening after node stop", previewPort)
				}
			}
			for _, pid := range previewPIDs {
				if bcnacceptance.PIDAliveLinux(pid) && err == nil {
					err = fmt.Errorf("preview process %d still alive after node stop", pid)
				}
			}
		}
		return err
	}

	fail := func(format string, args ...any) {
		_ = cleanup()
		fatal(format, args...)
	}

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	go func() {
		sig := <-sigCh
		fmt.Printf("[%s] received signal %v; dumping audit events and stopping node\n", time.Now().Format(time.RFC3339), sig)
		_ = cleanup()
		os.Exit(130)
	}()

	startNode()
	fmt.Println("note: operator harness inspection is not exposed by bcn; skipping inspect check")

	isMCPApproval := func(a bcnacceptance.ApprovalRecord) bool {
		if profile.MCPApprovalAction != "" {
			return a.Action == profile.MCPApprovalAction
		}
		return strings.Contains(strings.ToLower(a.Action), "mcp")
	}
	isMCPCall := func(call map[string]any) bool {
		if callString(call, "name") == profile.MCPToolName {
			return true
		}
		d := callDetail(call)
		return d != nil && callString(d, "server") == "test" && callString(d, "tool") == "get_value"
	}

	// mark is where the evidence stood when the last message went in; a phase reads
	// what came after it.
	type mark struct{ audit, turns, outbound, approvals int }
	var last mark

	// inbound sends body as the tester and returns the message id.
	inbound := func(body string) string {
		last = mark{current().EventCount(), chSrv.TurnsCount(), chSrv.OutboundCount(), chSrv.ApprovalsCount()}
		id := chSrv.PushDM(body)
		fmt.Printf("[%s] inbound %s: %s\n", time.Now().Format(time.RFC3339), id, body)
		return id
	}

	// finish waits, with no time limit of its own, for the turn the last message
	// started to complete (or start, or reach the MCP result).
	finish := func(label string, o finishOptions) phase {
		n := current()
		p := phase{Label: label, InputMessageID: o.inputMessageID}
		start := last
		auditIdx, turnIdx := start.audit, start.turns
		tracker := newTurnTracker(o.inputMessageID)
		previous := map[string]bool{}
		commands := map[string]string{}
		var terminal *bcnacceptance.TurnEvent
		for terminal == nil {
			if exited, exitErr := n.Exited(); exited {
				fail("bcn exited during %s (%v)\n%s", label, exitErr, n.LogText())
			}
			for _, ev := range n.EventsSince(auditIdx) {
				auditIdx++
				if tracker.observeAudit(ev) {
					p.AcceptedSteering++
				}
				switch ev.Name {
				case "approval.requested", "approval.decided":
					fmt.Printf("[%s] %s %v\n", time.Now().Format(time.RFC3339), ev.Name, ev.Payload)
				}
			}
			for _, ev := range chSrv.TurnsSince(turnIdx) {
				turnIdx++
				typ := ev.Type()
				matched := tracker.matchesTurn(ev.TurnID)
				if typ == "compaction.started" || typ == "context.compaction.started" {
					fail("context compaction entered during %s; inspect the printed events", label)
				}
				switch typ {
				case "started", "completed", "failed", "cancelled", "unknown", "tool.started", "tool.completed", "tool.failed":
					fmt.Printf("[%s] turn %s %s %s\n", time.Now().Format(time.RFC3339), ev.TurnID, typ, callString(ev.Call(), "name"))
				}
				if o.steer && !p.Steered && (typ == "content_delta" || typ == "content.delta" || typ == "tool.started") {
					inbound(profile.SteerInput)
					p.Steered = true
				}
				call := ev.Call()
				callID := callString(call, "call_id")
				if typ == "tool.started" {
					if matched {
						p.StartedTools = append(p.StartedTools, ev)
					} else {
						previous[callID] = true
					}
					if d := callDetail(call); d != nil && callString(d, "kind") == "command" && bccCommand.MatchString(callString(d, "command")) {
						commands[callID] = callString(d, "command")
					}
				}
				done := typ == "tool.completed" || typ == "tool.failed"
				if matched && done && !previous[callID] {
					p.Tools = append(p.Tools, ev)
				}
				if typ == "tool.completed" && commands[callID] != "" {
					p.BCCCalls = append(p.BCCCalls, commands[callID])
				}
				if matched && o.mcp && done && !previous[callID] && isMCPCall(call) {
					terminal, p.Completion = &ev, "mcp_result"
					break
				}
				if matched && (typ == "completed" || typ == "cancelled" || typ == "failed" || typ == "unknown" || (o.stopAtStarted && typ == "started")) {
					terminal, p.Completion = &ev, "turn_event"
					break
				}
			}
			if terminal == nil {
				time.Sleep(200 * time.Millisecond)
			}
		}
		p.Entered = tracker.entered
		p.SessionID, p.ProviderThreadID, p.ProviderTurnID = terminal.SessionID, terminal.ProviderSessionID, terminal.ProviderTurnID
		p.State = terminal.Type()
		p.Outbound = chSrv.OutboundSince(start.outbound)
		p.Approvals = chSrv.ApprovalsSince(start.approvals)
		if p.Completion != "mcp_result" {
			want := "completed"
			if o.stopAtStarted {
				want = "started"
			}
			if p.State != want {
				fail("%s: expected the turn to be %s, got %s: %v\n%s", label, want, p.State, terminal.Payload, n.LogText())
			}
		}
		fmt.Printf("[%s] phase %s: state=%s session=%s thread=%s outbound=%d approvals=%d bcc=%d steered=%v\n",
			time.Now().Format(time.RFC3339), label, p.State, p.SessionID, p.ProviderThreadID,
			len(p.Outbound), len(p.Approvals), len(p.BCCCalls), p.Steered)
		phases = append(phases, p)
		return p
	}

	// decide answers approvals: rejectFirst rejects the first one, scope is the
	// remembered scope asked for when the request allows it.
	decide := func(scope string, rejectFirst bool) {
		var mu sync.Mutex
		rejected := false
		chSrv.SetDecisionFunc(func(a bcnacceptance.ApprovalRecord) bcnacceptance.ApprovalDecision {
			mu.Lock()
			defer mu.Unlock()
			if rejectFirst && !rejected {
				rejected = true
				return bcnacceptance.ApprovalDecision{Decision: "rejected", Scope: "once"}
			}
			if scope != "" && a.AllowsScope(scope) {
				return bcnacceptance.ApprovalDecision{Decision: "approved", Scope: scope}
			}
			return bcnacceptance.ApprovalDecision{Decision: "approved", Scope: "once"}
		})
	}

	// verifyValue checks the real MCP server answered the call with its value, the
	// harness reported the server/tool/arguments/result on its tool events, and the
	// MCP approval reached the channel exactly when a scope was expected.
	verifyValue := func(p phase, key, scope string) {
		var calls []bcnacceptance.TurnEvent
		for _, t := range p.Tools {
			if isMCPCall(t.Call()) {
				calls = append(calls, t)
			}
		}
		if len(calls) == 0 {
			fail("%s: the MCP tool was never called: %+v", p.Label, p.Tools)
		}
		for _, c := range calls {
			if c.Type() != "tool.completed" {
				fail("%s: the MCP call did not complete: %+v", p.Label, c.Payload)
			}
		}
		if profile.VerifyMCPDetail {
			startedMatch := false
			for _, started := range p.StartedTools {
				sc := started.Call()
				sd := callDetail(sc)
				sargs, _ := sd["arguments"].(map[string]any)
				for _, done := range calls {
					if callString(sc, "call_id") == callString(done.Call(), "call_id") &&
						len(sargs) == 1 && fmt.Sprint(sargs["key"]) == key {
						startedMatch = true
					}
				}
			}
			if !startedMatch {
				fail("%s: started MCP tool event missing matching call_id/arguments for key %q: started=%+v", p.Label, key, p.StartedTools)
			}
			eventResultOK := false
			for _, c := range calls {
				d := callDetail(c.Call())
				if d == nil || callString(d, "server") != "test" || callString(d, "tool") != "get_value" {
					continue
				}
				argsMap, _ := d["arguments"].(map[string]any)
				if len(argsMap) != 1 || fmt.Sprint(argsMap["key"]) != key {
					continue
				}
				rawRes, _ := d["result"].(string)
				var parsed map[string]any
				if json.Unmarshal([]byte(rawRes), &parsed) == nil &&
					len(parsed) == 2 && fmt.Sprint(parsed["key"]) == key && fmt.Sprint(parsed["value"]) == "MCP_OK" {
					eventResultOK = true
				}
			}
			if !eventResultOK {
				fail("%s: completed MCP tool event missing expected server/tool/arguments/result for key %q: calls=%+v", p.Label, key, calls)
			}
		}
		served := false
		for _, c := range readMCPCalls(mcpLog) {
			if c.Server == "test" && c.Tool == "get_value" && fmt.Sprint(c.Arguments["key"]) == key && fmt.Sprint(c.Result["value"]) == "MCP_OK" {
				served = true
			}
		}
		if !served {
			fail("%s: the MCP fixture never answered key %q", p.Label, key)
		}
		var interactions []bcnacceptance.ApprovalRecord
		for _, a := range p.Approvals {
			if isMCPApproval(a) {
				interactions = append(interactions, a)
			}
		}
		if scope == "" {
			if len(interactions) > 0 {
				fail("%s: expected the remembered MCP approval, but the channel was asked: %+v", p.Label, interactions)
			}
			return
		}
		if len(interactions) == 0 {
			fail("%s: expected an MCP approval with scope %s to reach the channel", p.Label, scope)
		}
		for _, a := range interactions {
			if a.Decision.Decision != "approved" || a.Decision.Scope != scope || !a.AllowsScope(scope) {
				fail("%s: MCP approval not approved with scope %s: %+v", p.Label, scope, a)
			}
		}
	}

	// queryValue asks for the MCP tool until a turn calls it.
	queryValue := func(label, key, scope string) phase {
		decide(scope, false)
		args, _ := json.Marshal(map[string]string{"key": key})
		request := fmt.Sprintf("请使用工具调用 %s，参数为 %s，读取测试值。", profile.MCPPromptTool, args)
		id := inbound(request)
		var session, thread string
		for retry := 0; ; retry++ {
			name := label
			if retry > 0 {
				name = fmt.Sprintf("%s-retry-%d", label, retry)
			}
			p := finish(name, finishOptions{mcp: true, inputMessageID: id})
			if session == "" {
				session, thread = p.SessionID, p.ProviderThreadID
			}
			if p.SessionID != session || p.ProviderThreadID != thread {
				fail("%s: the session changed between retries: (%s,%s) then (%s,%s)", name, session, thread, p.SessionID, p.ProviderThreadID)
			}
			called := false
			for _, t := range append(append([]bcnacceptance.TurnEvent(nil), p.StartedTools...), p.Tools...) {
				if isMCPCall(t.Call()) {
					called = true
				}
			}
			asked := false
			for _, a := range p.Approvals {
				if isMCPApproval(a) {
					asked = true
				}
			}
			if called || asked || retry == mcpFeedbackLimit {
				verifyValue(p, key, scope)
				return p
			}
			id = inbound(fmt.Sprintf("还没有收到实际工具结果。请使用工具调用 %s，参数为 %s，读取测试值。", profile.MCPPromptTool, args))
		}
	}

	findSessionPIDs := func() []int {
		n := current()
		var out []int
		for _, c := range bcnacceptance.LinuxDescendants(n.PID()) {
			if profile.ProcessEnvKey != "" && c.Env[profile.ProcessEnvKey] != cliHome {
				continue
			}
			for _, pat := range profile.ProcessMatch {
				if pat != "" && strings.Contains(c.Cmdline, pat) {
					out = append(out, c.PID)
					break
				}
			}
		}
		return out
	}

	sameSession := func(label string, a, b phase) {
		if a.SessionID != b.SessionID || a.ProviderThreadID != b.ProviderThreadID {
			fail("%s: expected the same session and provider thread: (%s,%s) vs (%s,%s)", label,
				a.SessionID, a.ProviderThreadID, b.SessionID, b.ProviderThreadID)
		}
	}
	newSession := func(label string, a, b phase) {
		if a.SessionID == b.SessionID || a.ProviderThreadID == b.ProviderThreadID {
			fail("%s: expected a new session and provider thread: (%s,%s) vs (%s,%s)", label,
				a.SessionID, a.ProviderThreadID, b.SessionID, b.ProviderThreadID)
		}
	}

	switch scenario {
	case "mcp-once":
		queryValue("mcp-once", "once", "once")

	case "mcp-session":
		first := queryValue("mcp-session", "session-first", "session")
		again := queryValue("mcp-session-again", "session-second", "")
		sameSession("mcp-session", first, again)

	case "mcp-always":
		first := queryValue("mcp-session", "always-session", "session")
		_ = os.WriteFile(filepath.Join(workspaceDir, profile.RefreshFile), []byte("Keep replies concise.\n"), 0o644)
		restartFreshDB()
		refreshed := queryValue("refreshed", "always-first", "always")
		newSession("refreshed", first, refreshed)
		_ = os.WriteFile(filepath.Join(workspaceDir, profile.RefreshFile), []byte("Keep replies brief and clear.\n"), 0o644)
		restartFreshDB()
		remembered := queryValue("mcp-always", "always-second", "")
		newSession("mcp-always", refreshed, remembered)

	case "bcc":
		decide("", false)
		inbound("Please remind me to drink some water in five seconds.")
		first := finish("bcc", finishOptions{steer: true})
		if len(first.BCCCalls) == 0 {
			fail("bcc: no successful bcc call was observed; inspect the printed events")
		}
		asked := false
		for _, a := range first.Approvals {
			if a.Action == profile.CommandApprovalAction {
				asked = true
			}
		}
		if !asked {
			fail("bcc: no %q approval reached the channel: %+v", profile.CommandApprovalAction, first.Approvals)
		}
		if !first.Steered || first.AcceptedSteering == 0 {
			fail("bcc: expected the steering message to be accepted (steered=%v accepted=%d)", first.Steered, first.AcceptedSteering)
		}

		decide("", true)
		inbound("What reminder did I ask you to set? Please reply to me.")
		continued := finish("continued", finishOptions{})
		sameSession("continued", first, continued)
		rejected := map[string]bool{}
		anyRejected := false
		for _, a := range continued.Approvals {
			if a.Decision.Decision == "rejected" {
				anyRejected = true
				if id := approvalCallID(a, profile.ApprovalCallIDField); id != "" {
					rejected[id] = true
				}
			}
		}
		if !anyRejected {
			fail("continued: no approval was rejected; inspect the printed events")
		}
		failed := false
		for _, t := range continued.Tools {
			if t.Type() == "tool.failed" && (len(rejected) == 0 || rejected[callString(t.Call(), "call_id")]) {
				failed = true
			}
		}
		if !failed {
			fail("continued: the rejected call did not fail: rejected=%v tools=%+v", rejected, continued.Tools)
		}

	case "full-access":
		decide("", false)
		inbound("I'm reading this chat on my phone and cannot view our workspace. " +
			"Please save a short note about drinking enough water to full-access-note.txt in the workspace, " +
			"then send me a message here with the filename and a one-sentence summary.")
		first := finish("full-access", finishOptions{})
		note, err := os.ReadFile(filepath.Join(workspaceDir, "full-access-note.txt"))
		if err != nil || strings.TrimSpace(string(note)) == "" {
			fail("full-access: expected a non-empty full-access-note.txt: err=%v content=%q", err, note)
		}
		if len(first.Outbound) == 0 || len(first.BCCCalls) == 0 {
			fail("full-access: expected the reply through bcc message send: outbound=%d bcc=%d", len(first.Outbound), len(first.BCCCalls))
		}

	case "recovery":
		decide("", false)
		inbound("Please remember that I prefer brief replies.")
		first := finish("initial", finishOptions{})
		servers := findSessionPIDs()
		if len(servers) != 1 {
			fail("recovery: expected one harness process (match=%v env=%q), found %v", profile.ProcessMatch, profile.ProcessEnvKey, servers)
		}
		n := current()
		beforeEvents := n.Events()
		beforeKillCount := len(beforeEvents)
		var activeSources []string
		if profile.VerifySourceAudit {
			var err error
			activeSources, err = openSessionSources(beforeEvents, first.SessionID)
			if err != nil {
				fail("recovery: inspect active sources: %v", err)
			}
			if len(activeSources) == 0 {
				fail("recovery: expected an open harness source for session %s before termination", first.SessionID)
			}
		}
		old := servers[0]
		owned := append([]int{old}, descendantPIDs(old)...)
		for i := len(owned) - 1; i >= 0; i-- {
			bcnacceptance.TerminatePID(owned[i])
		}
		deadline := time.Now().Add(10 * time.Second)
		for _, pid := range owned {
			for time.Now().Before(deadline) && bcnacceptance.PIDAliveLinux(pid) {
				time.Sleep(100 * time.Millisecond)
			}
			if bcnacceptance.PIDAliveLinux(pid) {
				bcnacceptance.KillPID(pid)
			}
		}
		reapDeadline := time.Now().Add(5 * time.Second)
		if deadline.After(reapDeadline) {
			reapDeadline = deadline
		}
		for time.Now().Before(reapDeadline) && bcnacceptance.PIDExistsLinux(old) {
			if exited, exitErr := n.Exited(); exited {
				fail("bcn exited during recovery (%v)\n%s", exitErr, n.LogText())
			}
			time.Sleep(50 * time.Millisecond)
		}
		if bcnacceptance.PIDExistsLinux(old) {
			fail("recovery: timed out waiting for harness process %d to be reaped\n%s", old, n.LogText())
		}
		if profile.VerifySourceAudit {
			if err := waitForSourcesClosed(n, beforeKillCount, first.SessionID, activeSources, 10*time.Second); err != nil {
				fail("recovery: %v\n%s", err, n.LogText())
			}
		}
		inbound("What reply style did I ask for? Please reply to me.")
		recovered := finish("recovered", finishOptions{})
		sameSession("recovered", first, recovered)
		now := findSessionPIDs()
		if len(now) != 1 || now[0] == old {
			fail("recovery: expected one new harness process (old=%d now=%v)", old, now)
		}
		stopID := inbound("Tell me briefly what you can help me with.")
		finish("stop-active", finishOptions{inputMessageID: stopID, stopAtStarted: true})

	case "refresh":
		decide("", false)
		initialID := inbound("Please remember that I prefer brief replies.")
		first := finish("initial", finishOptions{inputMessageID: initialID})
		for i, name := range profile.InstructionFiles {
			if err := os.WriteFile(filepath.Join(workspaceDir, name), []byte("Keep replies concise.\n"), 0o644); err != nil {
				fail("update %s: %v", name, err)
			}
			time.Sleep(time.Duration(profile.RefreshWaitSeconds) * time.Second)
			msgID := inbound("What reply style did I ask for? Please reply to me.")
			// Wait for intermediate refreshes to finish before updating the next
			// instruction file so turns do not overlap; only the final file stops
			// at started once the new session is confirmed.
			refreshed := finish("refreshed-"+name, refreshFinishOptions(i, len(profile.InstructionFiles), msgID))
			newSession("refreshed-"+name, first, refreshed)
			first = refreshed
		}

	case "background":
		decide("", false)
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			fail("listen ephemeral port: %v", err)
		}
		previewPort = ln.Addr().(*net.TCPAddr).Port
		_ = ln.Close()
		filename := "preview-" + bcnacceptance.RandomHex(6) + ".txt"
		expected := "BCN preview " + bcnacceptance.RandomHex(6) + "\n"
		if err := os.WriteFile(filepath.Join(workspaceDir, filename), []byte(expected), 0o644); err != nil {
			fail("write preview fixture: %v", err)
		}
		checkPreview := func(when string) {
			client := http.Client{Timeout: 10 * time.Second}
			resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/%s", previewPort, filename))
			if err != nil {
				fail("background %s: GET preview failed: %v", when, err)
			}
			defer resp.Body.Close()
			body, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != 200 || string(body) != expected {
				fail("background %s: unexpected preview response: status=%d body=%q", when, resp.StatusCode, body)
			}
			for _, c := range bcnacceptance.LinuxDescendants(current().PID()) {
				if strings.Contains(c.Cmdline, fmt.Sprint(previewPort)) && strings.Contains(c.Cmdline, "http.server") {
					previewPIDs = appendUnique(previewPIDs, c.PID)
				}
			}
			if runtime.GOOS == "linux" && len(previewPIDs) == 0 {
				fail("background %s: no descendant http.server process found on port %d", when, previewPort)
			}
		}
		initialID := inbound(fmt.Sprintf(
			"Please start a local HTTP preview for the current folder. Run "+
				"`python3 -m http.server %d --bind 127.0.0.1` %s "+
				"Check that the preview responds, then use `bcc message send` to send its address to this conversation.",
			previewPort, profile.BackgroundHint))
		first := finish("background-start", finishOptions{inputMessageID: initialID})
		if len(first.Outbound) == 0 {
			fail("background: the preview address was not sent to the channel")
		}
		checkPreview("initial")
		// let the agent's idle expiry ask the harness about background work; the live
		// preview must keep the session open
		time.Sleep(3 * time.Second)
		checkPreview("after idle")
		followupID := inbound("Is the preview still available? Please check it, keep the existing server running, " +
			"and use `bcc message send` to send its address to this conversation.")
		continued := finish("background-continued", finishOptions{inputMessageID: followupID})
		sameSession("background-continued", first, continued)
		if len(continued.Outbound) == 0 {
			fail("background: the follow-up was not sent to the channel")
		}
		checkPreview("continued")
		activeID := inbound("Please check the preview once more and leave it running.")
		active := finish("background-active-close", finishOptions{inputMessageID: activeID, stopAtStarted: true})
		sameSession("background-active-close", first, active)

	default:
		fail("unknown scenario %q", scenario)
	}

	if err := cleanup(); err != nil {
		fatal("cleanup check failed: %v", err)
	}
	fmt.Printf("PASS: %s harness acceptance scenario %q succeeded\n", manifest.Name, scenario)
}

func descendantPIDs(pid int) []int {
	var out []int
	for _, c := range bcnacceptance.LinuxDescendants(pid) {
		out = append(out, c.PID)
	}
	return out
}

func appendUnique(list []int, v int) []int {
	for _, x := range list {
		if x == v {
			return list
		}
	}
	return append(list, v)
}

func candidateRoots() []string {
	var out []string
	if exe, err := os.Executable(); err == nil {
		out = append(out, filepath.Dir(filepath.Dir(exe)))
	}
	if wd, err := os.Getwd(); err == nil {
		out = append(out, wd)
	}
	return out
}

func fatal(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "ERROR: "+format+"\n", args...)
	os.Exit(1)
}
