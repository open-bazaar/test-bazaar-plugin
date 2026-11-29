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
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/open-bazaar/test-bazaar-plugin/pkg/bcnacceptance"
)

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

type turnResult struct {
	SessionID        string
	ProviderThreadID string
	TurnID           string
	Events           []bcnacceptance.AuditEvent
	Outbound         []bcnacceptance.OutboundMsg
	Prompts          []bcnacceptance.PromptRecord
	Steered          bool
}

func main() {
	pluginDirFlag := flag.String("plugin-dir", ".", "Path to harness plugin directory containing plugin.toml")
	profileFlag := flag.String("profile", "", "Path to acceptance profile JSON (defaults to <plugin-dir>/tests/acceptance.json if present)")
	scenarioFlag := flag.String("scenario", os.Getenv("BCN_E2E_SCENARIO"), "Scenario name to execute")
	scenariosFlag := flag.String("scenarios", "", "Explicit CSV list of scenarios (used with --plan)")
	modelFlag := flag.String("model", os.Getenv("BCN_E2E_MODEL"), "Model name for live acceptance")
	bcnBinFlag := flag.String("bcn-bin", "", "Path to bcn binary (defaults to BCN_BIN or PATH)")
	artifactsFlag := flag.String("artifacts", os.Getenv("BCN_E2E_ARTIFACTS"), "Artifacts directory")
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
	skipSet := profile.skipSet()

	if *planOnly {
		base := bcnacceptance.AllHarnessScenarios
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
		fatal("plugin %s has kind=%q, expected harness", manifest.ID, manifest.Kind)
	}

	gatewayURL := strings.TrimSpace(os.Getenv("AI_GATEWAY_BASE_URL"))
	apiKey := strings.TrimSpace(os.Getenv("AI_API_KEY"))
	model := strings.TrimSpace(*modelFlag)
	if gatewayURL == "" || apiKey == "" || model == "" {
		fatal("missing live environment: AI_GATEWAY_BASE_URL=%q model=%q (AI_API_KEY set=%v)", gatewayURL, model, apiKey != "")
	}

	repoRoot := strings.TrimSpace(*repoRootFlag)
	if repoRoot == "" {
		if exe, err := os.Executable(); err == nil {
			cand := filepath.Dir(filepath.Dir(exe))
			if _, statErr := os.Stat(filepath.Join(cand, "fixtures", "channel", "plugin.toml")); statErr == nil {
				repoRoot = cand
			}
		}
		if repoRoot == "" {
			if wd, err := os.Getwd(); err == nil {
				if _, statErr := os.Stat(filepath.Join(wd, "fixtures", "channel", "plugin.toml")); statErr == nil {
					repoRoot = wd
				}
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

	artDir, err := bcnacceptance.ArtifactDir(*artifactsFlag, manifest.ID+"-"+scenario)
	if err != nil {
		fatal("%v", err)
	}

	tmp, err := os.MkdirTemp("", "bcn-harness-e2e-*")
	if err != nil {
		fatal("mkdirtemp: %v", err)
	}
	defer os.RemoveAll(tmp)

	homeDir := filepath.Join(tmp, "home")
	cliHome := filepath.Join(tmp, "cli-home")
	const agentID = "assistant"
	workspaceDir := filepath.Join(homeDir, "workspaces", agentID)
	if err := os.MkdirAll(workspaceDir, 0o755); err != nil {
		fatal("mkdir workspace: %v", err)
	}
	if err := os.MkdirAll(cliHome, 0o755); err != nil {
		fatal("mkdir cliHome: %v", err)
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
		"BCN_E2E_PLUGIN_ID":   manifest.ID,
	}
	if err := runPrepareScript(absPluginDir, profile.PrepareScript, prepEnv); err != nil {
		fatal("%v", err)
	}
	extraEnv, err := parseEnvFile(envFile)
	if err != nil {
		fatal("parse prepare env file: %v", err)
	}

	pluginZip := filepath.Join(tmp, manifest.ID+".zip")
	channelZip := filepath.Join(tmp, "channel-e2e.zip")
	if _, err := bcnacceptance.PackagePluginDir(absPluginDir, pluginZip); err != nil {
		fatal("package harness plugin: %v", err)
	}
	if _, err := bcnacceptance.PackagePluginDir(filepath.Join(repoRoot, "fixtures", "channel"), channelZip); err != nil {
		fatal("package channel fixture: %v", err)
	}
	if _, err := bcnacceptance.InstallPluginZip(bcnBin, homeDir, pluginZip); err != nil {
		fatal("install harness plugin: %v", err)
	}
	if _, err := bcnacceptance.InstallPluginZip(bcnBin, homeDir, channelZip); err != nil {
		fatal("install channel fixture: %v", err)
	}

	chSrv := bcnacceptance.NewE2EChannelServer()
	defer chSrv.Close()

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
		nodeEnv[profile.APIKeyEnv] = "inherited-key-overridden-by-config"
		opts[profile.APIKeyOption] = apiKey
	}
	if scenario == "startup-recovery" && profile.StartupRecovery == "claudecode" {
		opts["effort"] = "unsupported-startup-effort"
	}

	var codexSqliteBlock string
	if scenario == "startup-recovery" && profile.StartupRecovery == "codex" {
		codexSqliteBlock = filepath.Join(tmp, "sqlite-startup")
		if err := os.WriteFile(codexSqliteBlock, []byte("This path is a file, not a SQLite state directory.\n"), 0o600); err != nil {
			fatal("write sqlite blocker: %v", err)
		}
		codexCfgPath := filepath.Join(cliHome, "config.toml")
		if rawCfg, rerr := os.ReadFile(codexCfgPath); rerr == nil {
			// Insert top-level sqlite_home before the first [table] section so TOML keeps it top-level!
			line := fmt.Sprintf("sqlite_home = %q\n", filepath.Join(codexSqliteBlock, "state"))
			if werr := os.WriteFile(codexCfgPath, append([]byte(line), rawCfg...), 0o600); werr != nil {
				fatal("patch codex config.toml with sqlite_home: %v", werr)
			}
		} else {
			fatal("read codex config.toml for startup-recovery: %v", rerr)
		}
	}

	sandbox := "workspace-write"
	if profile.isFullAccess(scenario) {
		sandbox = "danger-full-access"
	}
	idleTimeout := 0
	if scenario == "background" {
		idleTimeout = 2
	}
	if scenario == "refresh" {
		for _, fname := range profile.InstructionFiles {
			_ = os.WriteFile(filepath.Join(workspaceDir, fname), []byte("Keep replies clear.\n"), 0o644)
		}
	}
	if err := writeNodeConfig(homeDir, agentID, manifest.ID, chSrv.URL(), sandbox, idleTimeout, opts); err != nil {
		fatal("write config.toml: %v", err)
	}

	// Verify real CLI inspection via `bcn agent inspect`.
	inspOut, err := bcnacceptance.RunBCN(bcnBin, homeDir, nodeEnv, "agent", "inspect", agentID)
	if err != nil {
		fatal("bcn agent inspect failed: %v", err)
	}
	fmt.Printf("=== bcn agent inspect ===\n%s\n", inspOut)
	if !strings.Contains(inspOut, "true") {
		fatal("expected available=true in bcn agent inspect:\n%s", inspOut)
	}

	// 0.3 parity (test_application.py:148-168, W4): execute real non-mock lifecycle, steering,
	// and (for ClaudeCode) boundary direct-harness E2E tests against the real CLI + gateway
	// before running the full bcc scenario.
	if scenario == "bcc" {
		if bcnSrcDir := strings.TrimSpace(os.Getenv("BCN_SRC_DIR")); bcnSrcDir != "" {
			providerKind := strings.ToLower(strings.TrimPrefix(manifest.ID, "harness-"))
			steeringInput := "Reply with one short sentence."
			exitClosesSource := "true"
			procMatch := strings.Join(profile.ProcessMatch, ",")
			switch providerKind {
			case "codex":
				exitClosesSource = "false"
				procMatch = "app-server"
			case "claudecode":
				steeringInput = "/cost"
				procMatch = "--session-id=,--resume="
			case "antigravity":
				procMatch = "--process-per-session"
			}
			optsJSON, _ := json.Marshal(opts)
			e2eEnv := os.Environ()
			for k, v := range nodeEnv {
				e2eEnv = append(e2eEnv, k+"="+v)
			}
			e2eEnv = append(e2eEnv,
				"BCN_E2E_PLUGIN_DIR="+absPluginDir,
				"BCN_E2E_WORKSPACE="+workspaceDir,
				"BCN_E2E_ARTIFACTS_DIR="+artDir,
				"BCN_E2E_PROVIDER="+providerKind,
				"BCN_E2E_STEERING_INPUT="+steeringInput,
				"BCN_E2E_PROCESS_MATCH="+procMatch,
				"BCN_E2E_PROCESS_ENV_KEY="+profile.ProcessEnvKey,
				"BCN_E2E_EXIT_CLOSES_SOURCE="+exitClosesSource,
				"BCN_E2E_OPTIONS_JSON="+string(optsJSON),
			)
			testRegex := "^(TestHarnessE2ELifecycle|TestHarnessE2ESteering)$"
			if providerKind == "claudecode" {
				testRegex = "^(TestHarnessE2ELifecycle|TestHarnessE2ESteering|TestHarnessE2EBoundary)$"
			}
			fmt.Printf("=== Running direct harness E2E (%s, provider=%s) ===\n", testRegex, providerKind)
			directCmd := exec.Command("go", "test", "-tags=harness_e2e", "-v", "-count=1", "-timeout=20m", "./internal/node/harness", "-run", testRegex)
			directCmd.Dir = bcnSrcDir
			directCmd.Env = e2eEnv
			directCmd.Stdout = os.Stdout
			directCmd.Stderr = os.Stderr
			if err := directCmd.Run(); err != nil {
				fatal("direct harness E2E (%s) failed: %v", testRegex, err)
			}
		}
	}

	var nodeMu sync.Mutex
	var activeNode *bcnacceptance.RunningBCN
	nodeRunIdx := 0
	var previewPort int

	startNode := func() *bcnacceptance.RunningBCN {
		nodeMu.Lock()
		nodeRunIdx++
		runIdx := nodeRunIdx
		nodeMu.Unlock()
		logPath := filepath.Join(artDir, fmt.Sprintf("node-%d.log", runIdx))
		n, err := bcnacceptance.StartBCNNode(bcnBin, homeDir, nodeEnv, logPath)
		if err != nil {
			fatal("start bcn: %v", err)
		}
		if _, err := n.WaitEvent(30*time.Second, 0, func(ev bcnacceptance.AuditEvent) bool {
			return ev.Type == "channel.connected" && ev.PluginID == "channel-e2e"
		}); err != nil {
			_ = n.Stop()
			fatal("wait channel.connected: %v\nlog:\n%s", err, n.LogText())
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
		n.DumpEventsToFile(filepath.Join(artDir, fmt.Sprintf("audit-%d.jsonl", runIdx)))
		children := bcnacceptance.LinuxDescendants(n.PID())
		if err := n.Stop(); err != nil {
			fmt.Printf("note: node stop returned: %v\n", err)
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
		return nil
	}

	restartFreshDB := func() {
		if err := stopAndVerifyClean(); err != nil {
			fatal("%v", err)
		}
		for _, suffix := range []string{"", "-wal", "-shm"} {
			_ = os.Remove(filepath.Join(homeDir, "node.sqlite3"+suffix))
		}
		startNode()
	}

	cleanup := func() error {
		err := stopAndVerifyClean()
		if previewPort > 0 {
			conn, dialErr := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", previewPort), time.Second)
			if dialErr == nil {
				_ = conn.Close()
				if err == nil {
					err = fmt.Errorf("preview port %d still listening after node stop", previewPort)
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

	reports, err := activeNode.InspectHarnesses(agentID)
	if err != nil || len(reports) == 0 || !reports[0].Result.Available {
		fail("online agents.inspect failed: reports=%+v err=%v", reports, err)
	}
	if profile.InspectMCPTool && scenario != "startup-recovery" {
		foundMCPTool := false
		for _, s := range reports[0].Result.MCPServers {
			if s.Name == "test" {
				for _, tool := range s.Tools {
					if tool.Name == "get_value" {
						foundMCPTool = true
					}
				}
			}
		}
		if !foundMCPTool {
			fail("expected MCP server test/get_value in online agents.inspect: %+v", reports[0].Result)
		}
	}

	findSessionPID := func() int {
		if activeNode == nil {
			return 0
		}
		for _, c := range bcnacceptance.LinuxDescendants(activeNode.PID()) {
			if profile.ProcessEnvKey != "" && c.Env[profile.ProcessEnvKey] != cliHome {
				continue
			}
			if len(profile.ProcessMatch) == 0 {
				if c.PPID == activeNode.PID() {
					return c.PID
				}
				continue
			}
			for _, pat := range profile.ProcessMatch {
				if pat != "" && strings.Contains(c.Cmdline, pat) {
					return c.PID
				}
			}
		}
		return 0
	}

	var startupFailures []bcnacceptance.AuditEvent
	var sourceStderrLines []string
	claudeStartupInterrupted := false

	inboxMsgIDRe := regexp.MustCompile(`(?:first|latest) msg=([a-f0-9-]+)`)

	// runTurn waits for turn completion with NO arbitrary per-turn timeout (strict 0.3 parity:
	// contrib-codex/tests/bcc_application.py:330-462). It tracks canonicalMsgID -> requestedTurnID
	// -> entered so late events from a prior overlapping turn (e.g. during refresh with
	// stopAtStarted=true) are never mistaken for the new turn's terminal event.
	runTurn := func(body string, steer bool, stopAtStarted bool) turnResult {
		afterSeq := activeNode.LastEventSeq()
		outIdx := chSrv.OutboundCount()
		prIdx := chSrv.PromptsCount()
		msgID := "msg-" + bcnacceptance.RandomHex(6)
		fmt.Printf("[%s] push DM (%s): %s\n", time.Now().Format(time.RFC3339), msgID, body)
		chSrv.PushDM(msgID, body)

		doneReview := make(chan struct{})
		defer close(doneReview)
		go func() {
			for {
				select {
				case <-doneReview:
					return
				default:
				}
				if activeNode != nil && activeNode.ApprovePendingReviews(agentID) > 0 {
					return
				}
				time.Sleep(200 * time.Millisecond)
			}
		}()

		steered := false
		loggedSeq := afterSeq
		seenReceivedForMsg := false
		canonicalMsgID := ""
		requestedTurnID := ""
		entered := false
		var terminal bcnacceptance.AuditEvent
		for {
			if exited, exitErr := activeNode.Exited(); exited {
				fail("bcn exited unexpectedly during turn (body=%q, err=%v)\nlog:\n%s", body, exitErr, activeNode.LogText())
			}
			evs, err := activeNode.EventsSinceAll(loggedSeq)
			if err == nil {
				for _, ev := range evs {
					if ev.Seq > loggedSeq {
						loggedSeq = ev.Seq
						switch ev.Type {
						case "harness.turn.requested", "harness.turn_started", "harness.tool_started", "harness.tool_completed", "harness.turn.steer.accepted",
							"approval.requested", "approval.decided", "harness.session_expired", "harness.session.failed",
							"harness.turn_completed", "harness.turn_failed", "harness.turn_cancelled":
							fmt.Printf("[%s] event seq=%d type=%s payload=%v\n", time.Now().Format(time.RFC3339), ev.Seq, ev.Type, ev.Payload)
						}
						if ev.Type == "harness.compaction_started" {
							fail("context compaction entered unexpectedly during scenario %q: %+v", scenario, ev.Payload)
						}
						if ev.Type == "channel.received" && fmt.Sprint(ev.Payload["providerMsgId"]) == msgID {
							seenReceivedForMsg = true
							if id := fmt.Sprint(ev.Payload["id"]); id != "" && id != "<nil>" {
								canonicalMsgID = id
							}
						}
						if ev.Type == "channel.inbound.persisted" && canonicalMsgID == "" {
							pmsg := fmt.Sprint(ev.Payload["providerMsgId"])
							if pmsg == msgID || (seenReceivedForMsg && (pmsg == "" || pmsg == "<nil>")) {
								if id := fmt.Sprint(ev.Payload["messageId"]); id != "" && id != "<nil>" {
									canonicalMsgID = id
								}
							}
						}
						if ev.Type == "harness.turn.requested" && canonicalMsgID != "" && requestedTurnID == "" {
							tid := fmt.Sprint(ev.Payload["turnId"])
							inText := fmt.Sprint(ev.Payload["inputText"])
							matched := tid == "turn-"+canonicalMsgID
							if !matched && len(canonicalMsgID) >= 8 && inText != "" && inText != "<nil>" {
								prefix := canonicalMsgID[:8]
								for _, m := range inboxMsgIDRe.FindAllStringSubmatch(inText, -1) {
									if len(m) >= 2 && (m[1] == canonicalMsgID || strings.HasPrefix(m[1], prefix)) {
										matched = true
										break
									}
								}
							}
							if matched {
								requestedTurnID = tid
							}
						}
						if ev.Type == "harness.turn.steer.accepted" && canonicalMsgID != "" {
							entered = true
						}
						if requestedTurnID != "" && fmt.Sprint(ev.Payload["turnId"]) == requestedTurnID &&
							strings.HasPrefix(ev.Type, "harness.") && ev.Type != "harness.turn.requested" {
							entered = true
						}
						if ev.Type == "harness.source.stderr" {
							data := fmt.Sprint(ev.Payload["data"])
							sourceStderrLines = append(sourceStderrLines, data)
							if scenario == "startup-recovery" && profile.StartupRecovery == "claudecode" &&
								!claudeStartupInterrupted && strings.Contains(data, "unsupported-startup-effort") {
								claudeStartupInterrupted = true
								if pid := findSessionPID(); pid > 0 {
									fmt.Printf("[%s] startup-recovery: terminating initial Claude CLI pid=%d after unsupported-startup-effort stderr\n",
										time.Now().Format(time.RFC3339), pid)
									bcnacceptance.TerminatePID(pid)
								}
							}
						}
						if scenario == "startup-recovery" && ev.Type == "harness.session.failed" {
							if len(startupFailures) == 0 && codexSqliteBlock != "" {
								fmt.Printf("[%s] startup-recovery: removing sqlite blocker %s after first startup failure\n",
									time.Now().Format(time.RFC3339), codexSqliteBlock)
								_ = os.Remove(codexSqliteBlock)
							}
							startupFailures = append(startupFailures, ev)
						}
					}
					if entered && steer && !steered && (ev.Type == "harness.content_delta" || ev.Type == "harness.tool_started") {
						chSrv.PushDM("steer-"+bcnacceptance.RandomHex(4), profile.SteerInput)
						steered = true
					}
					if entered && stopAtStarted && ev.Type == "harness.turn_started" {
						terminal = ev
						break
					}
					if entered && (ev.Type == "harness.turn_completed" || ev.Type == "harness.turn_failed" || ev.Type == "harness.turn_cancelled") {
						terminal = ev
						break
					}
				}
			}
			if terminal.Seq > 0 {
				break
			}
			time.Sleep(300 * time.Millisecond)
		}
		wantType := "harness.turn_completed"
		if stopAtStarted {
			wantType = "harness.turn_started"
		}
		if terminal.Type != wantType {
			fail("expected %s, got %s: %+v\nlog:\n%s", wantType, terminal.Type, terminal.Payload, activeNode.LogText())
		}
		allEvs, _ := activeNode.EventsSinceAll(0)
		turnEvs, _ := activeNode.EventsSinceAll(afterSeq)
		sid := fmt.Sprint(terminal.Payload["sessionId"])
		var provThread string
		for _, ev := range allEvs {
			if (ev.Type == "harness.session.started" || ev.Type == "harness.session_started") && fmt.Sprint(ev.Payload["sessionId"]) == sid {
				if pt := fmt.Sprint(ev.Payload["providerThreadId"]); pt != "" && pt != "<nil>" {
					provThread = pt
				}
			}
		}
		fmt.Printf("[%s] turn finished type=%s session=%s providerThread=%s outbound=%d prompts=%d\n",
			time.Now().Format(time.RFC3339), terminal.Type, sid, provThread,
			len(chSrv.OutboundSince(outIdx)), len(chSrv.PromptsSince(prIdx)))
		return turnResult{
			SessionID:        sid,
			ProviderThreadID: provThread,
			TurnID:           fmt.Sprint(terminal.Payload["turnId"]),
			Events:           turnEvs,
			Outbound:         chSrv.OutboundSince(outIdx),
			Prompts:          chSrv.PromptsSince(prIdx),
			Steered:          steered,
		}
	}

	isMCPApprovalEvent := func(ev bcnacceptance.AuditEvent) bool {
		if ev.Type != "approval.requested" {
			return false
		}
		act := fmt.Sprint(ev.Payload["action"])
		if profile.MCPApprovalAction != "" {
			return act == profile.MCPApprovalAction
		}
		return strings.Contains(strings.ToLower(act), "mcp")
	}

	queryMCP := func(key string, scope string) turnResult {
		if scope != "" {
			chSrv.SetDecisionFunc(func(pr bcnacceptance.PromptRecord) string {
				if bcnacceptance.HasPromptAction(pr, "approve:"+scope) {
					return "approve:" + scope
				}
				return "approve:once"
			})
		} else {
			chSrv.SetDecisionFunc(func(pr bcnacceptance.PromptRecord) string { return "approve:once" })
		}
		beforeCalls := len(readMCPCalls(mcpLog))
		reqText := fmt.Sprintf(`请使用工具调用 %s，参数为 {"key": %q}，读取测试值。`, profile.MCPPromptTool, key)
		var lastRes turnResult
		for retry := 0; retry <= 6; retry++ {
			msg := reqText
			if retry > 0 {
				msg = fmt.Sprintf(`还没有收到实际工具结果。请使用工具调用 %s，参数为 {"key": %q}，读取测试值。`, profile.MCPPromptTool, key)
			}
			lastRes = runTurn(msg, false, false)
			calls := readMCPCalls(mcpLog)
			if len(calls) > beforeCalls {
				matched := false
				for _, c := range calls[beforeCalls:] {
					if c.Server == "test" && c.Tool == "get_value" && fmt.Sprint(c.Arguments["key"]) == key && fmt.Sprint(c.Result["value"]) == "MCP_OK" {
						matched = true
					}
				}
				if !matched {
					fail("MCP calls did not match key=%q: %+v", key, calls[beforeCalls:])
				}
				if scope == "" {
					for _, ev := range lastRes.Events {
						if isMCPApprovalEvent(ev) {
							fail("expected remembered MCP approval without MCP prompt for key=%q, got event=%+v prompts=%+v", key, ev, lastRes.Prompts)
						}
					}
				} else {
					foundScope := false
					for _, pr := range lastRes.Prompts {
						if pr.DecisionAction == "approve:"+scope {
							foundScope = true
						}
					}
					if !foundScope {
						fail("expected prompt approved with scope %q for key=%q, got prompts=%+v", scope, key, lastRes.Prompts)
					}
				}
				return lastRes
			}
		}
		fail("MCP tool test/get_value was never invoked for key=%q", key)
		return lastRes
	}

	switch scenario {
	case "startup-recovery":
		if profile.StartupRecovery != "codex" && profile.StartupRecovery != "claudecode" {
			fail("startup-recovery requires profile.startup_recovery = codex|claudecode (got %q)", profile.StartupRecovery)
		}
		first := runTurn("你好，先跟我打个招呼吧。", false, true)
		if len(startupFailures) == 0 {
			fail("startup-recovery: expected at least one harness.session.failed event from real CLI startup failure")
		}
		joinedStderr := strings.ToLower(strings.Join(sourceStderrLines, "\n"))
		switch profile.StartupRecovery {
		case "codex":
			if !strings.Contains(joinedStderr, "sqlite") {
				fail("startup-recovery (codex): expected sqlite diagnostic in harness.source.stderr, got %q", joinedStderr)
			}
			for _, sf := range startupFailures {
				errText := strings.ToLower(fmt.Sprint(sf.Payload["error"]))
				if !strings.Contains(errText, "sqlite") {
					fail("startup-recovery (codex): expected sqlite error in harness.session.failed payload, got %+v", sf.Payload)
				}
			}
		case "claudecode":
			if !strings.Contains(joinedStderr, "unsupported-startup-effort") {
				fail("startup-recovery (claudecode): expected unsupported-startup-effort in harness.source.stderr, got %q", joinedStderr)
			}
		}
		if first.ProviderThreadID == "" || first.TurnID == "" || first.TurnID == "<nil>" {
			fail("startup-recovery: expected recovered providerThreadId and turnId, got %+v", first)
		}

	case "mcp-once":
		queryMCP("once", "once")

	case "mcp-session":
		first := queryMCP("session-first", "session")
		second := queryMCP("session-second", "")
		if first.SessionID != second.SessionID || first.ProviderThreadID != second.ProviderThreadID {
			fail("expected same session/thread across mcp-session turns: first=(%s,%s) second=(%s,%s)",
				first.SessionID, first.ProviderThreadID, second.SessionID, second.ProviderThreadID)
		}

	case "mcp-always":
		first := queryMCP("always-session", "session")
		_ = os.WriteFile(filepath.Join(workspaceDir, profile.RefreshFile), []byte("Keep replies concise.\n"), 0o644)
		restartFreshDB()
		refreshed := queryMCP("always-first", "always")
		if refreshed.ProviderThreadID == first.ProviderThreadID {
			fail("expected new provider thread after %s change + restart", profile.RefreshFile)
		}
		_ = os.WriteFile(filepath.Join(workspaceDir, profile.RefreshFile), []byte("Keep replies brief and clear.\n"), 0o644)
		restartFreshDB()
		remembered := queryMCP("always-second", "")
		if remembered.ProviderThreadID == refreshed.ProviderThreadID {
			fail("expected new provider thread after second %s change + restart", profile.RefreshFile)
		}

	case "bcc":
		chSrv.SetDecisionFunc(func(pr bcnacceptance.PromptRecord) string { return "approve:once" })
		first := runTurn("Please remind me to drink some water in five seconds.", true, false)
		sawSteer := false
		sawCmdApproval := false
		for _, ev := range first.Events {
			if ev.Type == "harness.turn.steer.accepted" {
				sawSteer = true
			}
			if ev.Type == "approval.requested" && fmt.Sprint(ev.Payload["action"]) == profile.CommandApprovalAction {
				sawCmdApproval = true
			}
		}
		if !sawCmdApproval {
			fail("expected %q approval in bcc scenario", profile.CommandApprovalAction)
		}
		if !first.Steered || !sawSteer {
			fail("expected mid-turn steering accepted (steered=%v sawSteer=%v)", first.Steered, sawSteer)
		}

		rejectedOnce := false
		chSrv.SetDecisionFunc(func(pr bcnacceptance.PromptRecord) string {
			if !rejectedOnce {
				rejectedOnce = true
				return "deny"
			}
			return "approve:once"
		})
		continued := runTurn("What reminder did I ask you to set? Please reply to me.", false, false)
		if continued.ProviderThreadID != first.ProviderThreadID {
			fail("expected same provider thread on continued turn: %s vs %s", continued.ProviderThreadID, first.ProviderThreadID)
		}
		sawRejected := false
		for _, ev := range continued.Events {
			if ev.Type == "approval.decided" && strings.HasPrefix(fmt.Sprint(ev.Payload["decision"]), "deny") {
				sawRejected = true
			}
		}
		if !sawRejected {
			fail("expected rejected tool approval in continued turn")
		}

	case "full-access":
		res := runTurn(
			"I'm reading this chat on my phone and cannot view our workspace. "+
				"Please save a short note about drinking enough water to full-access-note.txt in the workspace, "+
				"then send me a message here with the filename and a one-sentence summary.",
			false, false,
		)
		noteBytes, err := os.ReadFile(filepath.Join(workspaceDir, "full-access-note.txt"))
		if err != nil || strings.TrimSpace(string(noteBytes)) == "" {
			fail("expected non-empty full-access-note.txt: err=%v content=%q", err, string(noteBytes))
		}
		if len(res.Outbound) == 0 {
			fail("expected outbound reply via bcc message send in full-access scenario")
		}
		if len(res.Prompts) > 0 {
			fail("expected zero approval prompts in danger-full-access mode, got %d", len(res.Prompts))
		}

	case "recovery":
		chSrv.SetDecisionFunc(func(pr bcnacceptance.PromptRecord) string { return "approve:once" })
		first := runTurn("Please remember that I prefer brief replies.", false, false)
		oldPID := findSessionPID()
		if oldPID == 0 {
			fail("could not locate harness child process (match=%v envKey=%q)", profile.ProcessMatch, profile.ProcessEnvKey)
		}
		afterKillSeq := activeNode.LastEventSeq()
		bcnacceptance.TerminatePID(oldPID)
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) && bcnacceptance.PIDAliveLinux(oldPID) {
			time.Sleep(100 * time.Millisecond)
		}
		if bcnacceptance.PIDAliveLinux(oldPID) {
			bcnacceptance.KillPID(oldPID)
		}
		expiredDeadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(expiredDeadline) {
			evs, err := activeNode.EventsSince(afterKillSeq)
			if err == nil {
				found := false
				for _, ev := range evs {
					if ev.Type == "harness.session_expired" && fmt.Sprint(ev.Payload["sessionId"]) == first.SessionID {
						found = true
						break
					}
				}
				if found {
					time.Sleep(250 * time.Millisecond)
					break
				}
			}
			time.Sleep(100 * time.Millisecond)
		}
		recovered := runTurn("What reply style did I ask for? Please reply to me.", false, false)
		if recovered.ProviderThreadID != first.ProviderThreadID {
			fail("expected recovery to resume provider thread %q, got %q", first.ProviderThreadID, recovered.ProviderThreadID)
		}
		newPID := findSessionPID()
		if newPID == 0 || newPID == oldPID {
			fail("expected new harness child PID after recovery (old=%d new=%d)", oldPID, newPID)
		}
		runTurn("Tell me briefly what you can help me with.", false, true)

	case "refresh":
		chSrv.SetDecisionFunc(func(pr bcnacceptance.PromptRecord) string { return "approve:once" })
		prev := runTurn("Please remember that I prefer brief replies.", false, false)
		// 0.3 parity (bcc_application.py:731-739 / antigravity bcc_application.py:765, F147):
		// update EVERY instruction file and verify a fresh session & provider thread.
		// Non-final files MUST wait for turn completion (stopAtStarted=false) so the next
		// file's message does not steer into an still-active turn on the previous session.
		for idx, fname := range profile.InstructionFiles {
			content := fmt.Sprintf("Keep replies concise (refresh %d: %s).\n", idx+1, fname)
			if err := os.WriteFile(filepath.Join(workspaceDir, fname), []byte(content), 0o644); err != nil {
				fail("update %s: %v", fname, err)
			}
			time.Sleep(time.Duration(profile.RefreshWaitSeconds) * time.Second)
			stopAtStarted := idx == len(profile.InstructionFiles)-1
			refreshed := runTurn("What reply style did I ask for? Please reply to me.", false, stopAtStarted)
			if refreshed.SessionID == prev.SessionID || refreshed.ProviderThreadID == prev.ProviderThreadID {
				fail("expected fresh session and provider thread after %s update (prev=%s/%s got=%s/%s)",
					fname, prev.SessionID, prev.ProviderThreadID, refreshed.SessionID, refreshed.ProviderThreadID)
			}
			prev = refreshed
		}

	case "background":
		chSrv.SetDecisionFunc(func(pr bcnacceptance.PromptRecord) string { return "approve:once" })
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

		checkPreview := func() {
			resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/%s", previewPort, filename))
			if err != nil {
				fail("GET preview failed: %v", err)
			}
			defer resp.Body.Close()
			body, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != 200 || string(body) != expected {
				fail("unexpected preview response: status=%d body=%q", resp.StatusCode, string(body))
			}
		}

		first := runTurn(
			fmt.Sprintf(
				"Please start a local HTTP preview for the current folder. Run "+
					"`python3 -m http.server %d --bind 127.0.0.1` %s "+
					"Check that the preview responds, then use `bcc message send` to send its address to this conversation.",
				previewPort, profile.BackgroundHint,
			),
			false, false,
		)
		if len(first.Outbound) == 0 {
			fail("expected preview URL sent via bcc message send")
		}
		checkPreview()

		// Sleep past idle_timeout=2s; hasBackgroundJob must keep the session alive.
		time.Sleep(4 * time.Second)
		checkPreview()

		continued := runTurn(
			"Is the preview still available? Please check it, keep the existing server running, "+
				"and use `bcc message send` to send its address to this conversation.",
			false, false,
		)
		if continued.ProviderThreadID != first.ProviderThreadID {
			fail("expected background session preserved across idle timeout: %s vs %s", continued.ProviderThreadID, first.ProviderThreadID)
		}
		checkPreview()

		// 0.3 parity (bcc_application.py:834-839, F147): start an active turn and close the node
		// mid-turn while both the active harness session and background preview server are running.
		active := runTurn("Please check the preview once more and leave it running.", false, true)
		if active.SessionID != first.SessionID || active.ProviderThreadID != first.ProviderThreadID {
			fail("expected background-active-close to reuse session/thread: got (%s,%s) want (%s,%s)",
				active.SessionID, active.ProviderThreadID, first.SessionID, first.ProviderThreadID)
		}

	default:
		fail("unknown scenario %q", scenario)
	}

	if err := cleanup(); err != nil {
		fatal("cleanup check failed: %v", err)
	}
	if err := verifySourceAuditCoverage(artDir, scenario); err != nil {
		fatal("source audit coverage failed: %v", err)
	}
	fmt.Printf("PASS: %s harness acceptance scenario %q succeeded\n", manifest.ID, scenario)
}

func verifySourceAuditCoverage(artDir, scenario string) error {
	files, err := filepath.Glob(filepath.Join(artDir, "audit-*.jsonl"))
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return fmt.Errorf("no audit-*.jsonl files found in %s", artDir)
	}
	type sourceMsg struct {
		seq       int64
		monoNs    int64
		direction string
	}
	bySource := map[string][]sourceMsg{}
	closedSeq := map[string]int64{}

	for _, path := range files {
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 64<<10), 8<<20)
		for sc.Scan() {
			var ev bcnacceptance.AuditEvent
			if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
				continue
			}
			switch ev.Type {
			case "harness.source.sent", "harness.source.received":
				sid := fmt.Sprint(ev.Payload["source_id"])
				if sid == "" || sid == "<nil>" {
					f.Close()
					return fmt.Errorf("%s missing source_id: %+v", ev.Type, ev.Payload)
				}
				seqFloat, _ := ev.Payload["sequence"].(float64)
				monoFloat, _ := ev.Payload["monotonic_ns"].(float64)
				bySource[sid] = append(bySource[sid], sourceMsg{
					seq:       int64(seqFloat),
					monoNs:    int64(monoFloat),
					direction: strings.TrimPrefix(ev.Type, "harness.source."),
				})
			case "harness.source.closed":
				sid := fmt.Sprint(ev.Payload["source_id"])
				seqFloat, _ := ev.Payload["sequence"].(float64)
				if sid != "" && sid != "<nil>" {
					closedSeq[sid] = int64(seqFloat)
				}
			}
		}
		_ = f.Close()
	}

	if len(bySource) == 0 {
		return fmt.Errorf("expected native harness.source.{sent,received} audit events (F94), observed 0")
	}
	for sid, msgs := range bySource {
		sort.Slice(msgs, func(i, j int) bool { return msgs[i].seq < msgs[j].seq })
		var prevMono int64
		sawSent := false
		for idx, m := range msgs {
			wantSeq := int64(idx + 1)
			if m.seq != wantSeq {
				return fmt.Errorf("source %s has non-contiguous sequence at index %d: got %d want %d", sid, idx, m.seq, wantSeq)
			}
			if idx > 0 && m.monoNs > 0 && prevMono > 0 && m.monoNs < prevMono {
				return fmt.Errorf("source %s monotonic_ns regressed at seq %d: %d < %d", sid, m.seq, m.monoNs, prevMono)
			}
			if m.monoNs > 0 {
				prevMono = m.monoNs
			}
			if m.direction == "sent" {
				sawSent = true
			}
		}
		if !sawSent {
			return fmt.Errorf("source %s recorded no sent frames", sid)
		}
		if cseq, ok := closedSeq[sid]; ok && cseq != int64(len(msgs)) {
			return fmt.Errorf("source %s closed sequence=%d does not match observed count=%d", sid, cseq, len(msgs))
		}
	}
	if (scenario == "recovery" || scenario == "refresh" || scenario == "startup-recovery") && len(closedSeq) == 0 {
		return fmt.Errorf("scenario %q expected at least one harness.source.closed audit event before final shutdown", scenario)
	}
	fmt.Printf("Verified native harness.source.* audit coverage: %d sources (%d closed before stop)\n", len(bySource), len(closedSeq))
	return nil
}

func fatal(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "ERROR: "+format+"\n", args...)
	os.Exit(1)
}
