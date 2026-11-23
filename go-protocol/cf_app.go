package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// cfRunState Cloudflare 批量任务状态。
var cfRunState struct {
	mu          sync.Mutex
	running     bool
	cancel      context.CancelFunc
	target      int
	succeeded   int
	failed      int
	currentMail string
	updatedAt   string
	lastResult  string
}

// CFProgress Cloudflare 批量任务进度快照。
type CFProgress struct {
	Target      int    `json:"target"`
	Succeeded   int    `json:"succeeded"`
	Failed      int    `json:"failed"`
	CurrentMail string `json:"currentEmail"`
	Running     bool   `json:"running"`
	UpdatedAt   string `json:"updatedAt"`
	LastResult  string `json:"lastResult"`
}

// GetCFProgress 返回 Cloudflare 批量任务进度。
func (a *App) GetCFProgress() CFProgress {
	cfRunState.mu.Lock()
	defer cfRunState.mu.Unlock()
	return CFProgress{
		Target:      cfRunState.target,
		Succeeded:   cfRunState.succeeded,
		Failed:      cfRunState.failed,
		CurrentMail: cfRunState.currentMail,
		Running:     cfRunState.running,
		UpdatedAt:   cfRunState.updatedAt,
		LastResult:  cfRunState.lastResult,
	}
}

// StopCFBinding 停止 Cloudflare 批量任务。
func (a *App) StopCFBinding() {
	cfRunState.mu.Lock()
	defer cfRunState.mu.Unlock()
	if cfRunState.cancel != nil {
		cfRunState.cancel()
		cfRunState.cancel = nil
	}
}

// StartCFBinding 用号池里的 Hotmail 账号批量注册 Cloudflare + 开通 R2，成功 count 个后收工。
func (a *App) StartCFBinding(cfg Config, count int) error {
	return a.startCF(cfg, count, true)
}

// StartCFRegister 只注册 Cloudflare 账号（不开 R2、不绑卡、不付费）。
//
// 卡被 CF 风控时，先把号注册出来囤着：
// 邮箱 + 密码 + accountID 会落盘，等有能用的卡/代理了，
// 再用「补 R2」把这批账号一次性开通 R2、建 bucket、建 S3 凭据、入库面板。
func (a *App) StartCFRegister(cfg Config, count int) error {
	return a.startCF(cfg, count, false)
}

func (a *App) startCF(cfg Config, count int, enableR2 bool) error {
	cfg.applyDefaults()
	if err := SaveConfig(cfg); err != nil {
		return err
	}
	if count <= 0 {
		count = 1
	}
	cfRunState.mu.Lock()
	if cfRunState.running {
		cfRunState.mu.Unlock()
		return fmt.Errorf("Cloudflare 批量已在运行中")
	}
	base := a.ctx
	if base == nil {
		base = context.Background()
	}
	ctx, cancel := context.WithCancel(base)
	cfRunState.cancel = cancel
	cfRunState.running = true
	cfRunState.target = count
	cfRunState.succeeded = 0
	cfRunState.failed = 0
	cfRunState.currentMail = ""
	cfRunState.lastResult = ""
	cfRunState.updatedAt = time.Now().Format("15:04:05")
	cfRunState.mu.Unlock()
	go a.runCFBinding(ctx, cfg, count, enableR2)
	return nil
}

