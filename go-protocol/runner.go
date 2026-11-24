package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type AccountResult struct {
	Attempt      int    `json:"attempt"`
	Email        string `json:"email"`
	ProviderName string `json:"providerName"`
	UserCode     string `json:"userCode"`
	SignInID     string `json:"signInId"`
	OK           bool   `json:"ok"`
	Error        string `json:"error,omitempty"`
	Signin       string `json:"signin,omitempty"`
	CreatedAt    string `json:"createdAt"`
}

type BatchSummary struct {
	Target         int             `json:"target"`
	Succeeded      int             `json:"succeeded"`
	FailedAttempts int             `json:"failedAttempts"`
	CurrentStage   string          `json:"currentStage"`
	CurrentEmail   string          `json:"currentEmail"`
	Running        bool            `json:"running"`
	UpdatedAt      string          `json:"updatedAt"`
	Results        []AccountResult `json:"results"`
}

type ProtocolRunner struct {
	mu         sync.Mutex
	cancel     context.CancelFunc
	running    bool
	attemptSeq int64
	summary    BatchSummary
	onLog      func(level, msg string)
	onState    func(BatchSummary)
	onStep     func(StepEvent)
}

// StepEvent 描述一次注册流程的阶段跃迁，前端据此把日志渲染成"运行流"。
type StepEvent struct {
	Stage   string `json:"stage"`
	Email   string `json:"email"`
	Worker  int    `json:"worker"`
	Attempt int    `json:"attempt"`
	Time    string `json:"time"`
	Seq     int64  `json:"seq"`
}

var bindingCeremonyMu sync.Mutex

func NewProtocolRunner(onLog func(level, msg string), onState func(BatchSummary), onStep func(StepEvent)) *ProtocolRunner {
	return &ProtocolRunner{
		onLog:   onLog,
		onState: onState,
		onStep:  onStep,
	}
}

func (r *ProtocolRunner) IsRunning() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.running
}

func (r *ProtocolRunner) Summary() BatchSummary {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.summary
}

func (r *ProtocolRunner) Stop() {
	r.mu.Lock()
	cancel := r.cancel
	r.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (r *ProtocolRunner) emitLog(level, msg string) {
	if r.onLog != nil {
		r.onLog(level, msg)
	}
}

func (r *ProtocolRunner) emitState() {
	r.mu.Lock()
	r.summary.UpdatedAt = time.Now().Format(time.RFC3339)
	s := r.summary
	r.mu.Unlock()
	if r.onState != nil {
		r.onState(s)
	}
}

func randomAlnum(n int) string {
	const chars = "abcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, n)
	for i := range b {
		num, _ := rand.Int(rand.Reader, big.NewInt(int64(len(chars))))
		b[i] = chars[num.Int64()]
	}
	return string(b)
}

// randomPassword 生成符合强度要求的随机密码：
// 长度 12，强制包含大写字母/小写字母/数字/特殊字符各至少 1 个，且完全随机无固定前后缀。
func randomPassword() string {
	const upper = "ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	const lower = "abcdefghijklmnopqrstuvwxyz"
	const digits = "0123456789"
	const special = "!@#$%^&*-_=+"
	const all = upper + lower + digits + special

	pick := func(s string) byte {
		n, _ := rand.Int(rand.Reader, big.NewInt(int64(len(s))))
		return s[n.Int64()]
	}

	const length = 12
	b := make([]byte, length)
	// 先保证四类字符各占 1 位
	b[0] = pick(upper)
	b[1] = pick(lower)
	b[2] = pick(digits)
	b[3] = pick(special)
	for i := 4; i < length; i++ {
		b[i] = pick(all)
	}
	// 随机打乱，避免固定位置模式
	for i := length - 1; i > 0; i-- {
		j, _ := rand.Int(rand.Reader, big.NewInt(int64(i+1)))
		b[i], b[j.Int64()] = b[j.Int64()], b[i]
	}
	return string(b)
}

func (r *ProtocolRunner) Start(cfg Config) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	r.mu.Lock()
	if r.running {
		r.mu.Unlock()
		return fmt.Errorf("任务已在运行中")
	}
	ctx, cancel := context.WithCancel(context.Background())
	r.cancel = cancel
	r.running = true
	r.summary = BatchSummary{
		Target:       cfg.Count,
		CurrentStage: "初始化纯 Go 协议引擎",
		Running:      true,
		Results:      []AccountResult{},
	}
	r.mu.Unlock()

	summaryPath := filepath.Join(cfg.OutputDir, "summary.json")
	if raw, err := os.ReadFile(summaryPath); err == nil {
		var prev BatchSummary
		if json.Unmarshal(raw, &prev) == nil {
			r.mu.Lock()
			r.summary.Succeeded = prev.Succeeded
			r.summary.FailedAttempts = prev.FailedAttempts
			r.summary.Results = prev.Results
			r.mu.Unlock()
		}
	}
	r.emitState()

	go r.loop(ctx, cfg, summaryPath)
	return nil
}

func (r *ProtocolRunner) saveSummary(path string) {
	r.mu.Lock()
	data, _ := json.MarshalIndent(r.summary, "", "  ")
	r.mu.Unlock()
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	_ = os.WriteFile(path, data, 0o600)
}

