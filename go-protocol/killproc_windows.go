//go:build windows

package main

import (
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// killProcessTree 杀掉 Chrome 进程树（Windows：taskkill /T）。
func killProcessTree(pid int) {
	_ = exec.Command("taskkill", "/PID", strconv.Itoa(pid), "/T", "/F").Run()
}

// chromeSysProcAttr Windows 下无需额外进程组设置。
func chromeSysProcAttr() *syscall.SysProcAttr {
	return nil
}

// chromeJob 是 Kill-on-close 作业对象：本进程一退出（包括被强杀、关窗口、
// 任务管理器结束），Windows 会把 Chrome 整个进程树一起干掉。
// 之前只依赖 defer 里的 taskkill：Go 进程被 Stop-Process 强杀时 defer
// 根本不会执行，于是留下孤立 Chrome 窗口。
var (
	chromeJobOnce sync.Once
	chromeJob     windows.Handle
)

func assignToChromeKillJob(p *os.Process) {
	if p == nil {
		return
	}
	chromeJobOnce.Do(func() {
		h, err := windows.CreateJobObject(nil, nil)
		if err != nil {
			return
		}
		info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
		info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
		if _, err := windows.SetInformationJobObject(
			h,
			windows.JobObjectExtendedLimitInformation,
			uintptr(unsafe.Pointer(&info)),
			uint32(unsafe.Sizeof(info)),
		); err != nil {
			windows.CloseHandle(h)
			return
		}
		chromeJob = h
	})
	if chromeJob == 0 {
		return
	}
	ph, err := windows.OpenProcess(
		windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE,
		false,
		uint32(p.Pid),
	)
	if err != nil {
		return
	}
	defer windows.CloseHandle(ph)
	_ = windows.AssignProcessToJobObject(chromeJob, ph)
}

// killChromeUsingProfile 干掉正在占用指定 profile 目录的 Chrome 进程。
//
// 上一次运行被强杀（比如关窗口时）Chrome 可能还留着，
// 新开的 Chrome 会直接转发到旧实例然后自己退出，
// 表现就是「CDP 浏览器未就绪 / Opening in existing browser session」。
// 只匹配 --user-data-dir 指向同一个目录的进程，用户自己的 Chrome 不受影响。
func killChromeUsingProfile(profileDir string) {
	if strings.TrimSpace(profileDir) == "" {
		return
	}
	dir := strings.ReplaceAll(profileDir, "'", "''")
	script := "$ErrorActionPreference='SilentlyContinue';" +
		"Get-CimInstance Win32_Process -Filter \"Name='chrome.exe'\" | " +
		"Where-Object { $_.CommandLine -and $_.CommandLine -like '*" + dir + "*' } | " +
		"ForEach-Object { Stop-Process -Id $_.ProcessId -Force }"
	_ = exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command", script).Run()
}