// runCFBinding 循环跑 CF 注册 + R2，直到成功 count 个、号池取空或被停止。
func (a *App) runCFBinding(ctx context.Context, cfg Config, count int, enableR2 bool) {
	ok, fail := 0, 0
	defer func() {
		cfRunState.mu.Lock()
		cfRunState.running = false
		cfRunState.mu.Unlock()
		mode := "CF + R2"
		if !enableR2 {
			mode = "CF 只注册"
		}
		a.emitBatchLog("info", fmt.Sprintf("[cf] %s 已停止：成功 %d/%d，失败尝试 %d", mode, ok, count, fail))
	}()

	var dialer *ProxyDialer
	if cfg.ProxyURL != "" {
		if d, err := NewProxyDialer(cfg.ProxyURL); err == nil {
			d.SetOptionsEx(splitRegions(cfg.ProxyRegionRotate), cfg.ProxySessTime,
				parseProxyStyle(cfg.ProxyStyle), cfg.ProxyState, cfg.StickyEnabled(), cfg.ProxyRotateSession)
			dialer = d
		}
	}
	// CF 也吃数据中心 IP，浏览器走独立代理桥。
	bridgeAddr := ""
	var browserDialer *ProxyDialer
	browserProxy := resolveCFBrowserProxy(cfg)
	if browserProxy != "" {
		bd, berr := NewProxyDialer(browserProxy)
		if berr == nil {
			bd.SetOptionsEx(splitRegions(cfg.ProxyRegionRotate), cfg.ProxySessTime,
				parseProxyStyle(cfg.ProxyStyle), cfg.ProxyState, cfg.StickyEnabled(), cfg.ProxyRotateSession)
			browserDialer = bd
		}
		if berr == nil && bd.Enabled() {
			if bridge, addr, err := StartLocalHTTPBridgeWithDialer(bd); err == nil {
				defer bridge.Close()
				bridgeAddr = addr
			}
		}
	}
	if bridgeAddr == "" {
		a.emitBatchLog("info", "[cf] 浏览器直连（未配置代理）")
	} else {
		a.emitBatchLog("info", "[cf] 浏览器走独立代理出口 "+bridgeAddr)
	}

	store := NewHotmailPoolStore(cfg.HotmailPool)
	mailClient := NewHotmailHTTPClient(30 * time.Second)
	if n := store.ReleaseReserved(PlatformCloudflare); n > 0 {
		a.emitBatchLog("info", fmt.Sprintf("[cf] 已释放 %d 个上次残留的占用邮箱", n))
	}

	// R2 Studio 入库配置（可选）
	studioBase := strings.TrimSpace(os.Getenv("CF_STUDIO_BASE"))
	studioKey := strings.TrimSpace(os.Getenv("CF_STUDIO_KEY"))

	for ok < count {
		if ctx.Err() != nil {
			return
		}
		acc, idx, cerr := store.ClaimFor(PlatformCloudflare)
		if cerr != nil {
			a.emitBatchLog("error", "[cf] 号池取号失败: "+cerr.Error())
			return
		}
		// 每个账号换一个出口 IP
		if dialer != nil {
			dialer.RotateSession()
		}
		a.emitBatchLog("info", "["+acc.Email+"] 开始注册 Cloudflare")
		cfRunState.mu.Lock()
		cfRunState.currentMail = acc.Email
		cfRunState.updatedAt = time.Now().Format("15:04:05")
		cfRunState.mu.Unlock()

		flow := &CloudflareFlow{
			ChromePath:  cfg.ChromePath,
			ProxyBridge: bridgeAddr,
			ProfileRoot: filepath.Join(cfTestDir(cfg), "chrome-profiles"),
			// 每个账号用独立 profile：复用会带上一个账号的登录态，
			// /sign-up 被直接重定向到 dashboard。
			FreshProfile: true,
			SnapshotDir:  filepath.Join(cfTestDir(cfg), "snapshots"),
			EnableR2:     enableR2,
			// 只注册模式下不绑卡：卡被风控后绑卡这一步同样会把账号搞封。
			BindCard: enableR2 && cfg.CFBindCard,
			Card: CFCard{
				Number:   cfg.CFCardNumber,
				Expiry:   cfg.CFCardExpiry,
				CVC:      cfg.CFCardCVC,
				Name:     cfg.CFCardName,
				Address1: cfg.CFCardAddress1,
				City:     cfg.CFCardCity,
				State:    cfg.CFCardState,
				Zip:      cfg.CFCardZip,
			},
			StudioBase:  studioBase,
			StudioKey:   studioKey,
			StudioName:  acc.Email,
			CaptchaWait: 3 * time.Minute,
			SaveNow: func(r *CFResult) {
				saveCFResult(cfg, r)
				a.emitBatchLog("info", "["+acc.Email+"] 已保存账号凭据："+r.Email+" account="+r.AccountID)
			},
			// 邮箱激活：dashboard 上出现 “Verify your email” 横幅时，
			// 去邮箱把激活链接点掉（之前 GUI 路径没接这个回调，所以激活一直没做）。
			VerifyMailLink: func(ctx context.Context, notBefore time.Time) (string, error) {
				return PollHotmailLinkMatch(ctx, mailClient, acc, notBefore, 180*time.Second, "cloudflare",
					[]string{"dash.cloudflare.com/email-verification"})
			},
			OnStep: func(step string) {
				a.emitBatchLog("info", "["+acc.Email+"] "+step)
				cfRunState.mu.Lock()
				cfRunState.currentMail = acc.Email
				cfRunState.updatedAt = time.Now().Format("15:04:05")
				cfRunState.mu.Unlock()
			},
		}
		// Turnstile / 首屏加载失败多半是出口 IP 被风控标记：换一个会话再试，一共 3 次。
		var res *CFResult
		var rerr error
		for attempt := 1; attempt <= 3; attempt++ {
			res, rerr = flow.Execute(ctx, acc.Email, randomPassword(), func(ctx context.Context, notBefore time.Time) (string, error) {
				return PollHotmailCodeFor(ctx, mailClient, acc, notBefore, 3*time.Minute, "cloudflare")
			})
			if rerr == nil {
				break
			}
			retryable := strings.Contains(rerr.Error(), "Turnstile") || strings.Contains(rerr.Error(), "注册页未出现") || strings.Contains(rerr.Error(), "提交注册表单")
			if attempt < 3 && retryable {
				a.emitBatchLog("info", "["+acc.Email+"] "+rerr.Error()+" → 换出口 IP 第 "+strconv.Itoa(attempt)+" 次重试")
				if browserDialer != nil {
					browserDialer.RotateSession()
				}
				time.Sleep(4 * time.Second)
				continue
			}
			break
		}
		if rerr != nil {
			cfRunState.mu.Lock()
			cfRunState.failed++
			fail++
			cfRunState.updatedAt = time.Now().Format("15:04:05")
			cfRunState.mu.Unlock()
			res = &CFResult{Email: acc.Email, Error: rerr.Error(), CreatedAt: time.Now()}
			store.FinalizeFor(PlatformCloudflare, idx, acc.Email, "available", rerr.Error(), "")
			a.emitBatchLog("error", "["+acc.Email+"] "+rerr.Error())
		} else {
			cfRunState.mu.Lock()
			cfRunState.succeeded++
			ok++
			cfRunState.lastResult = fmt.Sprintf("account=%s r2=%v", res.AccountID, res.R2Active)
			cfRunState.updatedAt = time.Now().Format("15:04:05")
			cfRunState.mu.Unlock()
			store.FinalizeFor(PlatformCloudflare, idx, acc.Email, "used", "", acc.RefreshToken)
			store.MarkPlatformUsed(PlatformCloudflare, idx, acc.Email, "cf-"+res.AccountID, "")
			a.emitBatchLog("info", fmt.Sprintf("[cf] 成功 %d/%d：%s -> account %s r2=%v bucket=%s",
				ok, count, acc.Email, res.AccountID, res.R2Active, res.Bucket))
		}
		saveCFResult(cfg, res)
	}
}

