//go:build !windows

package main

import (
	"os"
	"syscall"
)

// killProcessTree 杀掉 Chrome 整个进程组（Linux 下以 Setpgid 启动）。
func killProcessTree(pid int) {
	_ = syscall.Kill(-pid, syscall.SIGKILL)
}

// chromeSysProcAttr 独立进程组，便于整树清理；root 运行需 --no-sandbox。
func chromeSysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true}
}

// killChromeUsingProfile 非 Windows 平台上没有同名残留问题，空实现即可。
func killChromeUsingProfile(profileDir string) {}

// assignToChromeKillJob 只有 Windows 需要作业对象；Linux 用进程组即可。
func assignToChromeKillJob(p *os.Process) {}

var _ = os.Getenv
