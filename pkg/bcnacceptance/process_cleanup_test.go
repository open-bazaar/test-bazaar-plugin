package bcnacceptance

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/open-bazaar/test-bazaar-plugin/fixtures"
)

const procHelperMainSrc = `package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"time"
)

func blockForever() {
	for {
		time.Sleep(time.Hour)
	}
}

func emit(v any) {
	b, _ := json.Marshal(v)
	fmt.Println(string(b))
}

func main() {
	if len(os.Args) < 2 {
		os.Exit(2)
	}
	mode := os.Args[1]
	exe, err := os.Executable()
	if err != nil {
		os.Exit(3)
	}
	switch mode {
	case "leaf":
		emit(map[string]any{"method": "test/leaf", "pid": os.Getpid()})
		blockForever()
	case "leaf-silent":
		blockForever()
	case "grandchild-mid":
		cmd := exec.Command(exe, "leaf")
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		setGroupAttr(cmd)
		if err := cmd.Start(); err != nil {
			os.Exit(4)
		}
		os.Exit(0)
	case "child":
		cmd := exec.Command(exe, "leaf")
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		setGroupAttr(cmd)
		if err := cmd.Start(); err != nil {
			os.Exit(5)
		}
	case "grandchild":
		cmd := exec.Command(exe, "grandchild-mid")
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		setGroupAttr(cmd)
		if err := cmd.Run(); err != nil {
			os.Exit(6)
		}
	case "detached":
		cmd := exec.Command(exe, "leaf-silent")
		setDetachedAttr(cmd)
		if err := cmd.Start(); err != nil {
			os.Exit(7)
		}
		emit(map[string]any{"method": "test/leaf", "pid": cmd.Process.Pid})
	default:
		os.Exit(2)
	}
	emit(map[string]any{"method": "test/root-ready", "pid": os.Getpid()})
	if len(os.Args) >= 3 && os.Args[2] == "hold" {
		// Hold mode simulates a slow/hung CLI that does not exit immediately on stdin EOF,
		// so the cancel outcome exercises host cancellation + process-tree termination.
		blockForever()
	}
	sc := bufio.NewScanner(os.Stdin)
	if sc.Scan() {
		os.Exit(7)
	}
	os.Exit(0)
}
`

const procHelperUnixSrc = `//go:build unix

package main

import (
	"os/exec"
	"syscall"
)

func setGroupAttr(_ *exec.Cmd) {}

func setDetachedAttr(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}
`

const procHelperWinSrc = `//go:build windows

package main

import (
	"os/exec"
	"syscall"
)

const createNewProcessGroup = 0x00000200

func setGroupAttr(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: createNewProcessGroup}
}

func setDetachedAttr(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: createNewProcessGroup}
}
`

const procCleanupHarnessTOML = `id = "harness-proc-cleanup"
name = "Process Cleanup Acceptance Harness"
description = "Exercises real host descendant process tree ownership and snapshotChildren cleanup across OSes."
kind = "harness"
version = "0.4.0-rc.1"
api_version = 1
min_host_version = "0.4.0-rc.1"
license = "Apache-2.0"
main = "index.lua"
capabilities = ["inspect"]

[permissions]
exec = ["proctree-helper", "bcc"]

[config_schema]
type = "object"
additional_properties = false
`

