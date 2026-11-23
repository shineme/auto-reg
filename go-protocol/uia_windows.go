//go:build windows

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

// cfUIAChallengeState 用 UI Automation 读 Turnstile 控件的无障碍状态：
//
//	"checkbox" —— 页面里还有 “Verify you are human” 复选框，需要点一下
//	"solved"   —— 已经变成 “Success”，别再点（点了会被重置）
//	"unknown"  —— 读不到（widget 还在转圈 / 页面还没渲染出来）
func cfUIAChallengeState(pid int) string {
	if pid <= 0 {
		return "unknown"
	}
	script := `Add-Type -AssemblyName UIAutomationClient,UIAutomationTypes
$targetPid = ` + strconv.Itoa(pid) + `
$root = [System.Windows.Automation.AutomationElement]::RootElement
$winCond = New-Object System.Windows.Automation.PropertyCondition([System.Windows.Automation.AutomationElement]::ProcessIdProperty, $targetPid)
$wins = $root.FindAll([System.Windows.Automation.TreeScope]::Children, $winCond)
$sawCheckbox = $false
$sawVerifying = $false
foreach ($win in $wins) {
  $els = $win.FindAll([System.Windows.Automation.TreeScope]::Descendants, [System.Windows.Automation.Condition]::TrueCondition)
  foreach ($el in $els) {
    $name = $el.Current.Name
    if ($name -match '^\s*Success' -or $name -like '*Verification successful*' -or $name -like '*已验证*') {
      Write-Output 'solved'
      exit 0
    }
    if ($name -like '*Verify you are human*' -or $name -like '*请验证您是真人*') {
      $sawCheckbox = $true
      continue
    }
    if ($name -like '*Verifying*' -or $name -like '*Checking your browser*' -or $name -like '*正在验证*' -or $name -like '*验证中*') {
      $sawVerifying = $true
    }
  }
}
if ($sawCheckbox) { Write-Output 'checkbox'; exit 0 }
if ($sawVerifying) { Write-Output 'verifying'; exit 0 }
Write-Output 'unknown'
exit 0
`
	cmd := exec.Command("powershell.exe", "-NoProfile", "-STA", "-NonInteractive", "-Command", script)
	out, _ := cmd.CombinedOutput()
	state := strings.TrimSpace(string(out))
	if state == "" {
		return "unknown"
	}
	if i := strings.IndexAny(state, "\r\n"); i >= 0 {
		state = strings.TrimSpace(state[:i])
	}
	if os.Getenv("MINIMAX_CF_DEBUG") == "1" {
		_ = os.WriteFile(filepath.Join(os.TempDir(), "cf-uia-state.txt"), []byte(state), 0o644)
	}
	switch state {
	case "checkbox", "solved", "verifying":
		return state
	}
	return "unknown"
}

