//go:build windows

package gitrepo

import (
	"os/exec"
	"syscall"
)

// createNoWindow evita que el daemon, que no tiene consola, abra una ventana por cada git.
const createNoWindow = 0x08000000

func hideWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindow}
}
