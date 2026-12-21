//go:build windows

package runner

import (
	"os"
	"os/exec"
	"strconv"
)

func prepareNativeCmd(_ *exec.Cmd) {}

func interruptProcessTree(p *os.Process) {
	if p == nil {
		return
	}
	_ = p.Signal(os.Interrupt) // Windows workloads observe XGPU_STOP_FILE for graceful stops
}

// killProcessTree terminates the entire Windows process tree (parent launcher + child workers
// such as torchrun's python ranks) so orphaned children cannot keep the stdout/stderr pipe open
// and wedge the agent's task slot after cancellation.
func killProcessTree(p *os.Process) {
	if p == nil {
		return
	}
	_ = exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(p.Pid)).Run()
	_ = p.Kill()
}
