//go:build !windows

package main

// chromeFocusWindow 非 Windows 平台没有窗口可聚焦，空实现。
func chromeFocusWindow(pid int) bool { return false }

// chromeForceTop 非 Windows 平台没有窗口层级概念，返回一个空操作函数。
func chromeForceTop(pid int) func() { return func() {} }

// chromeTitleBarH 非 Windows 平台没有标题栏概念，返回 0。
func chromeTitleBarH(pid int) int { return 0 }

// chromeOSClick 非 Windows 平台没有系统级鼠标注入，空实现。
func chromeOSClick(pid int, clientX, clientY float64) (bool, string) { return false, "unsupported" }

// chromeOSClickScreen 非 Windows 平台没有系统级鼠标注入，空实现。
func chromeOSClickScreen(screenX, screenY float64) (bool, string) { return false, "unsupported" }
