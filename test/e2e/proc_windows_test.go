//go:build e2e && windows

package e2e

import (
	"os"
	"os/exec"
	"syscall"
)

// detach pone el proceso en su propio grupo para poder mandarle Ctrl+Break solo a él.
func detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP}
}

var generateCtrlEvent = syscall.NewLazyDLL("kernel32.dll").NewProc("GenerateConsoleCtrlEvent")

// interrupt manda Ctrl+Break, que Go entrega como os.Interrupt.
func interrupt(p *os.Process) error {
	if ok, _, err := generateCtrlEvent.Call(syscall.CTRL_BREAK_EVENT, uintptr(p.Pid)); ok == 0 {
		return err
	}
	return nil
}
