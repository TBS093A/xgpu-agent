//go:build !windows

package runner

import (
	"os"
	"os/exec"
	"syscall"
)

// prepareNativeCmd puts the workload into its own process group so cancelling a launcher
// (such as torchrun) tears down all spawned worker processes instead of leaving orphaned children
// holding the stdout/stderr pipe open.
func prepareNativeCmd(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func interruptProcessTree(p *os.Process) {
	if p == nil {
		return
	}
	if err := syscall.Kill(-p.Pid, syscall.SIGINT); err != nil {
		_ = p.Signal(os.Interrupt)
	}
}

func killProcessTree(p *os.Process) {
	if p == nil {
		return
	}
	if err := syscall.Kill(-p.Pid, syscall.SIGKILL); err != nil {
		_ = p.Kill()
	}
}