func (r *ProtocolRunner) loop(ctx context.Context, cfg Config, summaryPath string) {
	defer func() {
		r.mu.Lock()
		r.running = false
		r.summary.Running = false
		r.summary.CurrentStage = "已停止"
		r.mu.Unlock()
		r.saveSummary(summaryPath)
		r.emitState()
	}()

	workers := cfg.Workers
	if workers < 1 {
		workers = 1
	}
	if workers > 16 {
		workers = 16
	}

	panelDialer, err := NewProxyDialer(cfg.ProxyURL)
	if err != nil {
		r.emitLog("error", "代理配置错误: "+err.Error())
		return
	}
	panel, err := NewPanelClient(cfg.PanelBase, cfg.PanelKey, panelDialer, cfg.ProxyDirectHosts)
	if err != nil {
		r.emitLog("error", "初始化面板客户端失败: "+err.Error())
		return
	}
	if err := panel.Login(ctx); err != nil {
		r.emitLog("error", "面板登录失败: "+err.Error())
		return
	}
	panels := []*PanelClient{panel}
	if strings.TrimSpace(cfg.Panel2Base) != "" && strings.TrimSpace(cfg.Panel2Key) != "" {
		p2, err := NewPanelClient(cfg.Panel2Base, cfg.Panel2Key, panelDialer, cfg.ProxyDirectHosts)
		if err != nil {
			r.emitLog("error", "初始化第二面板失败，退回单面板: "+err.Error())
		} else {
			if err := p2.Login(ctx); err != nil {
				r.emitLog("error", "第二面板登录失败，退回单面板: "+err.Error())
			} else {
				panels = append(panels, p2)
				r.emitLog("info", "第二面板登录成功")
			}
		}
	}
	r.emitLog("info", "面板登录成功")
	r.emitLog("info", fmt.Sprintf("纯 Go 协议并行 %d 路启动（取票模式=%s，面板数=%d）", workers, cfg.TicketMode, len(panels)))

	if cfg.MailMode == "hotmail" {
		if recovered, err := RecoverStaleHotmailReservations(cfg.HotmailPool, 10*time.Minute); err != nil {
			r.emitLog("error", fmt.Sprintf("回收中断任务账号失败: %s", err.Error()))
		} else if recovered > 0 {
			r.emitLog("info", fmt.Sprintf("已回收上次中断遗留的 %d 个 Hotmail 账号", recovered))
		}
	}

	store := NewHotmailPoolStore(cfg.HotmailPool)

	var wg sync.WaitGroup
	for w := 1; w <= workers; w++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			// 每个线程固定绑一个面板（按线程号取模），同面板内仪式串行、跨面板并行
			pick := panels[workerID%len(panels)]
			r.emitLog("info", fmt.Sprintf("[%d] worker \u7ed1\u5b9a\u9762\u677f: %s", workerID, pick.baseURL))
			r.workerLoop(ctx, cfg, workerID, pick, store, summaryPath)
		}(w)
	}
	wg.Wait()
}

func (r *ProtocolRunner) workerLoop(ctx context.Context, cfg Config, workerID int, panel *PanelClient, store *HotmailPoolStore, summaryPath string) {
	dialer, err := NewProxyDialer(cfg.ProxyURL)
	if err != nil {
		r.emitLog("error", fmt.Sprintf("[%d] 代理配置错误: %s", workerID, err.Error()))
		return
	}
	dialer.SetOptionsEx(splitRegions(cfg.ProxyRegionRotate), cfg.ProxySessTime, parseProxyStyle(cfg.ProxyStyle),
		cfg.ProxyState, cfg.StickyEnabled(), cfg.ProxyRotateSession)
	// 微软登录 / Graph 走直连（见 config.applyDefaults 的说明）。
	dialer.SetDirectHosts(cfg.ProxyDirectHosts)
	if len(splitRegions(cfg.ProxyRegionRotate)) > 0 {
		r.emitLog("info", fmt.Sprintf("[%d] 代理区域轮换已启用: %s（风格=%s, sessTime=%d 分钟, sticky=%v）", workerID, cfg.ProxyRegionRotate, cfg.ProxyStyle, cfg.ProxySessTime, cfg.StickyEnabled()))
	}
	// 节点池模式：用订阅里存活的节点替代固定代理，每个节点一个出口 IP。
	var watcher *poolWatcher
	if cfg.ProxyPoolUse {
		pool, err := LoadProxyPool(proxyPoolPath(cfg))
		if err != nil {
			r.emitLog("error", fmt.Sprintf("[%d] 读取节点池失败（%s），回退到固定代理", workerID, err.Error()))
		} else {
			specs := nodesToDialerSpecs(pool.Nodes)
			if len(specs) == 0 {
				r.emitLog("error", fmt.Sprintf("[%d] 节点池里没有存活节点，请先「拉取订阅 + 节点测活」", workerID))
			} else {
				dialer.SetPoolNodes(specs, workerID-1)
				r.emitLog("info", fmt.Sprintf("[%d] 节点池已启用：%d 个存活节点，每次尝试轮换出口 IP", workerID, len(specs)))
			}
		}
		watcher = &poolWatcher{path: proxyPoolPath(cfg)}
	}

	// 每个账号独立一套「代理会话 + 代理桥 + Chrome」。
	//
	// 参考实现（scripts/minimax-fast-batch.mjs）：
	//   createStickyProxyBridge() 给每个账号起一个独立的 sticky 代理桥，
	//   startCdpBrowser() 再用这个桥起一个独立 Chrome。
	// 之前 Go 版是所有账号共用一个 dialer + 一个桥，
	// Akamai cookie 在账号之间互相污染，服务端判 1200063。

	for {
		if ctx.Err() != nil {
			return
		}
		r.mu.Lock()
		done := r.summary.Succeeded >= cfg.Count
		r.mu.Unlock()
		if done {
			return
		}

		attempt := int(atomic.AddInt64(&r.attemptSeq, 1))
		res := r.runOne(ctx, cfg, dialer, panel, store, watcher, workerID, attempt)
		r.mu.Lock()
		if res.OK {
			r.summary.Succeeded++
			r.summary.Results = append(r.summary.Results, res)
		} else {
			r.summary.FailedAttempts++
		}
		r.mu.Unlock()
		r.saveSummary(summaryPath)
		r.emitState()

		select {
		case <-ctx.Done():
			return
		case <-time.After(3 * time.Second):
		}
	}
}

func (r *ProtocolRunner) setStage(stage, email string, worker int) {
	r.mu.Lock()
	r.summary.CurrentStage = stage
	if email != "" {
		r.summary.CurrentEmail = email
	}
	seq := r.attemptSeq
	r.mu.Unlock()
	if r.onStep != nil {
		r.onStep(StepEvent{
			Stage:   stage,
			Email:   email,
			Worker:  worker,
			Attempt: int(seq),
			Time:    time.Now().Format("15:04:05"),
			Seq:     seq,
		})
	}
	r.emitState()
}

// probeExitIP 用协议客户端（走和发码完全相同的通道）查一次出口 IP。
// 只用于排障：对比它和取票浏览器的 IP 是否一致。
// 不一致时 reCAPTCHA / Akamai 会把票据判为无效（1200063）。
func probeExitIP(ctx context.Context, mm *MiniMaxClient) string {
	if mm == nil || mm.http == nil {
		return ""
	}
	probeCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, "https://api.ipify.org?format=json", nil)
	if err != nil {
		return ""
	}
	resp, err := mm.http.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	text := string(raw)
	start := strings.Index(text, `"ip"`)
	if start < 0 {
		return ""
	}
	rest := text[start:]
	colon := strings.Index(rest, ":")
	if colon < 0 {
		return ""
	}
	rest = strings.TrimSpace(rest[colon+1:])
	rest = strings.TrimPrefix(rest, `"`)
	end := strings.Index(rest, `"`)
	if end < 0 {
		return ""
	}
	return strings.TrimSpace(rest[:end])
}

