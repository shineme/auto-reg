package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// cursorAccountResult 是单个 Cursor 账号的结果，落盘给前端和后续签到用。
type cursorAccountResult struct {
	Email     string    `json:"email"`
	PanelUser string    `json:"panelUser"`
	SignInID  string    `json:"signInId"`
	Provider  string    `json:"provider"`
	OK        bool      `json:"ok"`
	Error     string    `json:"error,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
}

// cursorTestDir 返回 Cursor 流程的独立工作目录，避免污染主批量产物。
func cursorTestDir(cfg Config) string {
	return filepath.Join(cfg.OutputDir, "cursor-test")
}

// prepareCursorTestPool 把主号池复制一份到测试目录，测试只动副本。
// 现在 Cursor 与 MiniMax 共用主号池、按平台分别记账，这个副本只作为老流程的兜底。
func prepareCursorTestPool(cfg Config) (string, error) {
	dir := cursorTestDir(cfg)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	pool := filepath.Join(dir, "pool.json")
	if _, err := os.Stat(pool); err == nil {
		return pool, nil
	}
	raw, err := os.ReadFile(cfg.HotmailPool)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(pool, raw, 0o600); err != nil {
		return "", err
	}
	return pool, nil
}

// saveCursorResult 把一次结果写进结果目录。
func saveCursorResult(cfg Config, res cursorAccountResult) {
	dir := filepath.Join(cursorTestDir(cfg), "results")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return
	}
	name := fmt.Sprintf("%d-%s.json", res.CreatedAt.Unix(), res.Email)
	data, _ := json.MarshalIndent(res, "", "  ")
	_ = os.WriteFile(filepath.Join(dir, name), data, 0o600)
}

// runCLITestCursor 用号池里的一个 hotmail 账号跑一遍 Cursor 注册授权。
// cursorDirectProxy 为 true 时 Chrome 不走本地代理桥，直接用系统代理。
var cursorDirectProxy = os.Getenv("MINIMAX_CURSOR_DIRECT") == "1"

// cursorBrowserProxy 单独指定 Cursor 浏览器走的代理（留空则用配置里的代理）。
// 用途：面板 / 邮箱取信和浏览器可能需要不同出口，Cursor 对数据中心 IP 很敏感。
var cursorBrowserProxy = ""

// resolveCursorBrowserProxy 决定 Cursor 浏览器用哪个出口。
func resolveCursorBrowserProxy(cfg Config) string {
	if cursorDirectProxy {
		// 显式要求直连。
		return ""
	}
	if cursorBrowserProxy != "" {
		return cursorBrowserProxy
	}
	// Cursor 单独配了住宅代理就用它。
	//
	// Cursor 对数据中心 IP 极其敏感，而且 Turnstile 要求整个挑战流程
	// 固定同一个出口 IP。用通用代理（cliproxy / 节点池）会把出口 IP
	// 换成机房 IP，一换就被判成代理滥用。
	if strings.TrimSpace(cfg.CursorProxy) != "" {
		return cfg.CursorProxy
	}
	return cfg.ProxyURL
}

// cursorEgress 是一次 Cursor 尝试使用的出口。
type cursorEgress struct {
	label      string
	proxyURL   string
	bridgeAddr string
	// needBridge 表示这条出口还没起代理桥，需要在这里新建。
	needBridge bool
}

// buildCursorEgressPlan 排出「直连 -> 代理」两段出口计划。
//
// 实测结论：Cloudflare 对 Cursor 的判定与出口 IP 强相关。
// 本机真实 IP 连续失败、换住宅代理成功；代理 IP 挂掉时真实 IP 也能兜底。
// 两种出口各试一遍，成功率才稳。
func buildCursorEgressPlan(cfg Config, currentBridge string) []cursorEgress {
	plan := []cursorEgress{}
	if currentBridge == "" {
		// 当前就是直连。
		plan = append(plan, cursorEgress{label: "直连（本机真实 IP）", proxyURL: "", bridgeAddr: ""})
	} else {
		plan = append(plan, cursorEgress{
			label:      fmt.Sprintf("代理 %s", cfg.CursorProxy),
			proxyURL:   cfg.CursorProxy,
			bridgeAddr: currentBridge,
		})
	}
	// 备用出口：直连 <-> 代理 互换。
	proxy := strings.TrimSpace(cfg.CursorProxy)
	if proxy == "" {
		proxy = strings.TrimSpace(cfg.ProxyURL)
	}
	if currentBridge == "" && proxy != "" {
		plan = append(plan, cursorEgress{
			label:      "代理 " + proxy,
			proxyURL:   proxy,
			bridgeAddr: "",
			needBridge: true,
		})
	} else if currentBridge != "" {
		plan = append(plan, cursorEgress{label: "直连（本机真实 IP）", proxyURL: "", bridgeAddr: ""})
	}
	return plan
}

func runCLITestCursor(panelBase, panelKey, email string) {
	cfg := loadCLIConfig()
	cfg.applyDefaults()
	if panelBase == "" {
		panelBase = cfg.Panel2Base
	}
	if panelBase == "" {
		panelBase = cfg.PanelBase
	}
	if panelKey == "" {
		panelKey = cfg.Panel2Key
	}
	if panelKey == "" {
		panelKey = cfg.PanelKey
	}
	fmt.Printf("[cursor] 面板 %s\n", panelBase)

	var dialer *ProxyDialer
	if cfg.ProxyURL != "" {
		d, err := NewProxyDialer(cfg.ProxyURL)
		if err != nil {
			fmt.Printf("[cursor] 代理配置错误: %v\n", err)
			return
		}
		d.SetOptionsEx(splitRegions(cfg.ProxyRegionRotate), cfg.ProxySessTime,
			parseProxyStyle(cfg.ProxyStyle), cfg.ProxyState, cfg.StickyEnabled(), cfg.ProxyRotateSession)
		dialer = d
	}
	bridgeAddr := ""
	if browserProxy := resolveCursorBrowserProxy(cfg); browserProxy != "" {
		bd, berr := NewProxyDialer(browserProxy)
		if berr != nil {
			fmt.Printf("[cursor] 浏览器代理配置错误: %v\n", berr)
			return
		}
		// 和 GUI 路径保持一致：规范化会话参数 + 生成 sticky 会话。
		// 不做这步，代理商会按「每连接换一个 IP」处理，
		// 而 Turnstile 要求整个挑战流程固定同一个出口 IP。
		bd.SetOptionsEx(splitRegions(cfg.ProxyRegionRotate), cfg.ProxySessTime,
			parseProxyStyle(cfg.ProxyStyle), cfg.ProxyState, cfg.StickyEnabled(), cfg.ProxyRotateSession)
		if bd.Enabled() {
			bridge, addr, err := StartLocalHTTPBridgeWithDialer(bd)
			if err != nil {
				fmt.Printf("[cursor] 启动本地代理桥失败: %v\n", err)
				return
			}
			defer bridge.Close()
			bridgeAddr = addr
		}
	}
	if bridgeAddr == "" {
		fmt.Printf("[cursor] 浏览器直连（不走代理）\n")
	} else {
		fmt.Printf("[cursor] 浏览器走本地代理桥 %s\n", bridgeAddr)
	}

	poolPath := cfg.HotmailPool
	store := NewHotmailPoolStore(poolPath)
	var acc *HotmailAccount
	var idx int
	if email != "" {
		pool, perr := LoadHotmailPool(poolPath)
		if perr != nil {
			fmt.Printf("[cursor] 读取号池失败: %v\n", perr)
			return
		}
		for i := range pool.Accounts {
			if strings.EqualFold(pool.Accounts[i].Email, email) {
				acc = &pool.Accounts[i]
				idx = i
				break
			}
		}
		if acc == nil {
			fmt.Printf("[cursor] 号池里没有 %s\n", email)
			return
		}
	} else {
		var cerr error
		acc, idx, cerr = store.ClaimFor(PlatformCursor)
		if cerr != nil {
			fmt.Printf("[cursor] 号池取号失败: %v\n", cerr)
			return
		}
	}
	fmt.Printf("[cursor] 使用邮箱 %s\n", acc.Email)

	ctx := context.Background()
	panel, err := NewPanelClient(panelBase, panelKey, dialer, cfg.ProxyDirectHosts)
	if err != nil {
		fmt.Printf("[cursor] 面板客户端错误: %v\n", err)
		store.FinalizeFor(PlatformCursor, idx, acc.Email, "available", err.Error(), "")
		return
	}
	if err := panel.Login(ctx); err != nil {
		fmt.Printf("[cursor] 面板登录失败: %v\n", err)
		store.FinalizeFor(PlatformCursor, idx, acc.Email, "available", err.Error(), "")
		return
	}

	mailClient := NewHotmailHTTPClient(30 * time.Second)
	fetchCode := func(ctx context.Context, notBefore time.Time) (string, error) {
		return PollHotmailCodeFor(ctx, mailClient, acc, notBefore, 3*time.Minute, "cursor")
	}
	fetchLink := func(ctx context.Context, notBefore time.Time) (string, error) {
		return PollHotmailLink(ctx, mailClient, acc, notBefore, 3*time.Minute, "cursor-confirm")
	}
	var res *CursorResult
	// 出口策略：先走直连（本机真实 IP），失败再切住宅代理重试。
	//
	// 实测：Cloudflare 对 Cursor 的判定跟出口 IP 强相关。本机真实 IP
	// 连续 3 次都卡在「无法切换到邮箱验证码登录」（Turnstile 直接判非真人），
	// 换成住宅代理后第 3 次点击就进了验证码页并成功授权。
	// 反过来也成立：代理 IP 失效时用真实 IP 兜底。两种出口都试一遍，
	// 成功率才稳。
	egresses := buildCursorEgressPlan(cfg, bridgeAddr)
	for _, eg := range egresses {
		if eg.needBridge {
			// 换出口时需要另起一个代理桥（直连 <-> 代理）。
			bd, berr := NewProxyDialer(eg.proxyURL)
			if berr != nil {
				fmt.Printf("[cursor] 备用出口代理配置错误: %v\n", berr)
				continue
			}
			bd.SetOptionsEx(splitRegions(cfg.ProxyRegionRotate), cfg.ProxySessTime,
				parseProxyStyle(cfg.ProxyStyle), cfg.ProxyState, cfg.StickyEnabled(), cfg.ProxyRotateSession)
			if bd.Enabled() {
				bridge, addr, berr2 := StartLocalHTTPBridgeWithDialer(bd)
				if berr2 != nil {
					fmt.Printf("[cursor] 备用出口代理桥启动失败: %v\n", berr2)
					continue
				}
				defer bridge.Close()
				eg.bridgeAddr = addr
			}
		}
		fmt.Printf("[cursor] 出口: %s\n", eg.label)
		flow := &CursorFlow{
			Panel:      panel,
			ChromePath: cfg.ChromePath,
			ProxyBidge: eg.bridgeAddr,
			ProfileDir: filepath.Join(cursorTestDir(cfg), "chrome-profiles"),
			FetchLink:  fetchLink,
		}
		attempts := 3
		for attempt := 1; attempt <= attempts; attempt++ {
			if attempt > 1 {
				fmt.Printf("[cursor] 第 %d 次尝试：换出口 IP 重试\n", attempt)
				if dialer != nil {
					dialer.RotateSession()
				}
				time.Sleep(5 * time.Second)
			}
			var aerr error
			res, aerr = flow.Execute(ctx, acc.Email, fetchCode, func(step string) {
				fmt.Printf("[cursor] %s\n", step)
			})
			err = aerr
			if err == nil {
				break
			}
			fmt.Printf("[cursor] 第 %d 次尝试失败: %v\n", attempt, err)
		}
		if err == nil {
			break
		}
		fmt.Printf("[cursor] 出口 %s 全部失败，换下一个出口\n", eg.label)
	}
	out := cursorAccountResult{Email: acc.Email, CreatedAt: time.Now(), Provider: cursorProviderID}
	if err != nil {
		out.Error = err.Error()
		fmt.Printf("[cursor] 失败: %v\n", err)
		store.FinalizeFor(PlatformCursor, idx, acc.Email, "available", err.Error(), "")
	} else {
		out.OK = true
		out.PanelUser = res.User
		out.SignInID = res.SignInID
		fmt.Printf("[cursor] 成功：邮箱 %s 面板账号 %s\n", res.Email, res.User)
		store.FinalizeFor(PlatformCursor, idx, acc.Email, "used", "", acc.RefreshToken)
		store.MarkPlatformUsed(PlatformCursor, idx, acc.Email, res.User, res.SignInID)
	}
	saveCursorResult(cfg, out)
}

// runCLICursorBatch 从号池连续取号跑 Cursor 授权，成功 count 个后收工。
func runCLICursorBatch(panelBase, panelKey string, count int) {
	cfg := loadCLIConfig()
	cfg.applyDefaults()
	if panelBase == "" {
		panelBase = cfg.Panel2Base
	}
	if panelBase == "" {
		panelBase = cfg.PanelBase
	}
	if panelKey == "" {
		panelKey = cfg.Panel2Key
	}
	if panelKey == "" {
		panelKey = cfg.PanelKey
	}
	if count <= 0 {
		count = 1
	}
	fmt.Printf("[cursor] 批量开始：目标 %d 个，面板 %s\n", count, panelBase)

	var dialer *ProxyDialer
	if cfg.ProxyURL != "" {
		if d, err := NewProxyDialer(cfg.ProxyURL); err == nil {
			dialer = d
		}
	}
	bridgeAddr := ""
	if browserProxy := resolveCursorBrowserProxy(cfg); browserProxy != "" {
		bd, berr := NewProxyDialer(browserProxy)
		if berr != nil {
			fmt.Printf("[cursor] 浏览器代理配置错误: %v\n", berr)
			return
		}
		if bd.Enabled() {
			bridge, addr, err := StartLocalHTTPBridgeWithDialer(bd)
			if err != nil {
				fmt.Printf("[cursor] 启动本地代理桥失败: %v\n", err)
				return
			}
			defer bridge.Close()
			bridgeAddr = addr
		}
	}
	if bridgeAddr == "" {
		fmt.Printf("[cursor] 浏览器直连（不走代理）\n")
	} else {
		fmt.Printf("[cursor] 浏览器走本地代理桥 %s\n", bridgeAddr)
	}
	poolPath := cfg.HotmailPool
	store := NewHotmailPoolStore(poolPath)
	ctx := context.Background()
	panel, err := NewPanelClient(panelBase, panelKey, dialer, cfg.ProxyDirectHosts)
	if err == nil {
		err = panel.Login(ctx)
	}
	if err != nil {
		fmt.Printf("[cursor] 面板登录失败: %v\n", err)
		return
	}
	mailClient := NewHotmailHTTPClient(30 * time.Second)
	ok, fail := 0, 0
	for ok < count {
		acc, idx, cerr := store.ClaimFor(PlatformCursor)
		if cerr != nil {
			fmt.Printf("[cursor] 号池取号失败: %v\n", cerr)
			break
		}
		flow := &CursorFlow{
			Panel:      panel,
			ChromePath: cfg.ChromePath,
			ProxyBidge: bridgeAddr,
			ProfileDir: filepath.Join(cursorTestDir(cfg), "chrome-profiles"),
			FetchLink: func(ctx context.Context, notBefore time.Time) (string, error) {
				return PollHotmailLink(ctx, mailClient, acc, notBefore, 3*time.Minute, "cursor-confirm")
			},
		}
		res, rerr := flow.Execute(ctx, acc.Email, func(ctx context.Context, notBefore time.Time) (string, error) {
			return PollHotmailCodeFor(ctx, mailClient, acc, notBefore, 3*time.Minute, "cursor")
		}, func(step string) {
			fmt.Printf("[cursor][%s] %s\n", acc.Email, step)
		})
		out := cursorAccountResult{Email: acc.Email, CreatedAt: time.Now(), Provider: cursorProviderID}
		if rerr != nil {
			fail++
			out.Error = rerr.Error()
			store.FinalizeFor(PlatformCursor, idx, acc.Email, "available", rerr.Error(), "")
			fmt.Printf("[cursor] 失败: %v\n", rerr)
		} else {
			ok++
			out.OK = true
			out.PanelUser = res.User
			out.SignInID = res.SignInID
			store.FinalizeFor(PlatformCursor, idx, acc.Email, "used", "", acc.RefreshToken)
			store.MarkPlatformUsed(PlatformCursor, idx, acc.Email, res.User, res.SignInID)
			fmt.Printf("[cursor] 成功 %d/%d：%s -> 面板账号 %s\n", ok, count, res.Email, res.User)
		}
		saveCursorResult(cfg, out)
	}
	fmt.Printf("[cursor] 批量结束：成功 %d，失败尝试 %d\n", ok, fail)
}