// StartCFFill 给「已经注册好、但还没配 R2」的 Cloudflare 账号补齐后置流程：
// 开 R2 → 建 bucket → 建 S3 token → 建用量 token → 写入 R2 面板。
//
// 卡被风控时先用 StartCFRegister 把号注册出来，
// 换到能用的卡之后再调这个把 R2 一次性补上。
func (a *App) StartCFFill(cfg Config) error {
	cfg.applyDefaults()
	if err := SaveConfig(cfg); err != nil {
		return err
	}
	cfRunState.mu.Lock()
	if cfRunState.running {
		cfRunState.mu.Unlock()
		return fmt.Errorf("Cloudflare 批量已在运行中")
	}
	base := a.ctx
	if base == nil {
		base = context.Background()
	}
	ctx, cancel := context.WithCancel(base)
	cfRunState.cancel = cancel
	cfRunState.running = true
	cfRunState.succeeded = 0
	cfRunState.failed = 0
	cfRunState.currentMail = ""
	cfRunState.lastResult = ""
	cfRunState.updatedAt = time.Now().Format("15:04:05")
	cfRunState.mu.Unlock()
	go a.runCFFill(ctx, cfg)
	return nil
}

func (a *App) runCFFill(ctx context.Context, cfg Config) {
	ok, fail := 0, 0
	defer func() {
		cfRunState.mu.Lock()
		cfRunState.running = false
		cfRunState.mu.Unlock()
		a.emitBatchLog("info", fmt.Sprintf("[cf-fill] 已停止：补齐 %d 个，失败 %d 个", ok, fail))
	}()

	dir := filepath.Join(cfTestDir(cfg), "results")
	rows := readCFAccountsCSV(filepath.Join(dir, "cf-accounts.txt"), "----")
	credRows := readCFAccountsCSV(filepath.Join(dir, "cf-s3-credentials.txt"), "----")
	if len(rows) == 0 {
		a.emitBatchLog("error", "[cf-fill] 本地没有已注册的 CF 账号")
		return
	}
	mailClient := NewHotmailHTTPClient(30 * time.Second)

	type todo struct {
		email     string
		password  string
		accountID string
	}
	var list []todo
	for email, line := range rows {
		f := strings.Split(line, "----")
		if len(f) < 3 || f[2] == "" {
			continue
		}
		if cl, ok := credRows[email]; ok {
			cf := strings.Split(cl, "----")
			if len(cf) >= 7 && cf[3] != "" && cf[5] != "" {
				continue
			}
		}
		list = append(list, todo{email: email, password: f[1], accountID: f[2]})
	}
	a.emitBatchLog("info", fmt.Sprintf("[cf-fill] 待补齐 %d 个账号", len(list)))
	cfRunState.mu.Lock()
	cfRunState.target = len(list)
	cfRunState.mu.Unlock()

	for _, it := range list {
		if ctx.Err() != nil {
			return
		}
		cfRunState.mu.Lock()
		cfRunState.currentMail = it.email
		cfRunState.updatedAt = time.Now().Format("15:04:05")
		cfRunState.mu.Unlock()
		res := &CFResult{Email: it.email, Password: it.password, AccountID: it.accountID, CreatedAt: time.Now()}
		var acc *HotmailAccount
		if poolAcc := cfPoolFindAccount(cfg.HotmailPool, it.email); poolAcc != nil {
			acc = poolAcc
		}
		if a.cfResumeR2ForAccount(ctx, cfg, it.email, res, mailClient, acc) {
			ok++
			cfRunState.mu.Lock()
			cfRunState.succeeded++
			cfRunState.lastResult = "bucket=" + res.Bucket
			cfRunState.updatedAt = time.Now().Format("15:04:05")
			cfRunState.mu.Unlock()
			a.emitBatchLog("info", fmt.Sprintf("[cf-fill] 补齐 %d/%d：%s bucket=%s", ok, len(list), it.email, res.Bucket))
		} else {
			fail++
			cfRunState.mu.Lock()
			cfRunState.failed++
			cfRunState.updatedAt = time.Now().Format("15:04:05")
			cfRunState.mu.Unlock()
			a.emitBatchLog("error", fmt.Sprintf("[cf-fill] 失败：%s (%s)", it.email, res.Error))
		}
	}
}

// cfResumeR2ForAccount 是 CLI 侧的实现，这里包一层，方便 GUI 直接复用。
func (a *App) cfResumeR2ForAccount(ctx context.Context, cfg Config, email string, res *CFResult,
	mailClient *http.Client, acc *HotmailAccount) bool {
	return cfResumeR2ForAccount(ctx, cfg, email, res, mailClient, acc)
}