func (r *ProtocolRunner) runOne(ctx context.Context, cfg Config, dialer *ProxyDialer, panel *PanelClient, store *HotmailPoolStore, watcher *poolWatcher, workerID, attempt int) AccountResult {
	res := AccountResult{
		Attempt:   attempt,
		CreatedAt: time.Now().Format(time.RFC3339),
	}
	// 节点池被刷新后热加载（不中断批量）
	if watcher != nil {
		if specs, ok := watcher.refresh(); ok && len(specs) > 0 && dialer != nil {
			dialer.SetPoolNodes(specs, workerID-1)
			r.emitLog("info", fmt.Sprintf("[%d] 节点池已热更新：%d 个存活节点", workerID, len(specs)))
		}
	}
	// 每个账号一套独立出口：独立 dialer（独立 sticky 会话）+ 独立代理桥。
	//
	// 参考实现（scripts/minimax-fast-batch.mjs）：
	//   createStickyProxyBridge(index) 给每个账号起一个独立代理桥，
	//   startCdpBrowser(profileDir, localProxy) 用这个桥起独立 Chrome。
	// 所有账号共用一个 dialer/桥时，Akamai cookie 会互相污染。
	var accountDialer *ProxyDialer = dialer
	var accountBridge *LocalHTTPBridge
	bridgeAddr := ""
	if dialer != nil && dialer.Enabled() {
		if nd, cerr := dialer.CloneNewSession(); cerr == nil {
			accountDialer = nd
		} else {
			r.emitLog("info", fmt.Sprintf("[%d] 克隆独立代理会话失败，沿用共享会话: %v", workerID, cerr))
		}
	}
	if cfg.TicketMode == "cdp" && accountDialer.Enabled() && !cfg.CaptchaDirect {
		var berr error
		accountBridge, bridgeAddr, berr = StartLocalHTTPBridgeWithDialer(accountDialer)
		if berr != nil {
			r.emitLog("error", fmt.Sprintf("[%d] 启动本地代理桥失败: %s", workerID, berr.Error()))
			return AccountResult{Attempt: attempt, CreatedAt: time.Now().Format(time.RFC3339), Error: berr.Error()}
		}
		defer accountBridge.Close()
	}
	r.emitLog("info", fmt.Sprintf("[%d] 出口会话=%s 代理桥=%s", workerID, accountDialer.SessionKey(), bridgeAddr))
	var tp TicketProvider
	if cfg.TicketMode == "external" {
		tp = &ExternalTicketProvider{
			Endpoint: cfg.ExternalTicketURL,
			HTTP:     accountDialer.HTTPClient(60 * time.Second),
		}
	} else {
		tp = &PureGoCDPTicketProvider{
			ChromePath:  cfg.ChromePath,
			ProxyBridge: bridgeAddr,
			SiteKey:     cfg.RecaptchaSiteKey,
			ProfileRoot: filepath.Join(cfg.OutputDir, "chrome-profiles"),
			TimezoneID:  cfg.TimezoneID,
		}
	}

	var hotmailAcc *HotmailAccount
	var poolIdx = -1

	if cfg.MailMode == "hotmail" {
		acc, idx, err := store.Claim()
		if err != nil {
			res.Error = "领取 Hotmail 邮箱失败: " + err.Error()
			r.emitLog("error", fmt.Sprintf("[%d] %s", workerID, res.Error))
			if errors.Is(err, ErrHotmailPoolExhausted) {
				r.Stop()
			}
			return res
		}
		hotmailAcc = acc
		poolIdx = idx
		res.Email = hotmailAcc.Email
	} else {
		res.Email = fmt.Sprintf("%s%s@%s", cfg.MailPrefix, randomAlnum(8), cfg.MailDomain)
	}

	finalizeHotmail := func(status, lastErr string) {
		if cfg.MailMode == "hotmail" {
			refreshToken := ""
			if hotmailAcc != nil {
				refreshToken = hotmailAcc.RefreshToken
			}
			store.Finalize(poolIdx, res.Email, status, lastErr, refreshToken)
		}
	}

	r.setStage("申请设备码", res.Email, workerID)
	// 必须在申请设备码【之前】采集面板已有账号列表：
	// 落库判断靠「和之前相比多出来的账号」。如果等授权完再采集，
	// 面板落地快的账号会提前混进 baseline，于是被当成旧账号，永远等不到。
	beforeUsers, _ := panel.ListMiniMaxUsers(ctx)
	signIn, err := panel.StartPluginSignIn(ctx)
	if err != nil {
		// 面板偶发 502 / 连接被断（面板前面挂了网关，或面板正在重启）。
		// 这类错误重试一次就好了，最多试 3 次，每次都重新登录刷新会话。
		r.emitLog("info", fmt.Sprintf("[%d] 申请设备码失败（%v），重试", workerID, err))
		for retry := 1; retry <= 3 && err != nil; retry++ {
			if ctx.Err() != nil {
				break
			}
			time.Sleep(2 * time.Second)
			_ = panel.Login(ctx)
			signIn, err = panel.StartPluginSignIn(ctx)
			if err == nil {
				r.emitLog("info", fmt.Sprintf("[%d] 申请设备码重试成功（第 %d 次）", workerID, retry))
				break
			}
		}
		if err != nil {
			res.Error = "申请设备码失败: " + err.Error()
			r.emitLog("error", res.Error)
			finalizeHotmail("available", res.Error)
			return res
		}
	}
	res.UserCode = signIn.Code
	res.SignInID = signIn.ID
	// login_redirect 用面板给的 URL 的 path+query 原值，
	// 和参考实现（scripts/minimax-fast-batch.mjs）完全一致。
	// 少了参数（比如 client_id / redirect_uri）会让后续登录跳转失败。
	loginRedirect := "/oauth-authorize?user_code=" + url.QueryEscape(signIn.Code)
	if parsedURL, err := url.Parse(signIn.URL); err == nil && parsedURL != nil {
		if parsedURL.Path != "" {
			loginRedirect = parsedURL.Path
			if parsedURL.RawQuery != "" {
				loginRedirect += "?" + parsedURL.RawQuery
			}
		}
	}

	r.setStage("获取风控票据", res.Email, workerID)
	ticketRes, err := tp.AcquireTicket(ctx, res.Email, signIn.Code, signIn.URL)
	// 票据过短（<800 字节）说明 reCAPTCHA 没真正出票，只是回了个壳，
	// 这种票发码必被拒（1200063）。当成一次失败，换出口重来。
	shortTicket := func() bool {
		return err == nil && ticketRes != nil && len(strings.TrimSpace(ticketRes.Ticket)) < 800
	}
	for retry := 1; retry <= 3 && (err != nil || shortTicket()); retry++ {
		if err == nil && shortTicket() {
			err = fmt.Errorf("票据异常（长度 %d，判定为无效票据）", len(ticketRes.Ticket))
		}
		// 取票据失败多为代理节点不响应（i/o timeout / connection reset），
		// 属于可恢复错误：换出口重试，而不是直接放弃这个邮箱。
		// "did not become ready"（页面没加载出来）、"returned no ticket"
		// 也是出口/节点问题：换出口重试有意义。
		if !isRecoverableNetworkError(err) && !isTicketTransientErr(err) {
			break
		}
		if ctx.Err() != nil {
			break
		}
		r.emitLog("info", fmt.Sprintf("[%s] 取票据失败（%v），换出口重试 %d/3", res.Email, err, retry))
		if dialer != nil {
			// 这个出口连不上 Google，摘掉它，别再轮回到。
			if name := accountDialer.MarkCurrentNodeDead(); name != "" {
				r.emitLog("info", fmt.Sprintf("[%s] 摘除失效节点：%s", res.Email, name))
			}
			accountDialer.RotateSession()
		}
		time.Sleep(2 * time.Second)
		ticketRes, err = tp.AcquireTicket(ctx, res.Email, signIn.Code, signIn.URL)
	}
	if err != nil {
		res.Error = "获取票据失败: " + err.Error()
		r.emitLog("error", res.Error)
		_ = os.WriteFile(filepath.Join(cfg.OutputDir, "last-ticket-error.txt"), []byte(res.Error), 0o600)
		finalizeHotmail("available", res.Error)
		return res
	}
	if shortTicket() {
		res.Error = fmt.Sprintf("票据异常（长度 %d，判定为无效票据）", len(ticketRes.Ticket))
		r.emitLog("error", fmt.Sprintf("[%s] %s", res.Email, res.Error))
		finalizeHotmail("available", res.Error)
		return res
	}

	var mm *MiniMaxClient
	if cfg.CaptchaDirect {
		mm = NewMiniMaxClient(nil, "", cfg.SignatureSalt, cfg.YySuffix)
	} else {
		mm = NewMiniMaxClient(accountDialer, bridgeAddr, cfg.SignatureSalt, cfg.YySuffix)
	}
	mm.SetTimezone(cfg.TimezoneID)
	mm.SetCookies(ticketRes.Cookies)
	// 用出票浏览器那条请求里的 uuid：
	// 同一个 uuid 去 register-device，服务端返回的是同一个 device_id，
	// 于是设备号、参数、UA、出口全都和出票的浏览器是同一台机器。
	if ticketRes.Fingerprint.SampleUUID != "" {
		mm.uuid = ticketRes.Fingerprint.SampleUUID
	} else if ticketRes.UUID != "" {
		mm.uuid = ticketRes.UUID
	}
	// 把出票浏览器的指纹装到协议客户端上：
	// 之后所有协议请求（注册设备 / 发码 / 建密 / 授权）都用这套 UA、
	// Client-Hints、sec-fetch-*、屏幕与硬件参数，
	// 保证"票据"和"请求"看起来来自同一台真实机器。
	mm.ApplyBrowserProfile(ticketRes.Fingerprint)
	// 排障开关：只带协议预热拿到的 cookie，不带浏览器里的 _abck。
	// 用来判断 1200063 到底是「票不行」还是「Akamai cookie 不行」。
	if strings.TrimSpace(os.Getenv("MINIMAX_DROP_BROWSER_COOKIES")) != "" {
		mm.SetCookies(map[string]string{})
		r.emitLog("info", fmt.Sprintf("[%s] 已丢弃浏览器 cookie（排障模式）", res.Email))
	}
	if ticketRes.Fingerprint.UserAgent != "" {
		r.emitLog("info", fmt.Sprintf("[%s] 浏览器指纹: %s", res.Email, ticketRes.Fingerprint.summary()))
	}
	// 需要逐号核对指纹时，打开 MINIMAX_FP_DUMP=1，
	// 每个账号的完整指纹（头 / 参数 / 屏幕 / 硬件）会存到 artifacts/fingerprints/。
	if strings.TrimSpace(os.Getenv("MINIMAX_FP_DUMP")) != "" {
		if raw, merr := json.MarshalIndent(ticketRes.Fingerprint, "", "  "); merr == nil {
			dir := filepath.Join(cfg.OutputDir, "fingerprints")
			_ = os.MkdirAll(dir, 0o755)
			name := strings.NewReplacer("@", "_at_", ":", "_", "/", "_", "\\", "_").Replace(res.Email)
			_ = os.WriteFile(filepath.Join(dir, name+".json"), raw, 0o600)
		}
	}
	if len(ticketRes.Fingerprint.Headers) > 0 {
		r.emitLog("info", fmt.Sprintf("[%s] 复用浏览器请求头: %s", res.Email, formatHeaderSubset(ticketRes.Fingerprint.Headers)))
	}
	cookieNames := make([]string, 0, len(ticketRes.Cookies))
	for name := range ticketRes.Cookies {
		cookieNames = append(cookieNames, name)
	}
	r.emitLog("info", fmt.Sprintf("票据长度=%d cookies=%v uuid=%v", len(ticketRes.Ticket), cookieNames, ticketRes.UUID != ""))
	if ticketRes.ExitIP != "" {
		r.emitLog("info", fmt.Sprintf("[%s] 取票出口 IP=%s", res.Email, ticketRes.ExitIP))
	}
	if ticketRes.Cookies["_abck"] == "" {
		r.emitLog("info", "警告：当前会话缺少 _abck，发码可能被拒")
	}

	r.setStage("注册设备", res.Email, workerID)
	// 始终走 register-device，拿到服务端 deviceIDStr；页面 localStorage 里的硬件信息不能直接当设备 ID。
	registerErr := mm.RegisterDevice(ctx)
	// 网络抖动（EOF / timeout）时请求大概率没送达，原样重试即可。
	for retry := 1; retry <= 3 && registerErr != nil && isRecoverableNetworkError(registerErr); retry++ {
		if ctx.Err() != nil {
			break
		}
		r.emitLog("info", fmt.Sprintf("[%s] 注册设备网络异常（%v），重试 %d/3", res.Email, registerErr, retry))
		time.Sleep(2 * time.Second)
		registerErr = mm.RegisterDevice(ctx)
	}
	if registerErr != nil {
		res.Error = "注册设备失败: " + registerErr.Error()
		r.emitLog("error", res.Error)
		finalizeHotmail("available", res.Error)
		return res
	}

	r.setStage("检查账号状态", res.Email, workerID)
	code, msg, err := mm.CheckAccount(ctx, res.Email, loginRedirect)
	// 同样处理预检阶段的网络抖动。
	for retry := 1; retry <= 3 && err != nil && isRecoverableNetworkError(err); retry++ {
		if ctx.Err() != nil {
			break
		}
		r.emitLog("info", fmt.Sprintf("[%s] 检查账号网络异常（%v），重试 %d/3", res.Email, err, retry))
		time.Sleep(2 * time.Second)
		code, msg, err = mm.CheckAccount(ctx, res.Email, loginRedirect)
	}
	if err != nil {
		res.Error = "检查账号失败: " + err.Error()
		r.emitLog("error", res.Error)
		finalizeHotmail("available", res.Error)
		return res
	}
	if code != 1200056 && code != 0 {
		r.emitLog("info", fmt.Sprintf("账号预检返回 code=%d (%s)，继续尝试发码", code, msg))
	}
	if code == 1200058 || code == 1200059 {
		r.emitLog("info", fmt.Sprintf("[%s] 预检提示该邮箱已有密码/已注册(code=%d)，建密大概率被拒，属号池残留账号", res.Email, code))
	}

	r.setStage("发送邮箱验证码", res.Email, workerID)
	sendStartedAt := time.Now()
	// 发码前记一下协议侧的出口 IP，和取票浏览器 IP 对比。
	// 两者不一致时 reCAPTCHA / Akamai 会判 1200063。
	r.emitLog("info", fmt.Sprintf("[%s] 发码前出口会话=%s", res.Email, accountDialer.SessionKey()))
	probeIP := probeExitIP(ctx, mm)
	if probeIP != "" {
		r.emitLog("info", fmt.Sprintf("[%s] 发码出口 IP=%s（取票 %s）", res.Email, probeIP, ticketRes.ExitIP))
	}
	// 出口 IP 和出票 IP 不一致时，发码一定被判 1200063，
	// 与其白发一次，不如直接换出口重取票据。
	ipMismatch := probeIP != "" && ticketRes.ExitIP != "" && probeIP != ticketRes.ExitIP
	var sendErr error
	if ipMismatch {
		r.emitLog("info", fmt.Sprintf("[%s] 发码出口(%s) 与取票出口(%s) 不一致，先换出口重取票据", res.Email, probeIP, ticketRes.ExitIP))
		sendErr = fmt.Errorf("出口 IP 与取票 IP 不一致")
	} else {
		sendErr = mm.SendCode(ctx, res.Email, ticketRes.Ticket)
	}
	for attempt := 1; attempt <= 3 && sendErr != nil; attempt++ {
		needRetry := ipMismatch || strings.Contains(sendErr.Error(), "1200063")
		// 网络瞬断（EOF / timeout / connection reset）：请求可能已经到达 MiniMax，
		// 只是响应没回来。换出口重发一次即可，不该直接判失败。
		isNetworkErr := isRecoverableNetworkError(sendErr)
		if !needRetry && !isNetworkErr {
			break
		}
		if ipMismatch {
			r.emitLog("info", fmt.Sprintf("[%s] 出口 IP 不一致，换出口重取票据，第 %d/3 次", res.Email, attempt))
		} else if needRetry {
			r.emitLog("info", fmt.Sprintf("[%s] 人机验证被拒(1200063)，换出口重取票据，第 %d/3 次", res.Email, attempt))
		} else {
			r.emitLog("info", fmt.Sprintf("[%s] 发码请求网络异常（%v），换出口重试，第 %d/3 次", res.Email, sendErr, attempt))
		}
		if ctx.Err() != nil {
			break
		}
		// 纯网络抖动（EOF / timeout）：请求大概率没发出去，
		// 票据本身还有效。原样重试一次最快，
		// 不值得为此重建代理桥 + Chrome（那要 60 秒）。
		if isNetworkErr && !needRetry {
			r.emitLog("info", fmt.Sprintf("[%s] 原连接重发一次", res.Email))
			time.Sleep(1500 * time.Millisecond)
			sendErr = mm.SendCode(ctx, res.Email, ticketRes.Ticket)
			if sendErr == nil {
				break
			}
			if !isRecoverableNetworkError(sendErr) {
				break
			}
			// 同一连接重试还是失败，继续走下面的「换出口重建」流程。
		}
		// 1200063 是「票据无效」：换出口后必须重建整条链路
		// （新的 sticky 会话 + 新的代理桥 + 新的 Chrome + 新的协议客户端），
		// 只转一下 session 而沿用旧桥的话，Chrome 和发码请求的出口对不上，
		// 新票据照样被判无效。
		if accountDialer != nil {
			if nd, cerr := accountDialer.CloneNewSession(); cerr == nil {
				accountDialer = nd
			} else {
				accountDialer.RotateSession()
			}
			if accountBridge != nil {
				_ = accountBridge.Close()
				accountBridge = nil
			}
			if cfg.TicketMode == "cdp" && accountDialer.Enabled() && !cfg.CaptchaDirect {
				nb, nbAddr, aerr := StartLocalHTTPBridgeWithDialer(accountDialer)
				if aerr == nil {
					accountBridge = nb
					bridgeAddr = nbAddr
				}
			}
			time.Sleep(1500 * time.Millisecond)
		}
		// 取票器也要换成新桥（新的出口）。
		if cdpTP, ok := tp.(*PureGoCDPTicketProvider); ok {
			cdpTP.ProxyBridge = bridgeAddr
		}
		// 协议客户端也换成新桥：它的 http client 绑定了旧的本地桥地址。
		if mm != nil && accountDialer.Enabled() {
			mm.http = NewMiniMaxClient(accountDialer, bridgeAddr, cfg.SignatureSalt, cfg.YySuffix).http
		}
		ticket2, terr := tp.AcquireTicket(ctx, res.Email, signIn.Code, signIn.URL)
		if terr == nil && ticket2 != nil && strings.TrimSpace(ticket2.Ticket) != "" {
			// 整体替换会话：Akamai cookie（_abck / bm_sz）绑定出口 IP，
			// 换 IP 后必须连旧的一起丢掉，否则新票据 + 旧 cookie 一定被判无效。
			mm.ReplaceSession(ticket2.Cookies, ticket2.UUID)
			// 换浏览器 = 换指纹，必须一起换。
			mm.ApplyBrowserProfile(ticket2.Fingerprint)
			// 再确认一次出口是否一致，不一致就别浪费这张票。
			probeIP = probeExitIP(ctx, mm)
			ipMismatch = probeIP != "" && ticket2.ExitIP != "" && probeIP != ticket2.ExitIP
			if ipMismatch {
				r.emitLog("info", fmt.Sprintf("[%s] 新票据出口(%s) 仍与发码出口(%s) 不一致，继续换", res.Email, ticket2.ExitIP, probeIP))
				sendErr = fmt.Errorf("出口 IP 与取票 IP 不一致")
				continue
			}
			sendErr = mm.SendCode(ctx, res.Email, ticket2.Ticket)
			continue
		}
		// 票据都拿不到，等于这个出口不可用，换个出口再来。
		if terr != nil && isRecoverableNetworkError(terr) && attempt < 3 {
			sendErr = fmt.Errorf("取票据失败: %w", terr)
			continue
		}
		break
	}
	if sendErr != nil {
		res.Error = sendErr.Error()
		r.emitLog("error", fmt.Sprintf("[%s] 发码失败: %s", res.Email, res.Error))
		_ = os.WriteFile(filepath.Join(cfg.OutputDir, "last-send-code-error.txt"), []byte(res.Error), 0o600)
		finalizeHotmail("available", res.Error)
		return res
	}

	r.setStage("轮询邮箱验证码", res.Email, workerID)
	var verifyCode string
	if cfg.MailMode == "hotmail" {
		// 取信直连：微软登录 / Graph 经住宅代理会有约 25% 概率返回明文 HTTP，
		// 直接把整轮取码打挂（server gave HTTP response to HTTPS client）。
		mailHTTP := NewHotmailHTTPClient(35 * time.Second)
		// 轮询窗口给足：前面可能已经因为换出口重试过好几次，
		// 90 秒窗口容易在邮件到达前就超时，然后误报"没收到验证码"。
		verifyCode, err = PollHotmailCode(ctx, mailHTTP, hotmailAcc, sendStartedAt.Add(-120*time.Second), 180*time.Second)
		if err != nil {
			res.Error = err.Error()
			r.emitLog("error", fmt.Sprintf("[%s] Hotmail 取码失败: %s", res.Email, res.Error))
			if strings.Contains(res.Error, "AADSTS70000") || strings.Contains(res.Error, "grant is expired") {
				finalizeHotmail("skipped", res.Error)
			} else {
				finalizeHotmail("available", res.Error)
			}
			return res
		}
	} else {
		verifyCode, err = PollIMAPCode(ctx, cfg.ImapHost, cfg.ImapPort, cfg.ImapUser, cfg.ImapPassword, res.Email, 90*time.Second)
		if err != nil {
			res.Error = err.Error()
			r.emitLog("error", fmt.Sprintf("[%s] IMAP 取码失败: %s", res.Email, res.Error))
			return res
		}
	}

	r.setStage("创建密码并登录", res.Email, workerID)
	if strings.TrimSpace(cfg.FixedPassword) != "" {
		r.emitLog("info", fmt.Sprintf("[%s] 使用固定密码模式（长度 %d）；否则为随机强密码", res.Email, len(cfg.FixedPassword)))
	}
	// 1200058 (Password set but incorrect) 真因排查：
	//  a) 号池残留——邮箱之前已在 MiniMax 注册过并设过密码，建密接口拒绝覆盖 → 该邮箱应判 skipped（不可复用）。
	//  b) 出口 IP 被风控误判 → 换 IP 重试可能恢复。
	//  策略：固定密码模式只换 IP 不换密码；随机模式每轮换新密码 + 新 IP，最多 2 轮。
	//  若预检已是 1200058/1200059（上面有日志），则 1 次失败后直接判残留。
	loginErr := error(nil)
	for attempt := 1; ; attempt++ {
		pwd := randomPassword()
		if fp := strings.TrimSpace(cfg.FixedPassword); fp != "" {
			pwd = fp
		}
		loginErr = mm.CreatePasswordLogin(ctx, res.Email, pwd, verifyCode, loginRedirect)
		if loginErr == nil {
			break
		}
		isPasswordRejected := strings.Contains(loginErr.Error(), "1200058")
		// 网络瞬断（EOF / timeout / connection reset）：请求可能已经到达 MiniMax，
		// 只是响应没回来。这种情况必须原样重试（同一个验证码仍然有效），
		// 不能当成密码被拒或直接放弃账号。
		isNetworkErr := isRecoverableNetworkError(loginErr)
		if !isPasswordRejected && !isNetworkErr {
			break
		}
		if attempt >= (func() int {
			if isPasswordRejected {
				return 2
			}
			return 3
		})() {
			break
		}
		if ctx.Err() != nil {
			break
		}
		if isNetworkErr {
			r.emitLog("info", fmt.Sprintf("[%s] 建密请求网络异常（%v），第 %d 次重试：换出口 IP", res.Email, loginErr, attempt))
		} else {
			r.emitLog("info", fmt.Sprintf("[%s] 1200058(密码被拒)，第 %d 次重试：换出口 IP（固定密码模式不换密码）", res.Email, attempt))
		}
		if accountDialer != nil && accountDialer.Enabled() {
			accountDialer.RotateSession()
			mm.http = NewMiniMaxClient(accountDialer, bridgeAddr, cfg.SignatureSalt, cfg.YySuffix).http
		}
		time.Sleep(2 * time.Second)
	}
	if loginErr != nil {
		// 1000021 / biz code=2013 "user_code not found or expired"：
		// 面板签发的 user_code 有 TTL，而我们的流程里取票（60s）+ 收信（60s+）
		// 经常把它拖过期。这种情况不是邮箱坏了，只是码失效了——
		// 向面板换一枚新码，用新码重新走「建密」。
		if isUserCodeExpiredErr(loginErr) {
			r.emitLog("info", fmt.Sprintf("[%s] user_code 已过期，向面板换新码重试", res.Email))
			for retry := 1; retry <= 2 && loginErr != nil; retry++ {
				if ctx.Err() != nil {
					break
				}
				newSignIn, serr := panel.StartPluginSignIn(ctx)
				if serr != nil {
					r.emitLog("info", fmt.Sprintf("[%s] 换新码失败: %s", res.Email, serr.Error()))
					loginErr = serr
					break
				}
				newRedirect := "/oauth-authorize?user_code=" + url.QueryEscape(newSignIn.Code)
				if parsedURL, perr := url.Parse(newSignIn.URL); perr == nil && parsedURL != nil && parsedURL.Path != "" {
					newRedirect = parsedURL.Path
					if parsedURL.RawQuery != "" {
						newRedirect += "?" + parsedURL.RawQuery
					}
				}
				// 新码要配新票据：票据和 user_code 是绑定的，
				// 用旧码的票据去配合新码建密一定失败。
				newTicket, terr := tp.AcquireTicket(ctx, res.Email, newSignIn.Code, newSignIn.URL)
				if terr != nil {
					r.emitLog("info", fmt.Sprintf("[%s] 换码后取票失败: %s", res.Email, terr.Error()))
					loginErr = terr
					break
				}
				mm.ReplaceSession(newTicket.Cookies, newTicket.UUID)
				// 新票据配新浏览器 = 新指纹，一起换。
				mm.ApplyBrowserProfile(newTicket.Fingerprint)
				// 验证码已用过一次，重新发一封再取。
				if sendErr2 := mm.SendCode(ctx, res.Email, newTicket.Ticket); sendErr2 != nil {
					r.emitLog("info", fmt.Sprintf("[%s] 换码后重发验证码失败: %s", res.Email, sendErr2.Error()))
					loginErr = sendErr2
					break
				}
				mailHTTP := NewHotmailHTTPClient(35 * time.Second)
				newCode, perr := PollHotmailCode(ctx, mailHTTP, hotmailAcc, time.Now().Add(-90*time.Second), 120*time.Second)
				if perr != nil {
					r.emitLog("info", fmt.Sprintf("[%s] 换码后取验证码失败: %s", res.Email, perr.Error()))
					loginErr = perr
					break
				}
				pwd := randomPassword()
				if fp := strings.TrimSpace(cfg.FixedPassword); fp != "" {
					pwd = fp
				}
				loginErr = mm.CreatePasswordLogin(ctx, res.Email, pwd, newCode, newRedirect)
				if loginErr == nil {
					// 换码成功：后续授权和落库都要用这枚新码。
					signIn = newSignIn
					loginRedirect = newRedirect
					ticketRes = newTicket
					verifyCode = newCode
					res.UserCode = newSignIn.Code
					res.SignInID = newSignIn.ID
					r.emitLog("info", fmt.Sprintf("[%s] 换新码后建密成功", res.Email))
				} else {
					r.emitLog("info", fmt.Sprintf("[%s] 换新码后建密仍失败: %s", res.Email, loginErr.Error()))
				}
			}
		}
	}
	if loginErr != nil {
		if strings.Contains(loginErr.Error(), "1200058") {
			// 1200058 = the mailbox already has a MiniMax password (residual account), downgrade to loginType=21 code-only login to recover
			r.emitLog("info", fmt.Sprintf("[%s] 1200058 -> residual-account recovery: using code-only login (loginType=21)", res.Email))
			codeErr := mm.CodeOnlyLogin(ctx, res.Email, verifyCode, loginRedirect)
			if codeErr != nil && strings.Contains(codeErr.Error(), "1200059") {
				r.emitLog("info", fmt.Sprintf("[%s] verification code expired, re-sending code then retry 21", res.Email))
				if sendErr2 := mm.SendCode(ctx, res.Email, ticketRes.Ticket); sendErr2 == nil {
					mailHTTP := NewHotmailHTTPClient(35 * time.Second)
					if newCode, perr := PollHotmailCode(ctx, mailHTTP, hotmailAcc, time.Now().Add(-90*time.Second), 90*time.Second); perr == nil {
						codeErr = mm.CodeOnlyLogin(ctx, res.Email, newCode, loginRedirect)
					} else {
						codeErr = perr
					}
				} else {
					codeErr = fmt.Errorf("re-send verification code failed: %w", sendErr2)
				}
			}
			if codeErr == nil {
				loginErr = nil
				r.emitLog("info", fmt.Sprintf("[%s] residual-account recovery successful (code-only login)", res.Email))
			} else {
				res.Error = fmt.Sprintf("create-password 1200058 and code-only login fallback failed: %s", codeErr.Error())
				r.emitLog("error", fmt.Sprintf("[%s] %s", res.Email, res.Error))
				finalizeHotmail("skipped", res.Error)
				return res
			}
		}
		if loginErr != nil {
			res.Error = loginErr.Error()
			r.emitLog("error", fmt.Sprintf("[%s] %s", res.Email, res.Error))
			finalizeHotmail("available", res.Error)
			return res
		}
	}

	r.setStage("设备授权审批", res.Email, workerID)
	panel.CeremonyLock()
	if err := mm.AuthorizeDevice(ctx, signIn.Code); err != nil {
		panel.CeremonyUnlock()
		res.Error = err.Error()
		r.emitLog("error", fmt.Sprintf("[%d] [%s] 授权失败: %s", workerID, res.Email, res.Error))
		finalizeHotmail("available", res.Error)
		return res
	}
	r.emitLog("info", fmt.Sprintf("[%d] [%s] 授权成功，等待面板落库", workerID, res.Email))

	r.setStage("等待面板绑定完成", res.Email, workerID)
	// 多路并行时面板落库排队会更久，等待窗口放宽到 180s（锁内串行）
	pollResp, providersUser, err := panel.WaitForBinding(ctx, signIn.ID, beforeUsers, 180*time.Second)
	if err != nil {
		// 面板落库超时：多数情况是面板这一侧的 signin 记录没落地（面板排队/限流），
		// 账号本身在 MiniMax 侧已经授权成功。这里不直接放弃——
		// 重新走一次「申请设备码 → 授权 → 等落库」，最多 2 次。
		r.emitLog("info", fmt.Sprintf("[%d] [%s] 面板落库超时，重签一轮（第 %d/2 次）", workerID, res.Email, 1))
		for retry := 1; retry <= 2 && err != nil; retry++ {
			if ctx.Err() != nil {
				break
			}
			newSignIn, serr := panel.StartPluginSignIn(ctx)
			if serr != nil {
				r.emitLog("info", fmt.Sprintf("[%d] [%s] 重新申请设备码失败: %s", workerID, res.Email, serr.Error()))
				err = serr
				continue
			}
			res.UserCode = newSignIn.Code
			res.SignInID = newSignIn.ID
			if aerr := mm.AuthorizeDevice(ctx, newSignIn.Code); aerr != nil {
				r.emitLog("info", fmt.Sprintf("[%d] [%s] 重新授权失败: %s", workerID, res.Email, aerr.Error()))
				err = aerr
				continue
			}
			beforeUsers, _ = panel.ListMiniMaxUsers(ctx)
			pollResp, providersUser, err = panel.WaitForBinding(ctx, newSignIn.ID, beforeUsers, 120*time.Second)
			if err == nil {
				r.emitLog("info", fmt.Sprintf("[%d] [%s] 重签后落库成功", workerID, res.Email))
				break
			}
			r.emitLog("info", fmt.Sprintf("[%d] [%s] 重签后仍未落库（第 %d/2 次）: %s", workerID, res.Email, retry, err.Error()))
		}
	}
	panel.CeremonyUnlock()
	if err != nil {
		res.Error = err.Error()
		r.emitLog("error", fmt.Sprintf("[%d] [%s] 面板绑定失败: %s", workerID, res.Email, res.Error))
		finalizeHotmail("available", res.Error)
		return res
	}
	res.OK = true
	if pollResp != nil && pollResp.User != "" {
		res.ProviderName = pollResp.User
	} else {
		res.ProviderName = providersUser
	}
	finalizeHotmail("used", "")
	r.emitLog("info", fmt.Sprintf("注册并绑定成功: %s -> %s", res.Email, res.ProviderName))
	r.dumpSession(cfg, res.Email, mm.CookieSnapshot())
	r.dailySignin(ctx, cfg, mm, &res, workerID)
	return res
}