const procCleanupHarnessLua = `local process = require("bazaar.process")
local json = require("bazaar.json")
local time = require("bazaar.time")
local task = require("bazaar.task")
local audit = require("bazaar.audit")

local sessions = {}
local sourceSeq = 0

local function inspect(_ctx, _config)
  return {
    available = true,
    version = "0.4.0-proc-cleanup",
    models = { { id = "proc-cleanup", name = "Proc Cleanup", default = true } },
    skills = {},
    mcpServers = {},
  }
end

local function openSession(_ctx, _config, input, emit)
  local inp = type(input) == "table" and input or {}
  local sid = tostring(inp.sessionId or "proc-sess")
  sessions[sid] = {
    id = sid,
    workspace = tostring(inp.workspace or ""),
    env = type(inp.env) == "table" and inp.env or {},
    emit = emit,
  }
  emit({
    type = "session_started",
    sessionId = sid,
    providerSessionId = sid,
    model = "proc-cleanup",
  })
  return { sessionId = sid, providerSessionId = sid, model = "proc-cleanup" }
end

local function startTurn(sessionId, input)
  local sess = sessions[sessionId]
  if not sess then
    error("unknown session " .. tostring(sessionId))
  end
  local turnId = tostring((type(input) == "table" and input.turnId) or "turn")
  sess.emit({ type = "turn_started", sessionId = sessionId, turnId = turnId })
  local inboxRes = process.exec({
    command = "bcc",
    args = { "message", "check" },
    cwd = sess.workspace,
    env = sess.env,
    timeoutMs = 15000,
  })
  local mode = tostring((inboxRes and inboxRes.stdout) or "")
  local descendant, ending = mode:match("CASE:([%a]+):([%a]+)")
  if not descendant or not ending then
    sess.emit({ type = "turn_completed", sessionId = sessionId, turnId = turnId })
    return
  end

  sourceSeq = sourceSeq + 1
  local sourceId = "src-" .. tostring(sourceSeq) .. "-" .. descendant .. "-" .. ending
  local seq = 0

  local spawnArgs = { descendant }
  if ending == "cancel" then
    spawnArgs[#spawnArgs + 1] = "hold"
  end
  local proc = process.spawn({
    command = "proctree-helper",
    args = spawnArgs,
    cwd = sess.workspace,
  })
  local leafPid = 0
  local rootReady = false
  while not (leafPid > 0 and rootReady) do
    local line = proc:readLine(10000)
    if line == nil then
      error("proctree-helper exited before ready")
    end
    seq = seq + 1
    pcall(audit.emit, "harness.source.received", {
      provider = "proc-cleanup",
      source_id = sourceId,
      sequence = seq,
      direction = "received",
      data = line,
      occurred_at_ms = time.nowMs(),
    }, { level = "info", context = { session_id = sessionId, turn_id = turnId } })
    local ok, pkt = pcall(json.decode, line)
    if ok and type(pkt) == "table" then
      if pkt.method == "test/leaf" and type(pkt.pid) == "number" then
        leafPid = math.tointeger(pkt.pid) or pkt.pid
      elseif pkt.method == "test/root-ready" then
        rootReady = true
      end
    end
  end

  -- Snapshot children BEFORE closing stdin or terminating the root (F105).
  if type(proc.snapshotChildren) == "function" then
    pcall(function() proc:snapshotChildren() end)
  end

  local exitCode = nil
  local closeCancelled = false
  if ending == "exit" then
    local msg = json.encode({ method = "test/exit" })
    seq = seq + 1
    pcall(audit.emit, "harness.source.sent", {
      provider = "proc-cleanup",
      source_id = sourceId,
      sequence = seq,
      direction = "sent",
      data = msg,
      occurred_at_ms = time.nowMs(),
    }, { level = "info", context = { session_id = sessionId, turn_id = turnId } })
    proc:writeStdin(msg .. "\n")
    local wres = proc:wait()
    exitCode = type(wres) == "table" and wres.code or 0
  elseif ending == "stop" then
    -- Graceful stop (0.3 timeout=30): close stdin and wait for root to exit cleanly without
    -- immediately killing; host wait cleanup still reaps all tracked descendants.
    pcall(function() proc:closeStdin() end)
    local wres = proc:wait()
    exitCode = type(wres) == "table" and wres.code or 0
  elseif ending == "zero" then
    -- Zero-budget stop (0.3 timeout=0): immediately kill process tree and reap.
    pcall(function() proc:closeStdin() end)
    pcall(function() proc:kill() end)
    local wres = proc:wait()
    exitCode = type(wres) == "table" and wres.code or -1
  elseif ending == "cancel" then
    -- Cancelled close (0.3 test_process_cleanup.py:157-161): start a graceful close wait,
    -- cancel the waiting closer coroutine mid-flight, and verify <close>/shielded cleanup
    -- still terminates the process tree + tracked descendants and emits source.closed.
    local closeTok = {}
    local closeDone = {}
    local waitStarted = {}
    task.fork(function()
      local waitErr = nil
      local function runClose()
        local p <close> = proc
        pcall(function() p:closeStdin() end)
        task.wakeup(waitStarted, true)
        task.wait(closeTok)
      end
      local ok, err = pcall(runClose)
      if not ok then
        waitErr = tostring(err)
      end
      local wres = proc:wait()
      exitCode = type(wres) == "table" and wres.code or -1
      task.wakeup(closeDone, waitErr)
    end)
    task.wait(waitStarted)
    -- Yield once so the closer coroutine has entered task.wait(closeTok) before interrupting it.
    task.yield()
    while not task.interrupt(closeTok, "cancelled") do
      task.yield()
    end
    local cancelErr = task.wait(closeDone)
    closeCancelled = type(cancelErr) == "string" and cancelErr:find("cancelled", 1, true) ~= nil
  end

  pcall(audit.emit, "harness.source.closed", {
    provider = "proc-cleanup",
    source_id = sourceId,
    sequence = seq,
    returncode = exitCode,
    leaf_pid = leafPid,
    descendant = descendant,
    ending = ending,
    cancelled = closeCancelled,
  }, { level = "info", context = { session_id = sessionId } })

  sess.emit({ type = "turn_completed", sessionId = sessionId, turnId = turnId })
end

local function cancelTurn() return true end
local function closeSession(sessionId) sessions[sessionId] = nil end

return {
  inspect = inspect,
  openSession = openSession,
  startTurn = startTurn,
  cancelTurn = cancelTurn,
  closeSession = closeSession,
}
`