// cfUIAChallengeRect 用 UI Automation 取“Verify you are human”复选框的屏幕矩形（物理像素）。
// 拿到矩形后用 OS 真实鼠标点中心，事件是 isTrusted=true 的，Turnstile 无法区分。
func cfUIAChallengeRect(pid int) (float64, float64, float64, float64, bool) {
	if pid <= 0 {
		return 0, 0, 0, 0, false
	}
	script := `Add-Type -AssemblyName UIAutomationClient,UIAutomationTypes
$targetPid = ` + strconv.Itoa(pid) + `
$root = [System.Windows.Automation.AutomationElement]::RootElement
$winCond = New-Object System.Windows.Automation.PropertyCondition([System.Windows.Automation.AutomationElement]::ProcessIdProperty, $targetPid)
$wins = $root.FindAll([System.Windows.Automation.TreeScope]::Children, $winCond)
$fallback = ''
foreach ($win in $wins) {
  $els = $win.FindAll([System.Windows.Automation.TreeScope]::Descendants, [System.Windows.Automation.Condition]::TrueCondition)
  foreach ($el in $els) {
    $r = $el.Current.BoundingRectangle
    if ($r.Width -le 0 -or $r.Height -le 0) { continue }
    $auto = $el.Current.AutomationId
    $name = $el.Current.Name
    # Turnstile 容器（cf-chl-widget-*）就是整个挑战框，勾选框在它左侧
    if ($auto -like 'cf-chl-widget*') {
      Write-Output ("{0}|{1}|{2}|{3}" -f $r.X, $r.Y, $r.Width, $r.Height)
      exit 0
    }
    if ($name -like '*Verify you are human*' -or $name -like '*请验证您是真人*') {
      Write-Output ("{0}|{1}|{2}|{3}" -f $r.X, $r.Y, $r.Width, $r.Height)
      exit 0
    }
    if ($name -like '*Widget containing a Cloudflare security challenge*' -and $fallback -eq '') {
      $fallback = ("{0}|{1}|{2}|{3}" -f $r.X, $r.Y, $r.Width, $r.Height)
    }
  }
}
if ($fallback -ne '') { Write-Output $fallback; exit 0 }
exit 1
`
	cmd := exec.Command("powershell.exe", "-NoProfile", "-STA", "-NonInteractive", "-Command", script)
	out, _ := cmd.CombinedOutput()
	line := strings.TrimSpace(string(out))
	if line == "" {
		return 0, 0, 0, 0, false
	}
	parts := strings.Split(line, "|")
	if len(parts) != 4 {
		return 0, 0, 0, 0, false
	}
	f := make([]float64, 4)
	for i, p := range parts {
		v, err := strconv.ParseFloat(strings.TrimSpace(p), 64)
		if err != nil {
			return 0, 0, 0, 0, false
		}
		f[i] = v
	}
	return f[0], f[1], f[2], f[3], true
}

// cfUIAClickChallenge 用 Windows UI Automation 点击 Chrome 无障碍树里的
// "Verify you are human" / "请验证您是真人" 复选框。
// 与 CUA 成功点击走同一条 UIA 路径，避免坐标换算误差。
func cfUIAClickChallenge(pid int) (bool, string) {
	if pid <= 0 {
		return false, ""
	}
	script := `Add-Type -AssemblyName UIAutomationClient,UIAutomationTypes
$targetPid = ` + strconv.Itoa(pid) + `
$root = [System.Windows.Automation.AutomationElement]::RootElement
$winCond = New-Object System.Windows.Automation.PropertyCondition([System.Windows.Automation.AutomationElement]::ProcessIdProperty, $targetPid)
$wins = $root.FindAll([System.Windows.Automation.TreeScope]::Children, $winCond)
foreach ($win in $wins) {
  $els = $win.FindAll([System.Windows.Automation.TreeScope]::Descendants, [System.Windows.Automation.Condition]::TrueCondition)
  foreach ($el in $els) {
    $name = $el.Current.Name
    if ($name -like '*Verify you are human*' -or $name -like '*请验证您是真人*') {
      try {
        $inv = $el.GetCurrentPattern([System.Windows.Automation.InvokePattern]::Pattern)
        $inv.Invoke()
        Write-Output 'uia-invoke'
        exit 0
      } catch {}
      try {
        $tog = $el.GetCurrentPattern([System.Windows.Automation.TogglePattern]::Pattern)
        $tog.Toggle()
        Write-Output 'uia-toggle'
        exit 0
      } catch {}
      try {
        $leg = $el.GetCurrentPattern([System.Windows.Automation.LegacyIAccessiblePattern]::Pattern)
        $leg.DoDefaultAction()
        Write-Output 'uia-legacy'
        exit 0
      } catch {}
      try {
        $el.SetFocus()
        Write-Output 'uia-focus'
        exit 0
      } catch {}
    }
  }
}
Write-Output 'uia-not-found'
exit 1
`
	cmd := exec.Command("powershell.exe", "-NoProfile", "-STA", "-NonInteractive", "-Command", script)
	out, err := cmd.CombinedOutput()
	reason := strings.TrimSpace(string(out))
	if reason == "" {
		reason = "uia-error"
	}
	if err != nil && !strings.Contains(reason, "uia-") {
		return false, reason
	}
	if strings.HasPrefix(reason, "uia-not-found") || reason == "uia-error" {
		return false, reason
	}
	return true, reason
}
