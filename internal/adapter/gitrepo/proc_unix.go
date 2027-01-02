//go:build !windows

package gitrepo

import "os/exec"

func hideWindow(_ *exec.Cmd) {}