// TestHostProcessTreeCleanup exercises real 3-OS descendant cleanup (child / grandchild / detached
// across exit / stop / zero) through the real bcn binary and Lua plugin process host (F105, F147).
func TestHostProcessTreeCleanup(t *testing.T) {
	bcnBin, err := ResolveBCNBin("")
	if err != nil {
		if os.Getenv("BCN_REQUIRE_PROCESS_CLEANUP") == "1" {
			t.Fatalf("BCN_REQUIRE_PROCESS_CLEANUP=1 but bcn binary unavailable: %v", err)
		}
		t.Skipf("bcn binary not installed in environment: %v", err)
	}

	tmp := t.TempDir()
	helperSrcDir := filepath.Join(tmp, "helper-src")
	if err := os.MkdirAll(helperSrcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(helperSrcDir, "go.mod"), []byte("module proctreehelper\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(helperSrcDir, "main.go"), []byte(procHelperMainSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(helperSrcDir, "attr_unix.go"), []byte(procHelperUnixSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(helperSrcDir, "attr_windows.go"), []byte(procHelperWinSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	helperBin, err := BuildGoBinary(helperSrcDir, filepath.Join(tmp, "proctree-helper"))
	if err != nil {
		t.Fatalf("build proctree-helper: %v", err)
	}

	harnessDir := filepath.Join(tmp, "harness-proc-cleanup")
	if err := os.MkdirAll(harnessDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(harnessDir, "plugin.toml"), []byte(procCleanupHarnessTOML), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(harnessDir, "index.lua"), []byte(procCleanupHarnessLua), 0o644); err != nil {
		t.Fatal(err)
	}

	homeDir := filepath.Join(tmp, "home")
	harnessZip := filepath.Join(tmp, "harness-proc-cleanup.zip")
	channelZip := filepath.Join(tmp, "channel-e2e.zip")
	if _, err := PackagePluginDir(harnessDir, harnessZip); err != nil {
		t.Fatalf("package cleanup harness: %v", err)
	}
	if _, err := PackageEmbedFS(fixtures.FS, "channel", channelZip); err != nil {
		t.Fatalf("package channel fixture: %v", err)
	}
	if _, err := InstallPluginZip(bcnBin, homeDir, harnessZip); err != nil {
		t.Fatalf("install cleanup harness: %v", err)
	}
	if _, err := InstallPluginZip(bcnBin, homeDir, channelZip); err != nil {
		t.Fatalf("install channel fixture: %v", err)
	}
	if err := PatchReceiptOverrides(homeDir, "harness-proc-cleanup", ReceiptOverrides{
		ExecOverrides: map[string]string{"proctree-helper": helperBin},
	}); err != nil {
		t.Fatalf("patch exec override: %v", err)
	}

	chSrv := NewE2EChannelServer()
	defer chSrv.Close()
	const agentID = "proc-cleanup"
	if err := WriteHarnessNodeConfig(homeDir, agentID, "harness-proc-cleanup", chSrv.URL(), "danger-full-access", 0, nil); err != nil {
		t.Fatalf("write config: %v", err)
	}

	node, err := StartBCNNode(bcnBin, homeDir, nil, filepath.Join(tmp, "node.log"))
	if err != nil {
		t.Fatalf("start bcn: %v", err)
	}
	t.Cleanup(func() { _ = node.Stop() })

	if _, err := node.WaitEvent(30*time.Second, 0, func(ev AuditEvent) bool {
		return ev.Type == "channel.connected" && ev.PluginID == "channel-e2e"
	}); err != nil {
		t.Fatalf("wait channel.connected: %v\nlog:\n%s", err, node.LogText())
	}

	type testCase struct {
		descendant string
		ending     string
	}
	var cases []testCase
	for _, desc := range []string{"child", "grandchild", "detached"} {
		for _, ending := range []string{"exit", "stop", "zero", "cancel"} {
			// Match 0.3 test_process_cleanup.py:29: once the root exits on Unix, a descendant
			// in its own session is neither in the root's process group nor tree; Windows Job
			// Objects still own it.
			if runtime.GOOS != "windows" && desc == "detached" && ending == "exit" {
				continue
			}
			cases = append(cases, testCase{descendant: desc, ending: ending})
		}
	}

	for idx, tc := range cases {
		t.Run(tc.descendant+"/"+tc.ending, func(t *testing.T) {
			afterSeq := node.LastEventSeq()
			chSrv.PushDM(fmt.Sprintf("case-%d-%s-%s", idx, tc.descendant, tc.ending), fmt.Sprintf("CASE:%s:%s", tc.descendant, tc.ending))
			if idx == 0 {
				// Approve conversation on first DM.
				approveDeadline := time.Now().Add(20 * time.Second)
				for time.Now().Before(approveDeadline) {
					if node.ApprovePendingReviews(agentID) > 0 {
						break
					}
					time.Sleep(150 * time.Millisecond)
				}
			}

			closedEv, err := node.WaitEvent(30*time.Second, afterSeq, func(ev AuditEvent) bool {
				return ev.Type == "harness.source.closed" &&
					fmt.Sprint(ev.Payload["descendant"]) == tc.descendant &&
					fmt.Sprint(ev.Payload["ending"]) == tc.ending
			})
			if err != nil {
				evs, _ := node.EventsSinceAll(afterSeq)
				t.Fatalf("wait harness.source.closed: %v\nevents since %d: %+v\nlog:\n%s", err, afterSeq, evs, node.LogText())
			}
			if _, err := node.WaitEvent(30*time.Second, afterSeq, func(ev AuditEvent) bool {
				return ev.Type == "harness.turn_completed"
			}); err != nil {
				t.Fatalf("wait harness.turn_completed: %v\nlog:\n%s", err, node.LogText())
			}

			wantSeq := float64(2)
			if tc.ending == "exit" {
				wantSeq = 3
			}
			if gotSeq, _ := closedEv.Payload["sequence"].(float64); gotSeq != wantSeq {
				t.Fatalf("harness.source.closed sequence = %v, want %v (payload=%+v)", gotSeq, wantSeq, closedEv.Payload)
			}
			leafPIDFloat, _ := closedEv.Payload["leaf_pid"].(float64)
			leafPID := int(leafPIDFloat)
			if leafPID <= 0 {
				t.Fatalf("expected positive leaf_pid in harness.source.closed, got %+v", closedEv.Payload)
			}

			// Verify the real descendant process has exited cleanly.
			deadDeadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadDeadline) && PIDAlive(leafPID) {
				time.Sleep(100 * time.Millisecond)
			}
			if PIDAlive(leafPID) {
				KillPID(leafPID)
				t.Fatalf("descendant pid=%d (%s/%s) leaked alive after process cleanup", leafPID, tc.descendant, tc.ending)
			}
			if tc.ending == "exit" {
				if rc, _ := closedEv.Payload["returncode"].(float64); rc != 7 {
					t.Fatalf("expected returncode=7 on exit case, got %v", closedEv.Payload["returncode"])
				}
			} else if tc.ending == "stop" {
				if rc, _ := closedEv.Payload["returncode"].(float64); rc != 0 {
					t.Fatalf("expected returncode=0 on graceful stop case, got %v", closedEv.Payload["returncode"])
				}
			} else if tc.ending == "cancel" {
				if cancelled, _ := closedEv.Payload["cancelled"].(bool); !cancelled {
					t.Fatalf("expected cancelled=true on cancel case, got %+v", closedEv.Payload)
				}
			}
			t.Logf("verified %s/%s: leaf_pid=%d cleaned up cleanly (seq=%v)", tc.descendant, tc.ending, leafPID, closedEv.Payload["sequence"])
		})
	}
}
