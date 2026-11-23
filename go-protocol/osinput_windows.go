//go:build windows

package main

import (
	"syscall"
	"time"
	"unsafe"
)

type POINT struct{ X, Y int32 }

var (
	user32DLL                      = syscall.NewLazyDLL("user32.dll")
	user32SetProcessDPIAware       = user32DLL.NewProc("SetProcessDPIAware")
	user32EnumWindows              = user32DLL.NewProc("EnumWindows")
	user32GWTPID                   = user32DLL.NewProc("GetWindowThreadProcessId")
	user32GetWindowRect            = user32DLL.NewProc("GetWindowRect")
	user32ClientToScreen           = user32DLL.NewProc("ClientToScreen")
	user32SetCursorPos             = user32DLL.NewProc("SetCursorPos")
	user32MouseEvent               = user32DLL.NewProc("mouse_event")
	user32ShowWindow               = user32DLL.NewProc("ShowWindow")
	user32SetForeground            = user32DLL.NewProc("SetForegroundWindow")
	user32BringToTop               = user32DLL.NewProc("BringWindowToTop")
	user32GetForeground            = user32DLL.NewProc("GetForegroundWindow")
	user32GetWindowThreadProcessId = user32DLL.NewProc("GetWindowThreadProcessId")
	user32AttachThreadInput        = user32DLL.NewProc("AttachThreadInput")
	user32GetCurrentThreadId       = user32DLL.NewProc("GetCurrentThreadId")
	user32SetWindowPos             = user32DLL.NewProc("SetWindowPos")
	kernel32DLL                    = syscall.NewLazyDLL("kernel32.dll")
	kernel32GetCurrentThreadId     = kernel32DLL.NewProc("GetCurrentThreadId")
)

const (
	mouseEventLeftDown = 0x0002
	mouseEventLeftUp   = 0x0004
	swRestore          = 9
	hwNDTopMost        = ^uintptr(0) // -1
	hwNDNotTopMost     = ^uintptr(1) // -2
	swpNoMove          = 0x0002
	swpNoSize          = 0x0001
	swpShowWindow      = 0x0040
)

// 本进程保持“非 DPI 感知”：Windows 把所有坐标 API 虚拟化到 96dpi 虚拟桌面，
// 而 Chrome（同样非 DPI 感知）的客户区 CSS 像素恰好等于虚拟桌面像素，
// 因此 “ClientToScreen + CSS 偏移” 得到的坐标与 SetCursorPos 的坐标空间自洽。
// （test26 实测该配方能让 Turnstile 勾选框进入 Verifying 状态。）

// 让进程以物理像素工作（与 UI Automation 返回的坐标系统一致）。
func init() {
	_, _, _ = user32SetProcessDPIAware.Call()
}

// findChromeHwnd 找指定进程的主 Chrome 窗口（宽高最大的那个，排除小弹窗）。
func findChromeHwnd(pid int) (uintptr, bool) {
	type cand struct {
		hwnd uintptr
		w, h int32
	}
	var best cand
	cb := syscall.NewCallback(func(hwnd, param uintptr) uintptr {
		var p int32
		_, _, _ = user32GWTPID.Call(hwnd, uintptr(unsafe.Pointer(&p)))
		if int(p) != pid {
			return 1
		}
		var r [4]int32
		_, _, _ = user32GetWindowRect.Call(hwnd, uintptr(unsafe.Pointer(&r[0])))
		w, h := r[2]-r[0], r[3]-r[1]
		if w > 800 && h > 500 && w*h > best.w*best.h {
			best = cand{hwnd: hwnd, w: w, h: h}
		}
		return 1
	})
	_, _, _ = user32EnumWindows.Call(cb, 0)
	return best.hwnd, best.hwnd != 0
}

// chromeTitleBarH 返回窗口标题栏像素高（客户区之上那段）。
func chromeTitleBarH(pid int) int {
	hwnd, ok := findChromeHwnd(pid)
	if !ok {
		return 0
	}
	var r [4]int32
	_, _, _ = user32GetWindowRect.Call(hwnd, uintptr(unsafe.Pointer(&r[0])))
	var pt POINT
	if ret, _, _ := user32ClientToScreen.Call(uintptr(hwnd), uintptr(unsafe.Pointer(&pt))); ret != 0 {
		if h := int(pt.Y) - int(r[1]); h > 0 {
			return h
		}
	}
	return 0
}

