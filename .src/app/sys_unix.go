//go:build !windows

package main

import (
	"os"
	"os/exec"
	"syscall"
)

func linkCount(_ string, fi os.FileInfo) uint64 {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return uint64(st.Nlink)
	}
	return 0
}

// detach keeps Ctrl-C in the terminal from reaching a helper process.
func detach(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} }

func enableANSI() bool { return true }
