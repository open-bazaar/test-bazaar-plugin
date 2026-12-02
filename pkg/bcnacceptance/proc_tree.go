package bcnacceptance

import (
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"
)

// ProcInfo holds lightweight process metadata read from /proc on Linux.
type ProcInfo struct {
	PID     int
	PPID    int
	State   string
	Cmdline string
	Env     map[string]string
}

// LinuxDescendants returns all descendant processes of rootPID via /proc.
func LinuxDescendants(rootPID int) []ProcInfo {
	if runtime.GOOS != "linux" || rootPID <= 0 {
		return nil
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	byParent := map[int][]ProcInfo{}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 0 {
			continue
		}
		statBytes, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if err != nil {
			continue
		}
		statStr := string(statBytes)
		rparen := strings.LastIndexByte(statStr, ')')
		if rparen < 0 || rparen+2 >= len(statStr) {
			continue
		}
		fields := strings.Fields(statStr[rparen+2:])
		if len(fields) < 2 {
			continue
		}
		state := fields[0]
		ppid, err := strconv.Atoi(fields[1])
		if err != nil {
			continue
		}
		cmdBytes, _ := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
		cmdline := strings.TrimSpace(strings.ReplaceAll(string(cmdBytes), "\x00", " "))
		envMap := map[string]string{}
		if envBytes, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", pid)); err == nil {
			for _, kv := range strings.Split(string(envBytes), "\x00") {
				if k, v, ok := strings.Cut(kv, "="); ok {
					envMap[k] = v
				}
			}
		}
		byParent[ppid] = append(byParent[ppid], ProcInfo{
			PID:     pid,
			PPID:    ppid,
			State:   state,
			Cmdline: cmdline,
			Env:     envMap,
		})
	}
	var out []ProcInfo
	queue := []int{rootPID}
	seen := map[int]bool{rootPID: true}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, child := range byParent[cur] {
			if seen[child.PID] {
				continue
			}
			seen[child.PID] = true
			out = append(out, child)
			queue = append(queue, child.PID)
		}
	}
	return out
}

// PIDAliveLinux reports whether pid exists in /proc and is not a zombie.
func PIDAliveLinux(pid int) bool {
	if runtime.GOOS != "linux" || pid <= 0 {
		return false
	}
	statBytes, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return false
	}
	statStr := string(statBytes)
	rparen := strings.LastIndexByte(statStr, ')')
	if rparen < 0 || rparen+2 >= len(statStr) {
		return false
	}
	fields := strings.Fields(statStr[rparen+2:])
	return len(fields) > 0 && fields[0] != "Z"
}

// PIDExistsLinux reports whether pid still has an entry in /proc, including
// zombies that have not yet been reaped by their parent.
func PIDExistsLinux(pid int) bool {
	if runtime.GOOS != "linux" || pid <= 0 {
		return false
	}
	_, err := os.Stat(fmt.Sprintf("/proc/%d/stat", pid))
	return err == nil
}