// chromeFocusWindow 把 Chrome 主窗口提到前台并恢复显示。
// 窗口不在前台时，SetCursorPos + 鼠标事件点下去会落到别的窗口上，
// Turnstile 勾选框根本收不到事件（表现就是一直卡在 "Checking your Browser…"）。
func chromeFocusWindow(pid int) bool {
	hwnd, ok := findChromeHwnd(pid)
	if !ok {
		return false
	}
	_, _, _ = user32ShowWindow.Call(hwnd, swRestore)
	// AttachThreadInput 绕过 Windows 的前台锁，保证 SetForegroundWindow 生效
	if fg, _, _ := user32GetForeground.Call(); fg != 0 {
		curTid, _, _ := kernel32GetCurrentThreadId.Call()
		fgTid, _, _ := user32GetWindowThreadProcessId.Call(fg, 0)
		if fgTid != 0 && fgTid != curTid {
			_, _, _ = user32AttachThreadInput.Call(curTid, fgTid, 1)
			defer user32AttachThreadInput.Call(curTid, fgTid, 0)
		}
	}
	_, _, _ = user32BringToTop.Call(hwnd)
	_, _, _ = user32SetForeground.Call(hwnd)
	time.Sleep(220 * time.Millisecond)
	return true
}

// chromeForceTop 把 Chrome 窗口临时提到最顶层（HWND_TOPMOST）。
// 后台进程调 SetForegroundWindow 常被 Windows 前台锁挡掉，
// 而 SetWindowPos(HWND_TOPMOST) 不受这个限制——这样绝对坐标点击才会落在 Chrome 上。
// 返回一个还原函数，调用后把窗口从最顶层撤下来。
func chromeForceTop(pid int) func() {
	hwnd, ok := findChromeHwnd(pid)
	if !ok {
		return func() {}
	}
	_, _, _ = user32ShowWindow.Call(hwnd, swRestore)
	_, _, _ = user32SetWindowPos.Call(hwnd, hwNDTopMost, 0, 0, 0, 0,
		swpNoMove|swpNoSize|swpShowWindow)
	time.Sleep(180 * time.Millisecond)
	return func() {
		_, _, _ = user32SetWindowPos.Call(hwnd, hwNDNotTopMost, 0, 0, 0, 0,
			swpNoMove|swpNoSize|swpShowWindow)
	}
}

// chromeOSClickScreen 用系统级真实鼠标点绝对屏幕坐标（物理像素）。
func chromeOSClickScreen(screenX, screenY float64) (bool, string) {
	_, _, _ = user32SetCursorPos.Call(uintptr(int32(screenX)), uintptr(int32(screenY)))
	time.Sleep(150 * time.Millisecond)
	_, _, _ = user32SetCursorPos.Call(uintptr(int32(screenX)), uintptr(int32(screenY)))
	time.Sleep(90 * time.Millisecond)
	_, _, _ = user32MouseEvent.Call(mouseEventLeftDown, 0, 0, 0, 0)
	time.Sleep(130 * time.Millisecond)
	_, _, _ = user32MouseEvent.Call(mouseEventLeftUp, 0, 0, 0, 0)
	return true, "os-screen-click"
}

// chromeOSClick 用系统级鼠标在 Chrome 客户区 (clientX,clientY)（CSS 像素）点一下。
// SetCursorPos + mouse_event 走 OS 事件管线（isTrusted=true），
// Turnstile 行为分析里与真人无法区分。
func chromeOSClick(pid int, clientX, clientY float64) (bool, string) {
	hwnd, ok := findChromeHwnd(pid)
	if !ok {
		return false, "chrome-window-not-found"
	}
	var pt POINT
	ret, _, _ := user32ClientToScreen.Call(uintptr(hwnd), uintptr(unsafe.Pointer(&pt)))
	if ret == 0 {
		return false, "client-to-screen-failed"
	}
	sx := float64(pt.X) + clientX
	sy := float64(pt.Y) + clientY
	_, _, _ = user32SetCursorPos.Call(uintptr(int32(sx)), uintptr(int32(sy)))
	time.Sleep(150 * time.Millisecond)
	_, _, _ = user32SetCursorPos.Call(uintptr(int32(sx)), uintptr(int32(sy)))
	time.Sleep(80 * time.Millisecond)
	_, _, _ = user32MouseEvent.Call(mouseEventLeftDown, 0, 0, 0, 0)
	time.Sleep(130 * time.Millisecond)
	_, _, _ = user32MouseEvent.Call(mouseEventLeftUp, 0, 0, 0, 0)
	return true, "os-click-done"
}
