//go:build !windows

package main

// cfUIAClickChallenge 非 Windows 平台不支持。
func cfUIAClickChallenge(pid int) (bool, string) { return false, "" }

// cfUIAChallengeState 非 Windows 平台不支持。
func cfUIAChallengeState(pid int) string { return "unknown" }

// cfUIAChallengeRect 非 Windows 平台不支持（拿不到控件矩形）。
func cfUIAChallengeRect(pid int) (float64, float64, float64, float64, bool) {
	return 0, 0, 0, 0, false
}