func (r *ProtocolRunner) dumpSession(cfg Config, email string, cookies map[string]string) {
	dir := filepath.Join(cfg.OutputDir, "sessions")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return
	}
	safe := strings.NewReplacer("@", "_at_", ":", "_", "/", "_", "\\", "_").Replace(email)
	data, err := json.MarshalIndent(map[string]any{
		"email":     email,
		"cookies":   cookies,
		"createdAt": time.Now().Format(time.RFC3339),
	}, "", "  ")
	if err != nil {
		return
	}
	_ = os.WriteFile(filepath.Join(dir, safe+".json"), data, 0o600)
}

// dailySignin 在注册成功后，用自己的 OAuth 设备码换 access token 并完成每日签到。
func (r *ProtocolRunner) dailySignin(ctx context.Context, cfg Config, mm *MiniMaxClient, res *AccountResult, workerID int) {
	if !cfg.SigninAfterRegister {
		return
	}
	r.setStage("每日签到领取积分", res.Email, workerID)
	signCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()

	flow, err := mm.StartOwnDeviceFlow(signCtx)
	if err != nil {
		r.emitLog("error", fmt.Sprintf("[%s] 签到设备码申请失败: %s", res.Email, err.Error()))
		res.Signin = "device_error"
		return
	}
	if err := mm.AuthorizeDevice(signCtx, flow.UserCode); err != nil {
		r.emitLog("error", fmt.Sprintf("[%s] 签到授权失败: %s", res.Email, err.Error()))
		res.Signin = "authorize_error"
		return
	}
	access, refresh, err := mm.ExchangeDeviceToken(signCtx, flow)
	if err != nil {
		r.emitLog("error", fmt.Sprintf("[%s] 签到令牌交换失败: %s", res.Email, err.Error()))
		res.Signin = "token_error"
		return
	}
	userID := mm.MCodeUserID(signCtx, access)
	result, err := mm.CheckinWithToken(signCtx, access, userID)
	// 签到接口偶发 EOF/timeout：账号已经注册成功，
	// 只是这一次签到请求没拿到响应。原样重试即可，不该把它记成失败。
	for retry := 1; retry <= 3 && err != nil && isRecoverableNetworkError(err); retry++ {
		if signCtx.Err() != nil {
			break
		}
		r.emitLog("info", fmt.Sprintf("[%s] 签到请求网络异常（%v），重试 %d/3", res.Email, err, retry))
		time.Sleep(2 * time.Second)
		result, err = mm.CheckinWithToken(signCtx, access, userID)
	}
	if err != nil {
		r.emitLog("error", fmt.Sprintf("[%s] 签到失败: %s", res.Email, err.Error()))
		res.Signin = "checkin_error"
		r.saveCheckinCredential(cfg, res.Email, userID, access, refresh, 0, "error")
		return
	}
	if result.Points > 0 {
		res.Signin = fmt.Sprintf("+%d", result.Points)
	} else if result.Claimed {
		res.Signin = "claimed"
	} else {
		res.Signin = "already"
	}
	r.emitLog("info", fmt.Sprintf("[%s] 签到完成: 今天已领取=%v 积分=%d（%s）", res.Email, result.Claimed, result.Points, result.RawClaim))
	r.saveCheckinCredential(cfg, res.Email, userID, access, refresh, result.Points, res.Signin)
}

// saveCheckinCredential 保存 token，便于后续批量补签（无需再次收验证码）。
func (r *ProtocolRunner) saveCheckinCredential(cfg Config, email, userID, access, refresh string, points int, status string) {
	dir := filepath.Join(cfg.OutputDir, "checkin")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return
	}
	safe := strings.NewReplacer("@", "_at_", ":", "_", "/", "_", "\\", "_").Replace(email)
	data, err := json.MarshalIndent(map[string]any{
		"email":        email,
		"userID":       userID,
		"accessToken":  access,
		"refreshToken": refresh,
		"points":       points,
		"status":       status,
		"updatedAt":    time.Now().Format(time.RFC3339),
	}, "", "  ")
	if err != nil {
		return
	}
	_ = os.WriteFile(filepath.Join(dir, safe+".json"), data, 0o600)
}

func trimForLog(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 200 {
		return s[:200] + "..."
	}
	return s
}
