package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/gorilla/websocket"
)

// Cloudflare（纯注册 + R2 开通）流程，与 Cursor/MiniMax 并列的第三个平台：
//  1) Chrome CDP 打开 dash.cloudflare.com/sign-up（走住宅代理出口）
//  2) 填 姓名/邮箱/密码 + 同意条款 -> 提交（Turnstile 人机验证自动点）
//  3) Hotmail Graph 号池取验证码（kind=cloudflare）填入 OTP
//  4) 入驻向导自动点 Skip/Continue 直到拿到 accountID
//  5) 开通 R2（/{accountID}/r2 点 Activate R2，API 验证）
//  6) 建 bucket + R2 S3 API token（页面 cookie 直接调 /api/v4）
//  7) 可选绑卡（尽力而为）；可选 R2 Studio 入库
//  8) 凭据落盘 {OutputDir}/cloudflare/results/，不提交 magpie

const cfDashboardHost = "dash.cloudflare.com"

// CFCard 是绑卡用的一次性配置。
type CFCard struct {
	Number   string `json:"number"`
	Expiry   string `json:"expiry"` // MM/YY
	CVC      string `json:"cvc"`
	Name     string `json:"name"`
	Address1 string `json:"address1"`
	City     string `json:"city"`
	State    string `json:"state"`
	Zip      string `json:"zip"`
}

// CFResult 一次 Cloudflare 注册 + R2 开通的结果。
type CFResult struct {
	Email         string `json:"email"`
	Password      string `json:"password"`
	AccountID     string `json:"accountId"`
	Registered    bool   `json:"registered"`
	EmailVerified bool   `json:"emailVerified"`
	// EmailCodeVerified 表示 6 位邮箱验证码已通过（注册流程里的那一步）。
	EmailCodeVerified bool `json:"emailCodeVerified"`
	// ActivationDone 表示“验证你的邮箱”激活链接已被打开并点过激活。
	ActivationDone bool `json:"activationDone"`
	// ActivationState: not_needed / done / failed / unknown
	ActivationState string    `json:"activationState"`
	Bucket          string    `json:"bucket,omitempty"`
	ApiToken        string    `json:"apiToken,omitempty"`
	AccessKeyID     string    `json:"accessKeyId,omitempty"`
	SecretAccessKey string    `json:"secretAccessKey,omitempty"`
	PublicBaseURL   string    `json:"publicBaseUrl,omitempty"`
	R2Active        bool      `json:"r2Active"`
	CardBound       bool      `json:"cardBound"`
	StudioImported  bool      `json:"studioImported"`
	OK              bool      `json:"ok"`
	Error           string    `json:"error,omitempty"`
	CreatedAt       time.Time `json:"createdAt"`
}

// CloudflareFlow 一次注册的完整上下文。
type CloudflareFlow struct {
	ChromePath  string
	ProxyBridge string
	ProfileRoot string
	// FreshProfile 每次注册用独立 profile 目录，不复用热 profile。
	// 复用会导致上一个账号的登录态残留，/sign-up 被直接重定向到 dashboard。
	FreshProfile bool
	BucketPrefix string
	EnableR2     bool
	BindCard     bool
	Card         CFCard
	// S3TokenName 是建 R2 API token 时用的名字，留空默认 auto-s3。
	S3TokenName string
	StudioBase  string
	StudioKey   string
	StudioName  string
	OnStep      func(string)
	// SaveNow 一旦拿到账号就立刻把凭据落盘，避免后面 R2/绑卡失败把成果弄丢。
	SaveNow     func(*CFResult)
	CaptchaWait time.Duration
	// VerifyMailLink 用来取“验证邮箱”的链接（CF 激活邮件）。返回空串表示不启用。
	VerifyMailLink func(ctx context.Context, notBefore time.Time) (string, error)
	// RefillForm 人机验证卡死时用来刷新页面并重新填写表单。
	RefillForm func(ctx context.Context) bool
	// SnapshotDir 失败时保留页面现场（HTML+截图）的目录，空=不存。
	SnapshotDir string
	// Hold 调试保持模式：流程结束时先进入交互控制台，
	// 浏览器不关、也不清站点缓存，方便对着现场一步步分析。
	Hold bool
}

func (f *CloudflareFlow) cfStep(format string, args ...any) {
	if f.OnStep != nil {
		f.OnStep(fmt.Sprintf(format, args...))
	}
}

// saveNow 把当前结果立刻落盘（注册成功但 R2 还没做完时也要留住账号密码）。
func (f *CloudflareFlow) saveNow(res *CFResult) {
	if f.SaveNow != nil {
		f.SaveNow(res)
	}
}

// cfClearSiteData 清掉 Cloudflare 域下的登录态与站点存储（cookie/localStorage 等）。
//
// 注意：这里只用 Storage.clearDataForOrigin 按 origin 清，绝不能用
// Network.clearBrowserCookies 全局清 —— 那会把 challenges.cloudflare.com 上的
// cf_clearance（Turnstile 的人机验证信任分）一起删掉，导致下一个账号又要重新做人机验证。
//
// 调用时机：整个流程（注册 → 邮箱激活 → R2 → 绑卡 → Studio 入库）全部做完后才调一次。
func (f *CloudflareFlow) cfClearSiteData(ctx context.Context, b *cursorBrowser) {
	if b == nil {
		return
	}
	// 先把页面挪开，避免 service worker 继续接管请求
	_, _ = b.sendWait(ctx, "Page.navigate", map[string]any{"url": "about:blank"})
	for _, origin := range []string{"https://" + cfDashboardHost, "https://www.cloudflare.com"} {
		if _, sErr := b.browserSend(ctx, "Storage.clearDataForOrigin", map[string]any{
			"origin":       origin,
			"storageTypes": "cookies,local_storage,session_storage,indexeddb,cache_storage,service_workers",
		}, ""); sErr != nil {
			f.cfStep("清理站点存储失败(%s): %v", origin, sErr)
		}
	}
	// 注销 service worker：CF 的登录态有一部分挂在 sw.js 上
	if _, sErr := b.browserSend(ctx, "ServiceWorker.unregisterAll", map[string]any{}, ""); sErr != nil {
		// 老版本 Chrome 没有这个命令，忽略
		_ = sErr
	}
}

// cfInjectHelper 注入 CF 页面助手脚本（带重试）。
func (f *CloudflareFlow) cfInjectHelper(ctx context.Context, b *cursorBrowser) error {
	// CF 的注册页很重（Turnstile + 大量脚本），偶尔渲染进程会卡住不响应 CDP，
	// 这里重试几次，并且每次重新导航一次把页面“唤醒”。
	var lastErr error
	for attempt := 1; attempt <= 3; attempt++ {
		if _, err := b.evalJS(ctx, cfPageHelperJS, false); err == nil {
			return nil
		} else {
			lastErr = err
		}
		f.cfStep("注入页面脚本失败（第 %d 次）：%v", attempt, lastErr)
		// 页面级 CDP 连接在跨站跳转（CF 会把 www/dash 分到不同渲染进程）后
		// 有时会失效，这里重连一次再试。
		if b.cfReconnect(ctx) {
			f.cfStep("CDP 连接已重连")
		}
		time.Sleep(4 * time.Second)
		_, _ = b.sendWait(ctx, "Page.navigate", map[string]any{"url": "https://" + cfDashboardHost + "/sign-up"})
		time.Sleep(5 * time.Second)
	}
	return fmt.Errorf("注入 CF 页面脚本失败: %w", lastErr)
}

// cfReconnect 重连页面级 CDP（渲染进程被换掉时旧连接会失效）。
func (b *cursorBrowser) cfReconnect(ctx context.Context) bool {
	if b.port <= 0 {
		return false
	}
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/json/list", b.port))
	if err != nil {
		return false
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	var targets []struct {
		Type                 string `json:"type"`
		URL                  string `json:"url"`
		WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
	}
	if json.Unmarshal(raw, &targets) != nil {
		return false
	}
	wsURL := ""
	for _, t := range targets {
		if t.Type == "page" && strings.Contains(t.URL, "cloudflare.com") && t.WebSocketDebuggerURL != "" {
			wsURL = t.WebSocketDebuggerURL
			break
		}
	}
	if wsURL == "" {
		for _, t := range targets {
			if t.Type == "page" && t.WebSocketDebuggerURL != "" {
				wsURL = t.WebSocketDebuggerURL
				break
			}
		}
	}
	if wsURL == "" {
		return false
	}
	conn, _, err := websocket.DefaultDialer.DialContext(ctx, wsURL, nil)
	if err != nil {
		return false
	}
	if b.conn != nil {
		_ = b.conn.Close()
	}
	b.conn = conn
	b.msgID = 0
	return true
}

// cfAccountNeedsActivation 去 R2 页面看一眼：账号没激活邮箱时，
// CF 会用 “Verify your account” 整页挡住 R2（开通不了 R2、建不了 bucket）。
func (f *CloudflareFlow) cfAccountNeedsActivation(ctx context.Context, b *cursorBrowser, accountID string) bool {
	if accountID == "" {
		return false
	}
	_, _ = b.evalJS(ctx, fmt.Sprintf("window.location.href = \"https://%s/%s/r2\"", cfDashboardHost, accountID), false)
	// R2 页面是异步渲染的，刚跳过去那一瞬间正文还是空的，
	// 这里轮询到“出现验证挡板”或者“出现 R2 界面”为止再下结论。
	gated := false
	sawR2 := false
	gateCount := 0
	for i := 0; i < 20; i++ {
		time.Sleep(2 * time.Second)
		v, err := b.evalJS(ctx, `(function(){
		  // 只看主内容区（左侧导航里永远有 “R2 Object Storage”，用全文会误判）
		  var root = document.querySelector('main') || document.querySelector('[role="main"]') || document.body;
		  var body = (root && (root.innerText || root.textContent)) || '';
		  // 1) 先判挡板：邮箱没激活时，CF 用整页 “Verify your account” 把 R2 挡住
		  if (/verify your account|verify your email|verify email address|confirm your email|we sent an email to|resend verification|验证您的账户|验证邮箱/i.test(body)) { return 'gate'; }
		  // 2) 再判 R2 界面本体：页面上的开通按钮最可靠
		  var btns = Array.prototype.slice.call(document.querySelectorAll('button, a[role="button"], [role="button"]'))
		      .map(function(e){ return (e.innerText || e.textContent || '').trim().toLowerCase(); });
		  for (var i = 0; i < btns.length; i++) {
		    if (btns[i] && (btns[i].indexOf('add r2 subscription') >= 0 || btns[i].indexOf('activate r2') >= 0
		        || btns[i].indexOf('create bucket') >= 0 || btns[i].indexOf('get started with r2') >= 0)) { return 'r2'; }
		  }
		  // 3) 标题区兜底
		  var hs = Array.prototype.slice.call(document.querySelectorAll('h1,h2'))
		      .map(function(e){ return (e.innerText || '').trim(); }).join(' | ');
		  if (/get started with r2|includes free monthly usage|r2 buckets|activate r2|add r2 subscription|object storage/i.test(hs)) { return 'r2'; }
		  return '';
		})()`, false)
		if err != nil {
			continue
		}
		switch s, _ := v.(string); s {
		case "gate":
			// 连续两次都看到挡板才算真的被挡（页面刚跳过去时可能还没渲染完）
			gateCount++
			if gateCount >= 2 {
				gated = true
				return true
			}
		case "r2":
			gateCount = 0
			sawR2 = true
		}
	}
	if sawR2 && !gated {
		return false
	}
	// 既没看到挡板也没看到 R2 界面：按“可能还没激活”处理，宁可多等一次邮件
	return true
}

// cfEnsureEmailActivated 确保邮箱已激活。
//
// CF 的激活邮件（[Action required] Verify your email address）一般在注册后
// 1~2 分钟才到，所以这里要去邮箱等；拿到链接后打开（GET 就会自动激活）。
// 没激活的话，R2 页面会被 “Verify your account” 整页挡住。
func (f *CloudflareFlow) cfEnsureEmailActivated(ctx context.Context, b *cursorBrowser, res *CFResult) {
	if f.VerifyMailLink == nil {
		return
	}
	if res.ActivationState == "done" {
		return
	}
	if !f.cfAccountNeedsActivation(ctx, b, res.AccountID) {
		res.ActivationState = "not_needed"
		f.cfStep("账号邮箱已激活")
		return
	}
	f.cfStep("账号还没激活，等邮箱里的激活邮件…")
	link, lErr := f.VerifyMailLink(ctx, time.Now().Add(-10*time.Minute))
	if lErr != nil || link == "" {
		res.ActivationState = "failed"
		f.cfStep("未取到激活邮件，R2 可能开不了：%v", lErr)
		f.saveNow(res)
		return
	}
	f.cfStep("打开激活链接完成邮箱激活")
	if f.cfOpenVerifyLink(ctx, b, link) {
		// 激活状态在服务端生效要一会儿，等一下再复核
		time.Sleep(8 * time.Second)
		// 复核一下：R2 页面的验证挡板消失才算真的激活了
		if f.cfAccountNeedsActivation(ctx, b, res.AccountID) {
			res.ActivationState = "failed"
			f.cfStep("激活链接点过了，但 R2 页面仍被挡着，邮箱可能没真正激活")
		} else {
			res.ActivationDone = true
			res.ActivationState = "done"
			f.cfStep("邮箱激活完成")
		}
	} else {
		res.ActivationState = "failed"
		f.cfStep("激活链接打开失败，可稍后手动点邮件里的链接")
	}
	// 激活状态变了，凭据结果立刻再存一份
	f.saveNow(res)
}

// cfOpenVerifyLink 打开邮箱激活链接并等它通过（最多重开 3 次）。
//
// 激活链接会触发 CF 的 “Performing security verification” 拦截页，
// 有时自动过、有时要人点；过不去就换个标签重新打开一次。
func (f *CloudflareFlow) cfOpenVerifyLink(ctx context.Context, b *cursorBrowser, link string) bool {
	for round := 1; round <= 3; round++ {
		if f.cfOpenVerifyLinkOnce(ctx, b, link, 60*time.Second) {
			return true
		}
		f.cfStep("激活页没通过，换个标签重试（第 %d 轮）", round)
		time.Sleep(3 * time.Second)
	}
	return false
}

// cfOpenVerifyLinkOnce 在新标签打开激活链接并等待验证完成。
func (f *CloudflareFlow) cfOpenVerifyLinkOnce(ctx context.Context, b *cursorBrowser, link string, wait time.Duration) bool {
	res, err := b.browserSend(ctx, "Target.createTarget", map[string]any{"url": link}, "")
	if err != nil {
		return false
	}
	result, _ := res["result"].(map[string]any)
	tid, _ := result["targetId"].(string)
	if tid == "" {
		return false
	}
	ares, err := b.browserSend(ctx, "Target.attachToTarget", map[string]any{"targetId": tid, "flatten": true}, "")
	if err != nil {
		return false
	}
	aresult, _ := ares["result"].(map[string]any)
	sid, _ := aresult["sessionId"].(string)
	if sid == "" {
		return false
	}
	// 激活链接本身会触发 CF 的 “Just a moment…” 人机校验，
	// 得等它过（同一个浏览器、同一出口，通常能自动过），过完邮箱才真的被激活。
	deadline := time.Now().Add(wait)
	lastState := ""
	lastSnippet := ""
	lastPath := ""
	activated := false
	for time.Now().Before(deadline) {
		time.Sleep(2 * time.Second)
		out, e := b.browserSend(ctx, "Runtime.evaluate", map[string]any{
			"expression": `(function(){
		  var raw = (document.body && (document.body.innerText || '')) || '';
		  var body = raw.toLowerCase();
		  var snippet = raw.replace(/\s+/g,' ').slice(0,200);
		  var path = (location.pathname || '') + (location.search || '');
		  var acct = /dash\.cloudflare\.com\/[0-9a-f]{32}/.test(location.href || '');
		  var done = /email (address )?(has been |is )?verified|your email (address )?is verified|activated successfully|activation complete|已验证|验证成功|激活成功/.test(body);
		  var challenge = /just a moment|enable javascript and cookies|performing security verification|security verification|verify you are human|checking your browser|正在验证|请验证您是真人/.test(body);
  var bs = document.querySelectorAll('button, a[role=button], input[type=submit]');
  var btns = [];
  for (var i=0;i<bs.length;i++){
    var t = (bs[i].innerText || bs[i].value || '').trim().toLowerCase();
    if (t && t.length < 40) { btns.push(t); }
    if (t && !/^resend/.test(t) &&
        (t === 'verify' || t === 'confirm' || t === 'activate' || t === '验证' || t === '确认' ||
         /^(verify|confirm|activate)\b/.test(t))){
      bs[i].click(); return {clicked:true, done:false, challenge:challenge, wx:-1, wy:-1, btns:btns.slice(0,6), snippet:snippet, path:path, acct:acct};
    }
  }
	  // 人机校验组件位置，等下用 OS 鼠标真实点一下
	  var wx = -1, wy = -1, best = null;
	  var els = document.querySelectorAll('iframe[src*="challenges.cloudflare.com"], iframe[src*="challenge-platform"], iframe[src*="cdn-cgi"], iframe[title*="challenge"], iframe[title*="Widget"]');
	  for (var k=0;k<els.length;k++){
	    var r = els[k].getBoundingClientRect();
	    if (r.width > 40 && r.height > 15 && (!best || r.width*r.height > best.w*best.h)) {
	      best = {x: Math.round(r.x+28), y: Math.round(r.y+r.height/2), w:r.width, h:r.height};
	    }
	  }
	  if (best) { wx = best.x; wy = best.y; }
	  if (wx < 0) { wx = Math.round((window.innerWidth||800)/2); wy = Math.round((window.innerHeight||600)/2); }
	  return {clicked:false, done:done, challenge:challenge, wx:wx, wy:wy, btns:btns.slice(0,6), snippet:snippet, path:path, acct:acct};
})()`,
			"returnByValue": true,
		}, sid)
		if e == nil {
			if r, ok := out["result"].(map[string]any); ok {
				if inner, ok := r["result"].(map[string]any); ok {
					if v, ok := inner["value"].(map[string]any); ok {
						clicked, _ := v["clicked"].(bool)
						done, _ := v["done"].(bool)
						challenge, _ := v["challenge"].(bool)
						wx, _ := v["wx"].(float64)
						wy, _ := v["wy"].(float64)
						btnTxt, _ := v["btns"].([]any)
						snippet, _ := v["snippet"].(string)
						path, _ := v["path"].(string)
						acct, _ := v["acct"].(bool)
						state := "验证页已加载"
						if challenge {
							state = "人机校验中"
						}
						if state != lastState {
							lastState = state
							f.cfStep("激活页：%s", state)
						}
						if len(btnTxt) > 0 {
							f.cfStep("激活页按钮：%v", btnTxt)
						}
						if snippet != "" && snippet != lastSnippet {
							lastSnippet = snippet
							f.cfStep("激活页正文：%s", snippet)
						}
						if clicked {
							time.Sleep(3 * time.Second)
							continue
						}
						if done {
							// 已经激活成功，不用再等
							activated = true
							break
						}
						// 激活链接点完会直接跳到账号 dashboard，这也是激活成功的标志
						if acct {
							f.cfStep("激活页已跳到账号 dashboard，邮箱激活成功")
							activated = true
							break
						}
						if path != "" && path != lastPath {
							lastPath = path
							f.cfStep("激活页路径：%s", path)
						}
						// 人机校验卡住：用 OS 鼠标点组件（isTrusted=true）
						if challenge && wx > 0 && wy > 0 && b.cmd != nil && b.cmd.Process != nil {
							// 拦截页的勾选框在组件框左侧，盲点容易点空，
							// 这里按“左中 / 正中 / 中上”三个点轮流试。
							hit := false
							for _, off := range [][2]float64{{-110, 0}, {0, 0}, {0, -90}, {-110, -30}} {
								if did, _ := chromeOSClick(b.cmd.Process.Pid, wx+off[0], wy+off[1]); did {
									hit = true
									break
								}
							}
							if hit {
								f.cfStep("激活页人机校验：OS 点击组件")
								time.Sleep(3 * time.Second)
							}
						}
					}
					if v, ok := inner["value"].(bool); ok && v {
						time.Sleep(3 * time.Second)
					}
				}
			}
		}
	}
	time.Sleep(2 * time.Second)
	// 关闭这个标签
	_, _ = b.browserSend(ctx, "Target.closeTarget", map[string]any{"targetId": tid}, "")
	return activated
}

var cfAccountIDPattern = regexp.MustCompile(`dash\.cloudflare\.com/([0-9a-f]{32})`)

func extractCFAccountID(urlStr string) string {
	if m := cfAccountIDPattern.FindStringSubmatch(urlStr); m != nil {
		return m[1]
	}
	return ""
}

func cfWaitFor(ctx context.Context, b *cursorBrowser, timeout time.Duration, what string, probe func() (bool, error)) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		ok, err := probe()
		if err != nil {
			return err
		}
		if ok {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	return fmt.Errorf("等待 %s 超时", what)
}

func (b *cursorBrowser) cfState(ctx context.Context) (map[string]any, error) {
	v, err := b.evalJS(ctx, "window.__cfState ? window.__cfState() : null", false)
	if err != nil {
		return nil, err
	}
	m, ok := v.(map[string]any)
	if !ok {
		if _, ierr := b.evalJS(ctx, cfPageHelperJS, false); ierr == nil {
			return nil, fmt.Errorf("页面脚本已重新注入，稍后重试")
		}
		return nil, fmt.Errorf("页面状态读取失败")
	}
	return m, nil
}

// cfClickChallenge 点 Turnstile 勾选框。先读 widget 的文字状态：
// “正在验证”时不再点（反而会被重置）；“请验证”就绪时才点复选框（widget 盘左中）。
// 返回：(clicked bool, state string) state 之一 ready/verifying/absent/label
func (b *cursorBrowser) cfClickChallenge(ctx context.Context) (bool, string) {
	return b.cfClickChallengeEx(ctx, false)
}

// cfClickChallengeEx 点 Turnstile 勾选框。force=true 时即使 widget 还停在
// "Checking your Browser…"（验证中）也照点一次——实测这种卡死状态点一下反而能放行。
func (b *cursorBrowser) cfClickChallengeEx(ctx context.Context, force bool) (bool, string) {
	v, err := b.evalJS(ctx, `(function(){
	  var body = (document.body.innerText || '');
	  var verifying = /正在验证|Verifying you are human/i.test(body);
	  var wantVerify = /请验证您是真人|Verify you are human/i.test(body);
	  var label = null;
	  var cands = document.body.querySelectorAll('span,div,label,p');
	  for (var i=0;i<cands.length;i++){
	    var t=(cands[i].textContent||'').trim();
	    if (t && t.length<40 && /let us know you are human/i.test(t)) { label=cands[i]; break; }
	  }
	  if (!label) {
	    for (var j=0;j<cands.length;j++){
	      var t2=(cands[j].textContent||'').trim();
	      if (t2 && t2.length<40 && /请验证您是真人|正在验证/i.test(t2)) { label=cands[j]; break; }
	    }
	  }
	  var box = label;
	  while (box && box.parentElement && box.parentElement !== document.body) {
	    var rr = box.getBoundingClientRect();
	    if (rr.height >= 30) { break; }
	    box = box.parentElement;
	  }
	  // 先把 widget 滚到屏幕中间再释读坐标（页面已被刷到底部时 widget 可能已在视口外，错在邩邩位置的点击全是白点）
	  if (box) {
	    try { box.scrollIntoView({ block: 'center', inline: 'center' }); } catch (e) {}
	  }
	  var br = box ? box.getBoundingClientRect() : null;
	  return {
	    verifying: verifying,
	    wantVerify: wantVerify,
	    hasBox: !!(br && br.width > 60 && br.height >= 30),
	    bx: br ? br.x : 0, by: br ? br.y : 0, bh: br ? br.height : 0
	  };
	})()`, false)
	if err != nil {
		return false, "none"
	}
	m, ok := v.(map[string]any)
	if !ok {
		return false, "absent"
	}
	// 父页读不到 iframe 内的挑战状态，要 attach 进 iframe 读正文。
	// Turnstile 通过时内容会变成 "Success!"（token 存在 React state，DOM 里没有隐藏 input）。
	switch b.cfChallengeState(ctx) {
	case "success":
		return false, "success"
	case "verifying":
		if !force {
			return false, "verifying"
		}
	}
	state := "absent"
	if m["hasBox"] == true {
		state = "ready"
	} else if m["wantVerify"] == true {
		state = "label"
	}
	if state == "absent" {
		return false, state
	}
	var x, y float64
	if m["hasBox"] == true {
		x = m["bx"].(float64) + 30
		y = m["by"].(float64) + m["bh"].(float64)/2
	} else {
		x = m["bx"].(float64) + 24
		y = m["by"].(float64) + m["bh"].(float64) + 40
	}
	// 首选：UI Automation 取“Verify you are human”复选框的屏幕矩形，
	// 再用 OS 真实鼠标点它的中心——事件走 OS 管线（isTrusted=true），
	// Turnstile 无法与真人区分；也绕开了坐标换算的误差。
	if b.cmd != nil && b.cmd.Process != nil {
		// 先把 Chrome 窗口提到前台，否则鼠标事件会落到别的窗口上，勾选框收不到
		chromeFocusWindow(b.cmd.Process.Pid)
		if rx, ry, rw, rh, ok := cfUIAChallengeRect(b.cmd.Process.Pid); ok {
			// widget 容器内：勾选框在左侧 ~28px、垂直居中
			cx := rx + 28
			cy := ry + rh/2
			_ = os.WriteFile(filepath.Join(os.TempDir(), "cf-osclick-debug.json"),
				[]byte(fmt.Sprintf(`{"uiaRect":[%v,%v,%v,%v],"click":[%.1f,%.1f]}`, rx, ry, rw, rh, cx, cy)), 0o644)
			if did, _ := chromeOSClickScreen(cx, cy); did {
				return true, "os-uia"
			}
		}
	}
	// 备选：UIA Invoke/Toggle 直接操作复选框。
	if did, why := cfUIAClickChallenge(b.cmd.Process.Pid); did {
		return true, why
	}
	if b.cmd != nil && b.cmd.Process != nil {
		ox, oy := 0.0, 0.0
		if v, e := b.evalJS(ctx, "(window.outerWidth - document.documentElement.clientWidth) + ';' + (window.outerHeight - document.documentElement.clientHeight)", false); e == nil {
			if str, ok := v.(string); ok {
				parts := strings.Split(str, ";")
				if len(parts) == 2 {
					ox, _ = strconv.ParseFloat(parts[0], 64)
					oy, _ = strconv.ParseFloat(parts[1], 64)
				}
			}
		}
		oy -= float64(chromeTitleBarH(b.cmd.Process.Pid))
		_ = os.WriteFile(filepath.Join(os.TempDir(), "cf-osclick-debug.json"),
			[]byte(fmt.Sprintf(`{"bx":%v,"by":%v,"bh":%v,"state":%q,"clientX":%.1f,"clientY":%.1f}`,
				m["bx"], m["by"], m["bh"], state, x+ox, y+oy)), 0o644)
		if did, _ := chromeOSClick(b.cmd.Process.Pid, x+ox, y+oy); did {
			return true, "os"
		}
	}
	// fallback：attach 到 Turnstile 的 iframe（challenges.cloudflare.com）会话，在 iframe 内部点复选框。
	if sess := b.attachFrameTarget(ctx, "challenges.cloudflare.com"); sess != "" {
		// 先在 iframe 里精确定位勾选框的位置（服务器上没有系统级鼠标可用，
		// 只能靠 CDP 在 iframe 内部点，坐标必须准）。
		if b.iframeClickCheckbox(ctx, sess) {
			return true, "iframe"
		}
		b.iframeClick(ctx, sess, 28, 33)
		return true, "iframe-blind"
	}
	sx, sy := x-180.0, y-90.0
	for step := 0; step < 8; step++ {
		t := float64(step) / 7.0
		ease := t * t * (3 - 2*t)
		jx := float64((step*37)%7) - 3.0
		jy := float64((step*53)%5) - 2.0
		px := (1-ease)*(1-ease)*sx + 2*(1-ease)*ease*(sx+(x-sx)*ease*0.5) + ease*ease*ease*(x+jx)
		py := (1-ease)*(1-ease)*sy + 2*(1-ease)*ease*(sy+(y-sy)*ease*0.5) + ease*ease*ease*(y+jy)
		_, _ = b.sendWait(ctx, "Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": px, "y": py, "button": "none", "clickCount": 0})
		time.Sleep(time.Duration(24+((step*13)%18)) * time.Millisecond)
	}
	_, _ = b.sendWait(ctx, "Input.dispatchMouseEvent", map[string]any{"type": "mousePressed", "x": x, "y": y, "button": "left", "buttons": 1, "clickCount": 1})
	time.Sleep(110 * time.Millisecond)
	_, _ = b.sendWait(ctx, "Input.dispatchMouseEvent", map[string]any{"type": "mouseReleased", "x": x, "y": y, "button": "left", "buttons": 0, "clickCount": 1})
	return true, state
}

// cfPageHelperJS \u6ce8\u5165 Cloudflare \u6ce8\u518c/\u5165\u5c45\u9875\u7684\u72b6\u6001\u4e0e\u586b\u503c\u5de5\u5177\u3002
const cfPageHelperJS = `
(function () {
  function setNativeValue(el, value) {
    var proto = (el.tagName === 'TEXTAREA') ? HTMLTextAreaElement.prototype : HTMLInputElement.prototype;
    var desc = Object.getOwnPropertyDescriptor(proto, 'value');
    if (desc && desc.set) { desc.set.call(el, value); }
    else { el.value = value; }
    el.dispatchEvent(new Event('input', { bubbles: true }));
    el.dispatchEvent(new Event('change', { bubbles: true }));
  }
  function visible(el) {
    if (!el) { return false; }
    if (el.disabled) { return false; }
    var r = el.getBoundingClientRect();
    if (r.width <= 0 && r.height <= 0) { return false; }
    var st = window.getComputedStyle(el);
    return st.visibility !== 'hidden' && st.display !== 'none';
  }
  // 记录页面上的 fetch / XHR，用来确认「开通 R2」「绑卡」这类操作实际打的是哪个接口。
  window.__cfNet = window.__cfNet || [];
  try {
    if (!window.__cfNetHooked) {
      window.__cfNetHooked = true;
      var origFetch = window.fetch;
      window.fetch = function (input, init) {
        try {
          var u = (typeof input === 'string') ? input : (input && input.url);
          if (u) { window.__cfNet.push('FETCH ' + ((init && init.method) || 'GET') + ' ' + u); }
        } catch (e) {}
        return origFetch.apply(this, arguments);
      };
      var origOpen = XMLHttpRequest.prototype.open;
      XMLHttpRequest.prototype.open = function (method, url) {
        try { window.__cfNet.push('XHR ' + method + ' ' + url); } catch (e) {}
        return origOpen.apply(this, arguments);
      };
    }
  } catch (e) {}
  window.__cfNetDump = function () {
    return (window.__cfNet || []).slice(-40).join('\n');
  };
  window.__cfSet = function (kind, value) {
    var el = null;
    if (kind === 'email') {
      el = document.querySelector('input[type="email"], input[name="email"], input[autocomplete="email"]');
    } else if (kind === 'password') {
      el = document.querySelector('input[type="password"], input[name="password"], input[autocomplete="new-password"]');
    } else if (kind === 'name') {
      var cands = Array.prototype.slice.call(document.querySelectorAll('input[type="text"], input[name="name"], input[autocomplete="name"]'));
      for (var i = 0; i < cands.length; i++) {
        if (visible(cands[i]) && cands[i].type !== 'email' && !/otp|code|digit/i.test(cands[i].name + cands[i].id)) { el = cands[i]; break; }
      }
    }
    if (!el || !visible(el)) { return false; }
    el.focus();
    setNativeValue(el, value);
    return true;
  };
  window.__cfCheckTerms = function () {
    var boxes = document.querySelectorAll('input[type="checkbox"]');
    var n = 0;
    for (var i = 0; i < boxes.length; i++) {
      var cb = boxes[i];
      if (!visible(cb)) { continue; }
      if (!cb.checked) { cb.click(); n++; }
    }
    return n > 0;
  };
  window.__cfClick = function (words) {
    var all = Array.prototype.slice.call(document.querySelectorAll('button, a[role="button"], [role="button"], input[type="submit"]'));
    for (var w = 0; w < words.length; w++) {
      var word = words[w].toLowerCase();
      for (var i = 0; i < all.length; i++) {
        var el = all[i];
        if (!visible(el)) { continue; }
        var t = (el.innerText || el.value || el.textContent || '').trim().toLowerCase();
        if (t && t.indexOf(word) >= 0) { el.click(); return t; }
      }
    }
    return '';
  };
  window.__cfFillCode = function (value) {
    var digits = String(value).replace(/[^0-9]/g, '');
    var single = document.querySelector('input[name="code"], input[autocomplete="one-time-code"]');
    if (!single) {
      var nums = Array.prototype.slice.call(document.querySelectorAll('input[inputmode="numeric"], input[maxlength="6"]'));
      for (var k = 0; k < nums.length; k++) { if (visible(nums[k])) { single = nums[k]; break; } }
    }
    if (single && visible(single)) {
      single.focus();
      setNativeValue(single, digits);
      return 'single';
    }
    var boxes = Array.prototype.slice.call(document.querySelectorAll('input[type="text"], input:not([type])'))
      .filter(function (i) { return visible(i) && i.maxlength == 1; });
    for (var i = 0; i < boxes.length && i < digits.length; i++) {
      boxes[i].focus();
      setNativeValue(boxes[i], digits[i]);
    }
    if (boxes.length > 0) { return 'boxes'; }
    return 'none';
  };
  window.__cfFocus = function (kind) {
    var el;
    if (kind === 'email') { el = document.querySelector('input[type="email"], input[name="email"], input[autocomplete="email"]'); }
    else { el = document.querySelector('input[type="password"], input[autocomplete="new-password"]'); }
    if (!el) { return null; }
    try { el.scrollIntoView({ block: 'center' }); } catch (e) {}
    el.focus();
    var r = el.getBoundingClientRect();
    if (r.width <= 0 || r.height <= 0) { return null; }
    return { x: r.x + Math.min(r.width/2, 200), y: r.y + r.height/2 };
  };
  window.__cfTermsPos = function () {
    var boxes = document.querySelectorAll('input[type="checkbox"]');
    for (var i = 0; i < boxes.length; i++) {
      var b = boxes[i]; var r = b.getBoundingClientRect();
      if (r.width > 0 && r.height > 0 && !b.checked) {
        try { b.scrollIntoView({ block: 'center' }); } catch (e) {}
        var r2 = b.getBoundingClientRect();
        return { x: r2.x + r2.width/2, y: r2.y + r2.height/2 };
      }
    }
    return null;
  };
  window.__cfBtnPos = function (word) {
    var bs = document.querySelectorAll('button');
    for (var i = 0; i < bs.length; i++) {
      var t = (bs[i].innerText || '').trim().toLowerCase();
      if (!t) { continue; }
      if (t === word || t.indexOf(word) === 0) {
        var r = bs[i].getBoundingClientRect();
        if (r.width > 0 && r.height > 0) {
          try { bs[i].scrollIntoView({ block: 'center' }); } catch (e) {}
          var r2 = bs[i].getBoundingClientRect();
          return { x: r2.x + r2.width/2, y: r2.y + r2.height/2 };
        }
      }
    }
    return null;
  };
  window.__cfNeedActivation = function () {
    var t = (document.body && (document.body.innerText || document.body.textContent)) || '';
    if (/verify your email|verify email address|confirm your email|resend verification|验证您的邮箱|验证邮箱|重新发送验证/i.test(t)) { return true; }
    var bs = document.querySelectorAll('button, a[role=button], a[href*="verify"]');
    for (var i=0;i<bs.length;i++){
      var x = (bs[i].innerText || bs[i].textContent || '').trim();
      if (x && x.length < 40 && /^(verify|resend|activate)( .*)?(email|address)?$/i.test(x)) { return true; }
    }
    return false;
  };
  window.__cfState = function () {
    var email = document.querySelector('input[type="email"], input[name="email"], input[autocomplete="email"]');
    var pwd = document.querySelector('input[type="password"], input[autocomplete="new-password"]');
    var codeIn = document.querySelector('input[name="code"], input[autocomplete="one-time-code"]');
    var otpBoxes = Array.prototype.slice.call(document.querySelectorAll('input[type="text"], input:not([type])'))
      .filter(function (i) { return visible(i) && i.maxlength == 1; });
    var btns = Array.prototype.slice.call(document.querySelectorAll('button'))
      .filter(visible)
      .map(function (b) { return (b.innerText || '').trim(); })
      .filter(function (t) { return t.length > 0; })
      .slice(0, 24);
    var body = (document.body && document.body.innerText) || '';
    var m = location.href.match(/dash\.cloudflare\.com\/([0-9a-f]{32})/);
    return {
      url: location.href,
      host: location.hostname,
      accountID: (m ? m[1] : ''),
      hasEmail: !!email && visible(email),
      hasPassword: !!pwd && visible(pwd),
      hasCode: (!!codeIn && visible(codeIn)) || otpBoxes.length > 0,
      turnstile: !!document.querySelector('.cf-turnstile, iframe[src*="challenges.cloudflare.com"]') || /Let us know you are human|Verify you are human/i.test(body),
      cfBlocked: /unable to sign up at this time|too many attempts|try again later/i.test(body),
      cfSuccess: false,
      buttons: btns,
      text: body.slice(0, 1500)
    };
  };
})();
`

// cfFetch \u5728\u9875\u9762\u4e0a\u4e0b\u6587\u91cc fetch\uff08\u590d\u7528 dashboard \u4f1a\u8bdd cookie \u4e0e cf_clearance\uff09\u3002
//
// \u91cd\u8981\uff1a\u8def\u5f84\u8981\u7528\u76f8\u5bf9\u8def\u5f84\uff0c\u4e0d\u8981\u62fc\u6210 https://dash.cloudflare.com/...\u3002
// \u5b9e\u6d4b\uff08CF \u8fb9\u7f18 WAF\uff09\uff1aGET \u7edd\u5bf9\u5730\u5740\u6b63\u5e38\uff0c\u4f46 POST \u7edd\u5bf9\u5730\u5740\u4f1a\u88ab\u62e6\u4e0b\u6765
// \u8fd4\u56de 403 + "Attention Required!" \u62e6\u622a\u9875\uff1b\u540c\u4e00\u4e2a\u8bf7\u6c42\u6539\u6210\u76f8\u5bf9\u8def\u5f84\u5c31\u662f 200\u3002
// \u6240\u4ee5\u8fd9\u91cc\u5148\u7528\u76f8\u5bf9\u8def\u5f84\uff0c\u786e\u5b9e\u88ab\u62e6\u4e86\u518d\u56de\u9000\u5230\u7edd\u5bf9\u5730\u5740\u3002
func (b *cursorBrowser) cfFetch(ctx context.Context, method, path string, bodyObj any) (int, map[string]any, error) {
	bodyJS := "null"
	hasBody := bodyObj != nil
	if bodyObj != nil {
		raw, _ := json.Marshal(bodyObj)
		bodyJS = string(raw)
	}
	mk := func(target string) string {
		// body 必须是 JSON 字符串：直接塞对象字面量的话
		// fetch 会把它序列化成 "[object Object]"，服务端就报
		// "The JSON you provided was not well formed"。
		//
		// 另外 hasBody 必须用布尔量判断：早前写的是
		// if (null !== 'null')，而 JS 里 null !== 'null' 恒为真，
		// 于是连 GET 都带上了 body="null"，CF API 直接拒掉，
		// 表现为「R2 明明开通了却探测不到」。
		return fmt.Sprintf("(async () => { var opts = { method: %q, headers: { 'Content-Type': 'application/json', 'X-Auth-Version': '4' } }; if (%v) { opts.body = JSON.stringify(%s); } try { var r = await fetch(%q, opts); var txt = await r.text(); var parsed = null; try { parsed = JSON.parse(txt); } catch (e) {} return { status: r.status, body: parsed !== null ? parsed : txt }; } catch (e) { return { status: -1, body: String(e) }; } })()",
			method, hasBody, bodyJS, target)
	}
	expr := mk(path)
	v, err := b.evalJS(ctx, expr, true)
	if err != nil {
		return -1, nil, err
	}
	m, ok := v.(map[string]any)
	if !ok {
		return -1, nil, fmt.Errorf("\u9875\u9762 fetch \u65e0\u7ed3\u679c")
	}
	st, _ := m["status"].(float64)
	parsed, _ := m["body"].(map[string]any)
	if parsed == nil {
		if s, ok := m["body"].(string); ok {
			_ = json.Unmarshal([]byte(s), &parsed)
		}
	}
	// 相对路径被边缘拦了（403）→ 换绝对地址再试一次。
	if int(st) == 403 && !strings.HasPrefix(path, "http") {
		if v2, err2 := b.evalJS(ctx, mk("https://dash.cloudflare.com"+path), true); err2 == nil {
			if m2, ok := v2.(map[string]any); ok {
				st2, _ := m2["status"].(float64)
				if int(st2) != 403 {
					st = st2
					parsed = nil
					if p, ok := m2["body"].(map[string]any); ok {
						parsed = p
					} else if s, ok := m2["body"].(string); ok {
						_ = json.Unmarshal([]byte(s), &parsed)
					}
				}
			}
		}
	}
	return int(st), parsed, nil
}

// cfRealClick \u5728 (x,y) \u53d1\u4e00\u5957\u201c\u771f\u5b9e\u611f\u201d\u9f20\u6807\u4e8b\u4ef6\uff1a\u4e09\u6bb5\u5f2f\u7ebf\u62e6\u62e6 + \u968f\u673a\u538b\u6301\u65f6\u957f\uff0c\u907f\u514d\u8f68\u8ff9\u88ab Turnstile \u884c\u4e3a\u5206\u6790\u8bc6\u522b\u3002
func (b *cursorBrowser) cfRealClick(ctx context.Context, x, y float64) {
	sx, sy := x-180.0, y-90.0
	for step := 0; step < 10; step++ {
		t := float64(step) / 9.0
		ease := t * t * (3 - 2*t)
		jx := float64((step*37)%7) - 3.0
		jy := float64((step*53)%5) - 2.0
		px := (1-ease)*(1-ease)*sx + 2*(1-ease)*ease*(sx+(x-sx)*ease*0.5) + ease*ease*ease*(x+jx)
		py := (1-ease)*(1-ease)*sy + 2*(1-ease)*ease*(sy+(y-sy)*ease*0.5) + ease*ease*ease*(y+jy)
		_, _ = b.sendWait(ctx, "Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": px, "y": py, "button": "none", "clickCount": 0})
		time.Sleep(time.Duration(20+((step*13)%18)) * time.Millisecond)
	}
	_, _ = b.sendWait(ctx, "Input.dispatchMouseEvent", map[string]any{"type": "mousePressed", "x": x, "y": y, "button": "left", "buttons": 1, "clickCount": 1})
	time.Sleep(time.Duration(90+int(x)%70) * time.Millisecond)
	_, _ = b.sendWait(ctx, "Input.dispatchMouseEvent", map[string]any{"type": "mouseReleased", "x": x, "y": y, "button": "left", "buttons": 0, "clickCount": 1})
}

// cfTypeText \u9010\u5b57\u7528\u771f\u5b9e\u952e\u76d8\u4e8b\u4ef6\u6253\u5b57\uff0c\u95f4\u9694\u968f\u673a\uff0c\u6bd4 JS \u5199 value \u66f4\u50cf\u771f\u4eba\u3002
func (b *cursorBrowser) cfTypeText(ctx context.Context, text string) {
	for _, r := range text {
		key, code, vk := cfKeyInfo(r)
		_, _ = b.sendWait(ctx, "Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": key, "code": code, "text": key, "windowsVirtualKeyCode": vk, "nativeVirtualKeyCode": vk})
		_, _ = b.sendWait(ctx, "Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": key, "code": code, "windowsVirtualKeyCode": vk, "nativeVirtualKeyCode": vk})
		time.Sleep(time.Duration(40+(int(r)*7)%95) * time.Millisecond)
	}
}

// cfKeyInfo \u5b57\u7b26 \u2192 (\u952e\u540d, \u4ee3\u7801, \u865a\u62df\u952e)\u3002
func cfKeyInfo(r rune) (string, string, int) {
	switch {
	case r >= 'a' && r <= 'z':
		return string(r), "Key" + strings.ToUpper(string(r)), 65 + int(r-'a')
	case r >= '0' && r <= '9':
		s := string(r)
		return s, "Digit" + s, 48 + int(r-'0')
	}
	switch r {
	case '.':
		return ".", "Period", 190
	case ',':
		return ",", "Comma", 188
	case '/':
		return "/", "Slash", 191
	case '-':
		return "-", "Minus", 189
	case '=':
		return "=", "Equal", 187
	case '[':
		return "[", "BracketLeft", 219
	case ']':
		return "]", "BracketRight", 221
	case ';':
		return ";", "Semicolon", 186
	case ':':
		return ":", "Semicolon", 186
	case '\\':
		return "\\\\", "Backslash", 220
	case '!':
		return "!", "Digit1", 49
	case '@':
		return "@", "Digit2", 50
	case '#':
		return "#", "Digit3", 51
	case '$':
		return "$", "Digit4", 52
	case '%':
		return "%", "Digit5", 53
	case '&':
		return "&", "Digit7", 55
	case '(':
		return "(", "BracketLeft", 219
	case ')':
		return ")", "BracketRight", 221
	case '*':
		return "*", "Digit8", 56
	case '+':
		return "+", "Equal", 187
	case '?':
		return "?", "Slash", 191
	case '~':
		return "~", "Backquote", 192
	case '_':
		return "_", "Minus", 189
	case '^':
		return "^", "Digit6", 54
	case '{':
		return "{", "BracketLeft", 219
	case '}':
		return "}", "BracketRight", 221
	case '|':
		return "|", "Backslash", 220
	case '"':
		return "\"", "Quote", 222
	}
	return string(r), "Key" + strings.ToUpper(string(r)), int(r)
}

// cfSubmitSignup 点 “Sign up”：优先真实鼠标点按钮位置（事件走 OS 管线），回退 JS 关键字点击。
func (f *CloudflareFlow) cfSubmitSignup(ctx context.Context, b *cursorBrowser) bool {
	if pos, e := b.evalJS(ctx,
		"window.__cfBtnPos('sign up') || window.__cfBtnPos('create account') || window.__cfBtnPos('get started')", false); e == nil {
		if m, ok := pos.(map[string]any); ok {
			if x, _ := m["x"].(float64); x > 2 {
				b.cfRealClick(ctx, x, m["y"].(float64))
				return true
			}
		}
	}
	return b.cfClickWords(ctx, cfSubmitWords) != ""
}

// cfClickCheckboxOnly 按 UI Automation 取到的矩形点一次 Turnstile 勾选框。
// 不做任何状态判断——调用方已经用 UIA 确认过"复选框还在"。
func (b *cursorBrowser) cfClickCheckboxOnly(ctx context.Context) (bool, string) {
	if b.cmd == nil || b.cmd.Process == nil {
		return false, "no-browser"
	}
	// 先用 UI Automation 的动作模式点：浏览器内部生成事件，isTrusted=true，
	// 不受窗口遮挡影响，也不用算屏幕坐标。
	if did, why := cfUIAClickChallenge(b.cmd.Process.Pid); did {
		return true, why
	}
	// 窗口不在前台时鼠标事件会落到别的窗口上，先提到前台
	restore := chromeForceTop(b.cmd.Process.Pid)
	defer restore()
	if rx, ry, _, rh, ok := cfUIAChallengeRect(b.cmd.Process.Pid); ok {
		cx := rx + 28
		cy := ry + rh/2
		if did, _ := chromeOSClickScreen(cx, cy); did {
			return true, "os-uia"
		}
	}
	return false, "no-rect"
}

// cfClickTurnstileWidget 按 DOM 里的组件位置做 OS 级真实点击。
//
// 用途：CF 有时候不给复选框，只挂一个一直转圈的 “Verifying…” 组件，
// 这时 UIA 读不到 “Verify you are human”，点不到任何东西，只能干等到超时。
// 这里用 iframe 的客户区坐标算出屏幕位置，再用系统鼠标点一下（isTrusted=true），
// 实测能把卡住的组件点成可交互状态。
func (b *cursorBrowser) cfClickTurnstileWidget(ctx context.Context) (bool, string) {
	if b.cmd == nil || b.cmd.Process == nil {
		return false, "no-browser"
	}
	v, err := b.evalJS(ctx, `(function(){
	  var els = document.querySelectorAll('iframe[src*="challenges.cloudflare.com"], iframe[title*="challenge"], .cf-turnstile');
	  var best = null;
	  for (var i=0;i<els.length;i++){
	    var r = els[i].getBoundingClientRect();
	    if (r.width < 40 || r.height < 15) continue;
	    if (!best || r.width*r.height > best.w*best.h) best = {x:r.x, y:r.y, w:r.width, h:r.height};
	  }
	  if (!best) return null;
	  return { x: Math.round(best.x + 28), y: Math.round(best.y + best.h/2) };
	})()`, false)
	if err != nil {
		return false, "dom-failed"
	}
	m, ok := v.(map[string]any)
	if !ok {
		return false, "no-widget"
	}
	cx, _ := m["x"].(float64)
	cy, _ := m["y"].(float64)
	if cx <= 0 && cy <= 0 {
		return false, "bad-pos"
	}
	restore := chromeForceTop(b.cmd.Process.Pid)
	defer restore()
	if did, why := chromeOSClick(b.cmd.Process.Pid, cx, cy); did {
		return true, "os-widget-" + why
	}
	return false, "click-failed"
}

// cfWaitChallengePassUIA 等人机验证放行 -> 提交表单 -> 等邮箱验证码框。
//
// 判据优先级：Turnstile token > 绿色成功徽标像素 > UIA 无障碍状态。
// 不用 iframe 正文判断"要不要点"：Turnstile iframe 里同时存在隐藏的
// "Checking your Browser…" 和可见的 "Success!"，读文本会串。
func (f *CloudflareFlow) cfWaitChallengePassUIA(ctx context.Context, b *cursorBrowser, capDur time.Duration) error {
	if os.Getenv("MINIMAX_CF_MANUAL") == "1" {
		capDur = 24 * time.Hour
	}
	deadline := time.Now().Add(capDur)
	lastClick := time.Time{}
	clickAttempts := 0
	stuckSince := time.Time{}
	reloads := 0
	submitted := false
	submitAt := time.Time{}
	resubmits := 0
	waitSince := time.Time{}
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		st, err := b.cfState(ctx)
		if err == nil {
			if st["hasCode"] == true {
				return nil
			}
			if id, _ := st["accountID"].(string); id != "" {
				return nil
			}
			if st["cfBlocked"] == true {
				return fmt.Errorf("CF 风控拦截（unable to sign up at this time）：出口 IP 信誉被限，换出口 IP 后重试")
			}
			pass := false
			if b.cfTurnstileTokenLen(ctx) > 0 {
				pass = true
			} else if b.cfWidgetSuccessByPixel(ctx) {
				pass = true
			} else if b.cmd != nil && b.cmd.Process != nil {
				switch cfUIAChallengeState(b.cmd.Process.Pid) {
				case "solved":
					pass = true
					stuckSince = time.Time{}
				case "checkbox":
					if !submitted && time.Since(lastClick) > 8*time.Second && clickAttempts < 20 {
						clickAttempts++
						f.cfStep("检测到人机验证复选框，OS 级真实点击（第 %d 次）", clickAttempts)
						if ok, _ := b.cfClickCheckboxOnly(ctx); ok {
							lastClick = time.Now()
						}
					}
				case "verifying", "unknown":
					// 组件一直转圈不给复选框（或者 UIA 读不到状态）：
					// 卡满 12 秒就按 DOM 坐标点组件一下，把它逼成可交互状态。
					if !submitted && time.Since(lastClick) > 12*time.Second && clickAttempts < 20 {
						clickAttempts++
						f.cfStep("人机验证卡在 Verifying，按组件位置强制点击（第 %d 次）", clickAttempts)
						if ok, why := b.cfClickTurnstileWidget(ctx); ok {
							f.cfStep("强制点击：%s", why)
							lastClick = time.Now()
						}
					}
				}
				// 点了还是卡：刷新页面重新填一次表，让 Turnstile 重新出挑战。
				// （点击次数用满也不会卡在这里不动，刷新不受点击次数限制。）
				if !submitted && !pass && f.RefillForm != nil {
					if stuckSince.IsZero() {
						stuckSince = time.Now()
						f.cfStep("人机验证未放行，30 秒后刷新重试")
					} else if el := time.Since(stuckSince); el > 30*time.Second && reloads < 2 {
						reloads++
						stuckSince = time.Now()
						lastClick = time.Now()
						clickAttempts = 0
						f.cfStep("人机验证卡住 %d 秒，刷新重试（第 %d 次）", int(el.Seconds()), reloads)
						f.RefillForm(ctx)
					}
				}
			}
			if os.Getenv("MINIMAX_CF_DEBUG") == "1" {
				b.cfDumpInputs(ctx)
				cfPid := 0
				if b.cmd != nil && b.cmd.Process != nil {
					cfPid = b.cmd.Process.Pid
				}
				_ = os.WriteFile(filepath.Join(os.TempDir(), "cf-wait-debug.json"),
					[]byte(fmt.Sprintf(`{"pass":%v,"tokenLen":%d,"uia":%q}`,
						pass, b.cfTurnstileTokenLen(ctx), cfUIAChallengeState(cfPid))), 0o644)
			}
			if pass {
				if !submitted {
					f.cfStep("人机验证已通过，点击 “Sign up” 提交注册")
					f.cfSubmitSignup(ctx, b)
					submitted = true
					submitAt = time.Now()
				} else if time.Since(submitAt) > 10*time.Second && resubmits < 1 && st["turnstile"] == true {
					f.cfStep("提交后仍停在表单，补点一次提交")
					f.cfSubmitSignup(ctx, b)
					resubmits++
					submitAt = time.Now()
				}
			} else if !submitted {
				if waitSince.IsZero() {
					waitSince = time.Now()
				} else if time.Since(waitSince) > 20*time.Second {
					f.cfStep("等待人机验证放行中…（已点击 %d 次）", clickAttempts)
					waitSince = time.Now()
				}
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	dump := ""
	if st, sErr := b.cfState(ctx); sErr == nil {
		if u, _ := st["url"].(string); u != "" {
			dump = u
		}
		if t, _ := st["text"].(string); t != "" {
			dump += " | " + strings.TrimSpace(t)[:200]
		}
	}
	return fmt.Errorf("Turnstile/人机验证未通过（等待上限 %s）；页面现场: %s", capDur, dump)
}

// cfWaitChallengePass 等人机验证放行 → 再提交表单 → 等邮箱验证码框。
//
// 关键顺序：Cloudflare 的注册接口必须带上有效的 Turnstile token 才收单，
// 之前是「先点 Sign up、后过 Turnstile」，token 还没生成就提交，
// 服务端一律回 "You are unable to sign up at this time"（页面红字）。
// 所以这里严格串行：先把勾选框点成 Success!，再点 Sign up。
//
// MINIMAX_CF_MANUAL=1 时无限等人工点完人机验证，否则最长 capDur。
func (f *CloudflareFlow) cfWaitChallengePass(ctx context.Context, b *cursorBrowser, capDur time.Duration) error {
	if os.Getenv("MINIMAX_CF_MANUAL") == "1" {
		capDur = 24 * time.Hour
	}
	manual := os.Getenv("MINIMAX_CF_MANUAL") == "1"
	deadline := time.Now().Add(capDur)
	lastClick := time.Time{}
	clickAttempts := 0
	submitted := false
	submitAt := time.Time{}
	resubmits := 0
	verifyingSince := time.Time{}
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		st, err := b.cfState(ctx)
		if err == nil {
			if st["hasCode"] == true {
				return nil
			}
			if id, _ := st["accountID"].(string); id != "" {
				return nil
			}
			// CF 风控层拦截（Turnstile 过了但 signup 动作被拒）：出口 IP 信誉被降分，
			// 继续等也无效，立即报错让上层换出口 IP 重试。
			if st["cfBlocked"] == true {
				return fmt.Errorf("CF 风控拦截（unable to sign up at this time）：出口 IP 信誉被限，换出口 IP 后重试")
			}
			switch b.cfChallengeState(ctx) {
			case "success":
				// token 已就绪，这时才提交注册表单
				if !submitted {
					f.cfStep("人机验证已通过，点击 “Sign up” 提交注册")
					f.cfSubmitSignup(ctx, b)
					submitted = true
					submitAt = time.Now()
				} else if time.Since(submitAt) > 10*time.Second && resubmits < 1 && st["turnstile"] == true {
					f.cfStep("提交后仍停在表单，补点一次提交")
					f.cfSubmitSignup(ctx, b)
					resubmits++
					submitAt = time.Now()
				}
			case "verifying":
				if !submitted {
					if verifyingSince.IsZero() {
						verifyingSince = time.Now()
					} else if time.Since(verifyingSince) > 12*time.Second && time.Since(lastClick) > 15*time.Second {
						// 卡在 "Checking your Browser…" 一直不放行：强制点一次勾选框，
						// 实测这种情况下点一下反而能让 Turnstile 继续走。
						f.cfStep("人机验证卡住，强制点一次勾选框")
						b.cfClickChallengeEx(ctx, true)
						lastClick = time.Now()
						verifyingSince = time.Now()
					}
				}
			default:
				// ready / absent：点 Turnstile 勾选框（OS 级真实鼠标事件）
				if submitted {
					break
				}
				b.evalJS(ctx, "window.scrollTo(0, document.body.scrollHeight)", false)
				// 反复点已放行的勾选框会把 Turnstile 重置回未验证，最多点 6 次后停手等待
				if clickAttempts >= 6 {
					if time.Since(lastClick) > 15*time.Second {
						f.cfStep("勾选框已点 6 次未放行，停手等待静默通过")
						lastClick = time.Now()
					}
					break
				}
				if time.Since(lastClick) > 8*time.Second {
					_, why := b.cfClickChallenge(ctx)
					switch why {
					case "success":
						lastClick = time.Now()
					case "verifying":
						f.cfStep("人机验证正在进行中，等待放行")
						lastClick = time.Now()
					case "absent", "none":
						if manual {
							f.cfStep("风控 widget 未展示；窗口可见时请人工完成人机验证")
						} else {
							f.cfStep("风控 widget 未展示，等待渲染")
						}
						lastClick = time.Now()
					default:
						clickAttempts++
						if manual {
							f.cfStep("已点勾选框（%s，第 %d 次）：仍停在风控页时请在窗口里人工再点一次", why, clickAttempts)
						} else {
							f.cfStep("已点勾选框（%s，第 %d 次），等待放行", why, clickAttempts)
						}
						lastClick = time.Now()
					}
				}
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	// 超时把页面现场保留下来供排查
	dump := ""
	if st, sErr := b.cfState(ctx); sErr == nil {
		if u, _ := st["url"].(string); u != "" {
			dump = u
		}
		if t, _ := st["text"].(string); t != "" {
			dump += " | " + strings.TrimSpace(t)[:200]
		}
	}
	return fmt.Errorf("Turnstile/人机验证未通过（等待上限 %s）；页面现场: %s", capDur, dump)
}

var (
	cfSubmitWords   = []string{"create account", "sign up", "register", "create free account", "get started"}
	cfVerifyWords   = []string{"verify", "submit", "confirm", "验证", "确认", "提交"}
	cfSkipWords     = []string{"skip this step", "skip", "maybe later", "not now", "dismiss"}
	cfContinueWords = []string{"continue", "next", "get started", "finish", "proceed"}
)

func jsonMarshalList(list []string) string {
	raw, _ := json.Marshal(list)
	return string(raw)
}

func (b *cursorBrowser) cfClickWords(ctx context.Context, words []string) string {
	// 整页跳转（window.location.href = ...）会换掉整个 window 对象，
	// 之前注入的 window.__cfClick 全部消失。这里先确认助手还在，
	// 不在就重新注入一次，否则后面所有「点按钮」都会静默失败（返回空串）。
	if !b.cfEnsureHelper(ctx) {
		return ""
	}
	v, _ := b.evalJS(ctx, "window.__cfClick("+jsonMarshalList(words)+")", false)
	s, _ := v.(string)
	return s
}

// cfEnsureHelper 保证注入的页面助手函数可用（跨页跳转后需要重新注入）。
func (b *cursorBrowser) cfEnsureHelper(ctx context.Context) bool {
	const check = "(function(){ return typeof window.__cfClick === 'function'; })()"
	if v, err := b.evalJS(ctx, check, false); err == nil {
		if ok, _ := v.(bool); ok {
			return true
		}
	}
	if _, err := b.evalJS(ctx, cfPageHelperJS, false); err != nil {
		return false
	}
	v, err := b.evalJS(ctx, check, false)
	ok, _ := v.(bool)
	return err == nil && ok
}

// cfR2ActiveByPage 用页面特征判断 R2 是否已开通：
// 已开通时 R2 控制台会出现 bucket 搜索框 / 建桶按钮，
// 未开通时只有 "Activate R2" 之类的购买入口。
// accountID 不为空时会先校验当前 URL 确实是这个账号的，
// 免得把别的账号的页面当成目标账号已开通。
func cfR2ActiveByPage(ctx context.Context, b *cursorBrowser, accountID string) bool {
	expr := fmt.Sprintf(`(function(){
  var t = (document.body && (document.body.innerText||'')) || '';
  var url = String(location.pathname || '');
  if (%q && url.indexOf(%q) < 0) { return false; }
  // 注意：左侧导航里常驻有一行 “R2 Object Storage”，那是菜单项，
   // 就算 R2 还没开通也一直存在。
  // 之前把它当成开通标志，结果页面刚打开就误判成「已开通」，
  // 后面建 bucket 直接被 403（Please enable R2 through the Cloudflare Dashboard）。
  // 所以只认 bucket 控制台真正才有的文案：
  // “Search buckets” / “Create bucket” / “R2 buckets”。
  var hit = /Search buckets|Create bucket|R2 buckets/i.test(t);
  var buy = /Activate R2|Purchase R2|Add R2 subscription/i.test(t);
  return (hit && !buy) ? true : false;
})()`, accountID, accountID)
	v, err := b.evalJS(ctx, expr, false)
	if err != nil {
		return false
	}
	ok, _ := v.(bool)
	return ok
}

// cfR2EnabledByAPI 用 CF 的 entitlements 接口判断 R2 是否真的开通。
//
// 这是最可靠的判据：entitlements 里 r2.enabled = true 才代表 R2 已生效，
// 而 /r2/buckets 在未开通时会返回 403。
func cfR2EnabledByAPI(ctx context.Context, b *cursorBrowser, accountID string) bool {
	status, parsed, err := b.cfFetch(ctx, http.MethodGet,
		fmt.Sprintf("/api/v4/accounts/%s/entitlements", accountID), nil)
	if err != nil || status != 200 || parsed == nil {
		return false
	}
	lst, _ := parsed["result"].([]any)
	for _, it := range lst {
		m, _ := it.(map[string]any)
		if m == nil {
			continue
		}
		id, _ := m["id"].(string)
		if id != "r2.enabled" {
			continue
		}
		alloc, _ := m["allocation"].(map[string]any)
		if alloc == nil {
			continue
		}
		if v, _ := alloc["value"].(bool); v {
			return true
		}
	}
	return false
}

// cfR2PaidByAPI 用 subscriptions 接口判断 R2 是不是真的付费开通了。
//
// 为什么不能只看 entitlements：
// 支付提交之后，entitlements 的 r2.enabled 立刻就变成 true，
// 但 CF 后端真正开通 R2 还要一会儿。
// 这中间去建 bucket 会收到 403（Please enable R2 through the Cloudflare Dashboard），
// 表现就是「判定说已开通，但 bucket 建不出来」。
// subscriptions 里 state=Paid（配合 product 是 R2 Paid）才是真正生效的标志。
func cfR2PaidByAPI(ctx context.Context, b *cursorBrowser, accountID string) bool {
	status, parsed, err := b.cfFetch(ctx, http.MethodGet,
		fmt.Sprintf("/api/v4/accounts/%s/subscriptions", accountID), nil)
	if err != nil || status != 200 || parsed == nil {
		return false
	}
	lst, _ := parsed["result"].([]any)
	for _, it := range lst {
		m, _ := it.(map[string]any)
		if m == nil {
			continue
		}
		if st, _ := m["state"].(string); !strings.EqualFold(st, "Paid") {
			continue
		}
		// 认 R2 这个产品（rate_plan.public_name = "R2 Paid"）
		name := ""
		if rp, ok := m["rate_plan"].(map[string]any); ok {
			name, _ = rp["public_name"].(string)
		}
		if name == "" {
			if pr, ok := m["product"].(map[string]any); ok {
				name, _ = pr["public_name"].(string)
			}
		}
		if strings.Contains(strings.ToLower(name), "r2") {
			return true
		}
	}
	return false
}

// cfR2ReallyOn 判断 R2 是否真正可用（可以建 bucket）。
// 三个信号任一成立即可：
//   - subscriptions 里 R2 Paid
//   - 已经能列出 bucket（R2 API 真的在工作）
//   - entitlements r2.enabled 且 buckets 接口不是 403
func cfR2ReallyOn(ctx context.Context, b *cursorBrowser, accountID string) bool {
	if cfR2PaidByAPI(ctx, b, accountID) {
		return true
	}
	status, parsed, err := b.cfFetch(ctx, http.MethodGet,
		fmt.Sprintf("/api/v4/accounts/%s/r2/buckets?per_page=50", accountID), nil)
	if err == nil && status == 200 && parsed != nil {
		if res, ok := parsed["result"].(map[string]any); ok {
			if lst, ok := res["buckets"].([]any); ok && len(lst) > 0 {
				return true
			}
		}
	}
	return false
}

// cfWaitR2ActivateButton 等 R2 页面真正渲染出来并点到「开通」按钮。
//
// CF 的 R2 页面是 React SPA，偶尔会卡在 "Still loading..."，
// 这时候页面里一个按钮都找不到（连导航都只有几项）。
// 所以：找不到就刷新页面再来一轮，不能只干等。
func cfWaitR2ActivateButton(ctx context.Context, b *cursorBrowser) string {
	words := []string{
		"add r2 subscription", "activate r2", "get started with r2", "purchase r2",
		"enable r2", "add r2", "activate", "subscribe", "purchase", "get started", "upgrade",
	}
	for round := 0; round < 3; round++ {
		for i := 0; i < 8; i++ {
			if hit := b.cfClickWords(ctx, words); hit != "" {
				return hit
			}
			time.Sleep(3 * time.Second)
		}
		// 还是没按钮：多半是页面卡在 "Still loading..."，刷新再来。
		_, _ = b.evalJS(ctx, "location.reload()", false)
		time.Sleep(6 * time.Second)
	}
	return ""
}

// cfBillingVerifyDialogOpen 判断当前是不是停在
// 「Verify your billing address」这个地址校验弹窗上。
func cfBillingVerifyDialogOpen(ctx context.Context, b *cursorBrowser) bool {
	expr := `(function(){
  var t = (document.body && (document.body.innerText || '')) || '';
  return /Verify your billing address|验证您的账单地址/i.test(t) ? true : false;
})()`
	v, err := b.evalJS(ctx, expr, false)
	if err != nil {
		return false
	}
	ok, _ := v.(bool)
	return ok
}

// cfWalkOnboarding 入驻向导：自动点 Skip/Continue，直到拿到 accountID。
func (f *CloudflareFlow) cfWalkOnboarding(ctx context.Context, b *cursorBrowser) (string, error) {
	deadline := time.Now().Add(4 * time.Minute)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		st, err := b.cfState(ctx)
		if err == nil {
			if id, _ := st["accountID"].(string); id != "" {
				return id, nil
			}
		}
		if clicked := b.cfClickWords(ctx, cfSkipWords); clicked != "" {
			f.cfStep("入驻向导：点 “%s”", clicked)
			time.Sleep(3 * time.Second)
			continue
		}
		if clicked := b.cfClickWords(ctx, cfContinueWords); clicked != "" {
			f.cfStep("入驻向导：点 “%s”", clicked)
			time.Sleep(3 * time.Second)
			continue
		}
		time.Sleep(3 * time.Second)
	}
	return "", fmt.Errorf("入驻向导 4 分钟内未拿到 accountID")
}

// cfActivateR2 在 dashboard 里开通 R2。
func (f *CloudflareFlow) cfActivateR2(ctx context.Context, b *cursorBrowser, accountID string) error {
	_, _ = b.evalJS(ctx, fmt.Sprintf("window.location.href = \"https://%s/%s/r2\"", cfDashboardHost, accountID), false)
	time.Sleep(6 * time.Second)
	clicked := false
	cardDone := false
	// 提交必须用真实鼠标事件（isTrusted=true）：
	// CF 结账页里挂着 hCaptcha 的 invisible frame，走 JS el.click() 不会触发
	// token 生成，表现就是「点了没反应、R2 也没开通」。
	submit := func() string {
		if hit := cfClickRealButton(ctx, b, "activate r2"); hit != "" {
			return hit
		}
		return b.cfClickWords(ctx, []string{
			"complete purchase", "confirm purchase", "add payment method", "save",
		})
	}
	for i := 0; i < 18; i++ {
		status, _, fErr := b.cfFetch(ctx, http.MethodGet, fmt.Sprintf("/api/v4/accounts/%s/r2/buckets?per_page=1", accountID), nil)
		// 判据要看「真的能建 bucket」，不能只看 entitlements：
		// 支付提交后 entitlements 立刻变 true，但 R2 实际还没生效，
		// 那时候建 bucket 会被 403 打回。
		if cfR2ReallyOn(ctx, b, accountID) {
			f.cfStep("R2 已开通（subscriptions/bucket 判定）")
			return nil
		}
		if cfR2ActiveByPage(ctx, b, accountID) {
			f.cfStep("R2 已经是开通状态（页面特征判断）")
			return nil
		}
		// 页面被 “Verify your account” 整页挡住 = 邮箱还没激活，R2 开不了
		if v, vErr := b.evalJS(ctx, `(function(){
		  var t = (document.body && (document.body.innerText || '')) || '';
		  return /verify your account|we sent an email to|验证您的账户/i.test(t);
		})()`, false); vErr == nil {
			if gated, _ := v.(bool); gated {
				return fmt.Errorf("R2 页面被“验证账号”挡住，邮箱还没激活")
			}
		}
		if status != 0 && status != 403 && status != 402 && fErr == nil {
			f.cfStep("R2 API 返回 HTTP %d", status)
		}
		if !clicked {
			// 页面偶尔卡在 "Still loading..."，等不到按钮就刷新再来。
			if hit := cfWaitR2ActivateButton(ctx, b); hit != "" {
				f.cfStep("已点击 “%s”", hit)
				clicked = true
			}
		}
		// 点了开通按钮后，CF 会弹出支付方式表单（R2 免费额度也必须先有卡），
		// 这里把卡号/有效期/CVC（托管在跨域 iframe 里）和账单地址都填上再提交。
		if clicked && !cardDone {
			time.Sleep(2 * time.Second)
			// Stripe 组件是懒加载的，等卡号框真的出现再填
			if st, raw := cfStripeWait(ctx, b, 60*time.Second); !st.Ready {
				f.cfStep("Stripe 组件还没渲染出来，继续等")
				f.cfSnapshot(ctx, b, "pay-stripe-wait")
				time.Sleep(4 * time.Second)
				continue
			} else {
				f.cfStep("Stripe 组件状态：\n%s", cfStripeReport(st, raw))
			}
			sum, cardOK := f.cfFillPaymentForm(ctx, b)
			if sum != "" {
				f.cfStep("R2 支付表单：%s", sum)
			}
			if cardOK {
				cardDone = true
				time.Sleep(1 * time.Second)
				f.cfSnapshot(ctx, b, "pay-filled")
				if hit := submit(); hit != "" {
					f.cfStep("已提交支付方式 “%s”", hit)
				}
				f.cfSnapshot(ctx, b, "step4-submitted")
				time.Sleep(4 * time.Second)
				// 提交之后还有地址校验弹窗 / 条款重勾 / 二次提交，统一交给状态机。
				return f.cfFinishR2Purchase(ctx, b, accountID, submit)
			}
		}
		time.Sleep(4 * time.Second)
	}
	// 失败时把页面实际调过的接口打出来，下次就能直接对着接口调，不用再猜。
	if v, err := b.evalJS(ctx, "(function(){ return window.__cfNetDump ? window.__cfNetDump() : ''; })()", false); err == nil {
		if s, _ := v.(string); strings.TrimSpace(s) != "" {
			f.cfStep("页面近期请求：\n%s", s)
		}
	}
	if !clicked {
		return fmt.Errorf("R2 开通验证超时（页面上没找到 Activate 按钮）")
	}
	return fmt.Errorf("R2 开通验证超时")
}

// cfFillCardInto 在当前页面（可能是弹窗）找到绑卡表单并填写。
// 返回是否真的找到了卡号输入框。
func (f *CloudflareFlow) cfFillCardInto(ctx context.Context, b *cursorBrowser) bool {
	card := f.Card
	if card.Number == "" {
		return false
	}
	if !b.cfEnsureHelper(ctx) {
		return false
	}
	fields := []struct {
		sels []string
		val  string
	}{
		{[]string{"input[autocomplete='cc-number']", "input[name*='cardNumber' i]", "input[id*='cardNumber' i]"}, card.Number},
		{[]string{"input[autocomplete='cc-exp']", "input[name*='expiry' i]", "input[name*='expDate' i]"}, card.Expiry},
		{[]string{"input[autocomplete='cc-csc']", "input[autocomplete='cc-cvs']", "input[name*='cvc' i]",
			"input[name*='cvv' i]", "input[name*='securityCode' i]"}, card.CVC},
		{[]string{"input[autocomplete='cc-name']", "input[name*='cardholder' i]", "input[name*='nameOnCard' i]"}, card.Name},
		{[]string{"input[autocomplete='address-line1']", "input[name*='address1' i]", "input[name*='addressLine1' i]"}, card.Address1},
		{[]string{"input[autocomplete='address-level2']", "input[name*='city' i]"}, card.City},
		{[]string{"select[name*='state' i]", "input[name*='state' i]", "input[autocomplete='address-level1']"}, card.State},
		{[]string{"input[autocomplete='postal-code']", "input[name*='zip' i]", "input[name*='postal' i]"}, card.Zip},
	}
	filled := false
	numOK := false
	for _, item := range fields {
		isNumber := item.sels[0] == "input[autocomplete='cc-number']"
		for _, sel := range item.sels {
			expr := fmt.Sprintf("(function(){var el=document.querySelector(%q);if(!el)return false;var r=el.getBoundingClientRect();if(r.width<=0&&r.height<=0)return false;try{el.focus();}catch(e){}var proto=el.tagName==='SELECT'?HTMLSelectElement.prototype:HTMLInputElement.prototype;var desc=Object.getOwnPropertyDescriptor(proto,'value');if(desc&&desc.set){desc.set.call(el,%q);}else{el.value=%q;}el.dispatchEvent(new Event('input',{bubbles:true}));el.dispatchEvent(new Event('change',{bubbles:true}));return true;})()",
				sel, item.val, item.val)
			v, err := b.evalJS(ctx, expr, false)
			if err != nil {
				continue
			}
			if ok, _ := v.(bool); ok {
				filled = true
				if isNumber {
					numOK = true
				}
				break
			}
		}
	}
	// 只有卡号框真的填上了，才说明页面上确实有绑卡表单
	_ = filled
	return numOK
}

// cfResumeR2 直接进 R2 页面开通（复用已登录会话，调试用，不重新注册）。
func (f *CloudflareFlow) cfResumeR2(ctx context.Context, b *cursorBrowser, accountID string) error {
	_, _ = b.evalJS(ctx, fmt.Sprintf("window.location.href = \"https://%s/%s/r2\"", cfDashboardHost, accountID), false)
	time.Sleep(8 * time.Second)
	if !b.cfEnsureHelper(ctx) {
		return fmt.Errorf("注入页面脚本失败")
	}
	// 邮箱没激活的话，R2 页面会停在 /r2/verify-email，
	// 页面上只有 “Resend verification email”，连开通按钮都没有。
	// 这里先补做激活：重发邮件 → 取链接 → 打开链接 → 再回到 R2 页面。
	if f.cfAccountNeedsActivation(ctx, b, accountID) {
		f.cfStep("邮箱还没激活，先补激活流程")
		if cfResendVerificationEmail(ctx, b) {
			f.cfStep("已点重发验证邮件，等邮件到达…")
			time.Sleep(8 * time.Second)
		}
		if f.VerifyMailLink != nil {
			link, lErr := f.VerifyMailLink(ctx, time.Now().Add(-30*time.Minute))
			if lErr != nil || link == "" {
				return fmt.Errorf("没取到激活邮件，R2 开不了: %v", lErr)
			}
			if !f.cfOpenVerifyLink(ctx, b, link) {
				return fmt.Errorf("激活链接打开失败")
			}
			f.cfStep("邮箱激活完成")
			time.Sleep(6 * time.Second)
			_, _ = b.evalJS(ctx, fmt.Sprintf("window.location.href = \"https://%s/%s/r2\"", cfDashboardHost, accountID), false)
			time.Sleep(6 * time.Second)
		}
	}
	if cfR2ReallyOn(ctx, b, accountID) {
		f.cfStep("R2 已经是开通状态（subscriptions/bucket 判定）")
		return nil
	}
	if status, _, err := b.cfFetch(ctx, http.MethodGet,
		fmt.Sprintf("/api/v4/accounts/%s/r2/buckets?per_page=1", accountID), nil); err == nil && status == 200 {
		f.cfStep("R2 buckets 接口可访问，但 entitlements 显示未开通，继续开通流程")
	} else {
		f.cfStep("R2 状态探测：HTTP %d err=%v", status, err)
	}
	if cfR2ActiveByPage(ctx, b, accountID) {
		f.cfStep("R2 已经是开通状态（页面特征判断）")
		return nil
	}
	// R2 页面是 React SPA，渲染要时间；等页面真正出内容再找按钮
	hit := cfWaitR2ActivateButton(ctx, b)
	if hit == "" {
		f.cfStep("页面上没找到开通按钮\n页面概要：\n%s\n当前结构：\n%s", cfPageSummary(ctx, b), cfPayDump(ctx, b))
		return fmt.Errorf("页面上没找到开通 R2 的按钮")
	}
	f.cfStep("已点击 “%s”", hit)
	f.cfSnapshot(ctx, b, "step2-r2-clicked")
	// Stripe 支付组件是懒加载的，先等它真的渲染出来（卡号 frame 出现）再填
	st, raw := cfStripeWait(ctx, b, 90*time.Second)
	f.cfStep("Stripe 组件状态：\n%s", cfStripeReport(st, raw))
	if !st.Ready {
		f.cfSnapshot(ctx, b, "pay-stripe-timeout")
		return fmt.Errorf("Stripe 支付组件 90 秒内没渲染出来（卡号框都不存在）")
	}
	time.Sleep(2 * time.Second)
	f.cfSnapshot(ctx, b, "step3-pay-ready")
	f.cfStep("支付表单结构：\n%s", cfPayDump(ctx, b))
	f.cfSnapshot(ctx, b, "pay")
	f.cfStep("支付区域 HTML：\n%s", cfPayRegionHTML(ctx, b))
	sum, cardOK := f.cfFillPaymentForm(ctx, b)
	f.cfStep("支付表单填写：%s", sum)
	f.cfSnapshot(ctx, b, "pay-filled")
	f.cfStep("填写后回读：\n%s", cfPayVerify(ctx, b))
	if !cardOK {
		return fmt.Errorf("卡号 / 有效期 / CVC 没填进去")
	}
	time.Sleep(1 * time.Second)
	// 提交必须用真实鼠标事件（isTrusted=true）：
	// CF 结账页里挂着 hCaptcha 的 invisible frame，走 JS el.click() 不会触发
	// token 生成，表现就是「点了没反应、R2 也没开通」。
	submit := func() string {
		if hit := cfClickRealButton(ctx, b, "activate r2"); hit != "" {
			return hit
		}
		return b.cfClickWords(ctx, []string{
			"complete purchase", "confirm purchase", "add payment method", "save",
		})
	}

	f.cfStep("点击 “Activate R2” 提交")
	submit()
	f.cfSnapshot(ctx, b, "step4-submitted")
	time.Sleep(4 * time.Second)

	return f.cfFinishR2Purchase(ctx, b, accountID, submit)
}

// cfFinishR2Purchase 是提交 R2 购买之后的收尾状态机。
//
// 提交之后 CF 还有几步，缺一不可：
//  1. 弹「Verify your billing address」，要点 “Use suggested address”
//     （152 Vinton Rd / Rochester, NY 14622-2424 / US）；
//  2. 偶尔弹 pre-verification 人机验证；
//  3. 确认地址之后条款复选框会被重置，得重新勾上；
//  4. 然后再点一次 Activate R2 才真正开通。
//
// 少了任何一步，表现都是「提交后没反应 / R2 一直开不出来」。
// 每一步都留快照，方便回头对着截图分析。
func (f *CloudflareFlow) cfFinishR2Purchase(ctx context.Context, b *cursorBrowser, accountID string, submit func() string) error {
	// 提交之后 CF 还有两步，之前的版本就卡在这：
	//   1) 弹「Verify your billing address」，要确认邮政建议地址
	//      （152 Vinton Rd / Rochester, NY 14622-2424 / US）
	//   2) 确认完之后条款复选框会被重置，得重新勾上再点一次 Activate R2
	// 这里做成状态机：每一步都留快照，方便回头对着截图分析。
	deadline := time.Now().Add(5 * time.Minute)
	needSubmit := false
	submits := 1
	for time.Now().Before(deadline) {
		// 判据要看真的能建 bucket（subscriptions Paid 或已有 bucket），
		// 不能只看 entitlements：支付提交后它会立刻变 true，
		// 但那会儿 R2 还没生效，建 bucket 会被 403 打回。
		if cfR2ReallyOn(ctx, b, accountID) {
			f.cfStep("R2 已开通（subscriptions/bucket 判定）")
			f.cfSnapshot(ctx, b, "step-done")
			return nil
		}
		// 0) 兜底：页面已经出现 bucket 控制台 → 说明开通成功（API 偶尔被边缘挡）
		if cfR2ActiveByPage(ctx, b, accountID) {
			f.cfStep("R2 已开通（页面特征判断）")
			f.cfSnapshot(ctx, b, "step-done")
			return nil
		}
		// 1) 地址建议弹窗
		if hit := cfClickRealButton(ctx, b, "use suggested address"); hit != "" {
			f.cfStep("已接受地址建议 “%s”", hit)
			f.cfSnapshot(ctx, b, "step5-addr-accepted")
			time.Sleep(3 * time.Second)
			needSubmit = true
			continue
		}
		// 1b) 弹窗也可能是 “Edit address” 之外的措辞，按弹窗标题兜底找确认按钮
		if cfBillingVerifyDialogOpen(ctx, b) {
			if hit := cfClickRealButton(ctx, b, "use suggested"); hit != "" {
				f.cfStep("已接受地址建议 “%s”", hit)
				f.cfSnapshot(ctx, b, "step5-addr-accepted")
				time.Sleep(3 * time.Second)
				needSubmit = true
				continue
			}
			f.cfStep("检测到地址校验弹窗，但没找到确认按钮")
			f.cfSnapshot(ctx, b, "step5-addr-dialog-stuck")
		}
		// 2) 人机验证（pre-verification-captcha 那一步会弹出来）
		if ok, why := b.cfClickTurnstileWidget(ctx); ok {
			f.cfStep("已点人机验证（%s）", why)
			f.cfSnapshot(ctx, b, "step-turnstile")
			time.Sleep(3 * time.Second)
			continue
		}
		// 3) 条款被重置 → 重新勾
		if n := cfRecheckTerms(ctx, b); n > 0 {
			f.cfStep("条款已重新勾选 %d 个", n)
			f.cfSnapshot(ctx, b, "step6-terms-rechecked")
			needSubmit = true
			time.Sleep(800 * time.Millisecond)
			continue
		}
		// 4) 需要再点一次 Activate R2
		if needSubmit && submits < 3 && cfPaySubmitEnabled(ctx, b) {
			submits++
			needSubmit = false
			f.cfStep("重新提交（第 %d 次）", submits)
			submit()
			f.cfSnapshot(ctx, b, fmt.Sprintf("step7-resubmit-%d", submits))
			time.Sleep(4 * time.Second)
			continue
		}
		time.Sleep(2 * time.Second)
	}
	f.cfStep("提交后诊断（最终）：\n%s", cfPaySubmitDiag(ctx, b))
	f.cfSnapshot(ctx, b, "step8-timeout")
	f.cfStep("提交后页面结构：\n%s", cfPayDump(ctx, b))
	return fmt.Errorf("R2 开通未生效")
}

func (f *CloudflareFlow) cfCreateBucket(ctx context.Context, b *cursorBrowser, accountID string) (string, error) {
	// R2 开通后，CF 后端开通状态传播有延迟：
	// entitlements 已经是 r2.enabled=true，但 buckets 接口还会短暂回 403
	// （Please enable R2 through the Cloudflare Dashboard）。
	// 所以这里带重试，最多重试 90 秒。
	var lastErr error
	for attempt := 0; attempt < 10; attempt++ {
		if !cfR2ReallyOn(ctx, b, accountID) {
			lastErr = fmt.Errorf("R2 未真正生效（subscriptions 未 Paid 且没有 bucket）")
			time.Sleep(6 * time.Second)
			continue
		}
		// 先看有没有现成的 bucket：有就直接复用。
		// 不然每次续跑都会新建一个，账号里堆一堆同前缀的空 bucket。
		if status, parsed, err := b.cfFetch(ctx, http.MethodGet,
			fmt.Sprintf("/api/v4/accounts/%s/r2/buckets?per_page=50", accountID), nil); err == nil && status == 200 {
			// CF 的返回结构是 {"result":{"buckets":[{name:...}]}}，不是直接 result 数组。
			if res, ok := parsed["result"].(map[string]any); ok {
				if lst, ok := res["buckets"].([]any); ok {
					for _, it := range lst {
						m, _ := it.(map[string]any)
						if m == nil {
							continue
						}
						if nm, _ := m["name"].(string); nm != "" {
							return nm, nil
						}
					}
				}
			}
		}
		prefix := f.BucketPrefix
		if prefix == "" {
			prefix = "mm"
		}
		name := fmt.Sprintf("%s-%s", prefix, randomAlnum(8))
		status, parsed, err := b.cfFetch(ctx, http.MethodPost,
			fmt.Sprintf("/api/v4/accounts/%s/r2/buckets", accountID),
			map[string]any{"name": name, "location": "auto"})
		if err != nil {
			return "", err
		}
		if status == 200 || status == 201 {
			return name, nil
		}
		detail := cfAPIErr(parsed)
		lastErr = fmt.Errorf("创建 bucket %q HTTP %d: %s", name, status, detail)
		// 403 且提示 “Please enable R2” = 开通状态还没传播完，等一下再试。
		if status == 403 && (strings.Contains(detail, "10042") || strings.Contains(detail, "enable R2")) {
			time.Sleep(9 * time.Second)
			continue
		}
		return "", lastErr
	}
	return "", lastErr
}

// cfAPIErr 把 CF API 的错误响应整理成人能看的一句话。
// CF 的错误格式是 {"success":false,"errors":[{"code":1000,"message":"..."}]}，
// 顶层没有 message 字段，只取顶层 message 会拿到空串。
func cfAPIErr(parsed map[string]any) string {
	if parsed == nil {
		return "(空响应)"
	}
	if lst, ok := parsed["errors"].([]any); ok && len(lst) > 0 {
		var parts []string
		for _, it := range lst {
			m, _ := it.(map[string]any)
			if m == nil {
				continue
			}
			code, _ := m["code"].(float64)
			msg, _ := m["message"].(string)
			parts = append(parts, fmt.Sprintf("[%d] %s", int(code), msg))
		}
		if len(parts) > 0 {
			return strings.Join(parts, "; ")
		}
	}
	if msg, _ := parsed["message"].(string); msg != "" {
		return msg
	}
	raw, _ := json.Marshal(parsed)
	if len(raw) > 400 {
		raw = raw[:400]
	}
	return string(raw)
}

// cfBindCard 在 Settings 页填卡（尽力而为，失败不阻断结果）。
func (f *CloudflareFlow) cfBindCard(ctx context.Context, b *cursorBrowser, accountID string) error {
	card := f.Card
	if card.Number == "" {
		return fmt.Errorf("未配置卡号，跳过绑卡")
	}
	_, _ = b.evalJS(ctx, fmt.Sprintf("window.location.href = \"https://%s/%s/account/settings\"", cfDashboardHost, accountID), false)
	time.Sleep(5 * time.Second)
	if clicked := b.cfClickWords(ctx, []string{"payments"}); clicked != "" {
		time.Sleep(2 * time.Second)
	}
	if clicked := b.cfClickWords(ctx, []string{"add a payment method"}); clicked != "" {
		time.Sleep(2 * time.Second)
	}
	// Stripe 组件是懒加载的，等卡号框真的出现再填，否则会报“没找到卡号输入框”。
	if st, raw := cfStripeWait(ctx, b, 45*time.Second); !st.Ready {
		f.cfStep("绑卡页 Stripe 组件未就绪：\n%s", cfStripeReport(st, raw))
	}
	sum, cardOK := f.cfFillPaymentForm(ctx, b)
	if sum != "" {
		f.cfStep("绑卡表单：%s", sum)
	}
	if !cardOK {
		return fmt.Errorf("绑卡页面上没找到卡号输入框（可能是第三方支付组件，需要人工点一次）")
	}
	_ = b.cfClickWords(ctx, []string{"add payment method", "save", "continue", "confirm"})
	time.Sleep(5 * time.Second)
	if st, sErr := b.cfState(ctx); sErr == nil {
		text, _ := st["text"].(string)
		if strings.Contains(text, card.Number[len(card.Number)-4:]) {
			return nil
		}
	}
	return fmt.Errorf("绑卡结果未能确认（表单已提交；R2 使用不依赖绑卡）")
}

// cfStudioImport R2 Studio 入库（可选，配了 StudioBase/Key 才做）。
func (f *CloudflareFlow) cfStudioImport(res *CFResult) error {
	if f.StudioBase == "" || f.StudioKey == "" {
		return nil
	}
	name := f.StudioName
	if name == "" {
		name = res.Email
	}
	// 已经被 CF 封禁的账号不要往面板塞：
	// 塞进去的是一条永远用不了的记录，还会把面板的可用池比例拉低。
	if res.ApiToken != "" {
		if alive, why := cfR2AccountAlive(res.AccountID, res.ApiToken); !alive {
			return fmt.Errorf("账号不可用（%s），已跳过入库", why)
		}
	}
	// 面板入库时会自己去连 R2 端点做校验，
	// 偶发 TLS 握手失败 / 超时都是网络抖动，重试几次通常就过了。
	// 之前一次失败就放弃，导致账号明明配好了却没进面板。
	var lastErr error
	for attempt := 0; attempt < 4; attempt++ {
		body, _ := json.Marshal(map[string]any{
			"accounts": []map[string]any{{
				"accountId":       res.AccountID,
				"bucket":          res.Bucket,
				"accessKeyId":     res.AccessKeyID,
				"secretAccessKey": res.SecretAccessKey,
				"publicBaseUrl":   res.PublicBaseURL,
				"apiToken":        res.ApiToken,
				"name":            name,
				"joinPool":        true,
				"verify":          true,
			}},
		})
		req, _ := http.NewRequest(http.MethodPost, strings.TrimRight(f.StudioBase, "/")+"/api/v1/accounts", strings.NewReader(string(body)))
		req.Header.Set("Authorization", "Bearer "+f.StudioKey)
		req.Header.Set("Content-Type", "application/json")
		resp, err := (&http.Client{Timeout: 60 * time.Second}).Do(req)
		if err != nil {
			lastErr = err
			time.Sleep(3 * time.Second)
			continue
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode >= 400 {
			// 401 = 面板的 API Key 被撤销/换掉了，重试多少次都没用，
			// 直接报清楚，别让人以为只是网络抖动。
			if resp.StatusCode == http.StatusUnauthorized {
				return fmt.Errorf("R2 Studio 拒绝了请求：API Key 无效或已被撤销（HTTP 401），请在面板里重新生成 r2s_ Key")
			}
			// 面板的失败详情在 results[].error.detail 里，
			// 只取开头会看到 "{"failed"…" 这种没用的东西，
			// 这里把每条结果的错误单独摘出来。
			detail := cfStudioErrDetail(raw)
			// 凭据本身的问题重试没用（字段缺失、AK 长度不对），网络问题才重试。
			if strings.Contains(detail, "Access Key ID") || strings.Contains(detail, "length") {
				return fmt.Errorf("R2 Studio 入库 HTTP %d: %s", resp.StatusCode, detail)
			}
			lastErr = fmt.Errorf("R2 Studio 入库 HTTP %d: %s", resp.StatusCode, detail)
			time.Sleep(3 * time.Second)
			continue
		}
		res.StudioImported = true
		return nil
	}
	return lastErr
}

// cfR2AccountAlive 用账号 token 探一下 CF：
// 账号被封禁时 /r2/buckets 会返回 10003 "This account is banned"，
// token 失效时返回 401/403。返回 false 时第二个值是可读的原因。
func cfR2AccountAlive(accountID, token string) (bool, string) {
	accountID = strings.TrimSpace(accountID)
	token = strings.TrimSpace(token)
	if accountID == "" || token == "" {
		return false, "缺 accountID 或 token"
	}
	url := fmt.Sprintf("https://api.cloudflare.com/client/v4/accounts/%s/r2/buckets", accountID)
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := (&http.Client{Timeout: 20 * time.Second}).Do(req)
	if err != nil {
		return false, "连不上 CF: " + err.Error()
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	body := string(raw)
	if resp.StatusCode == http.StatusOK {
		return true, ""
	}
	if strings.Contains(body, "10003") || strings.Contains(body, "banned") {
		return false, "账号已被 CF 封禁"
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return false, "token 已失效"
	}
	return false, fmt.Sprintf("CF HTTP %d", resp.StatusCode)
}

// cfStudioErrDetail 把 R2 面板批量入库的失败原因摘成人能看的一句话。
func cfStudioErrDetail(raw []byte) string {
	var parsed map[string]any
	if json.Unmarshal(raw, &parsed) != nil {
		return headOf(strings.TrimSpace(string(raw)))
	}
	var msgs []string
	if lst, ok := parsed["results"].([]any); ok {
		for _, it := range lst {
			m, _ := it.(map[string]any)
			if m == nil {
				continue
			}
			if st, _ := m["status"].(string); st != "error" {
				continue
			}
			e, _ := m["error"].(map[string]any)
			if e == nil {
				continue
			}
			msg, _ := e["message"].(string)
			detail, _ := e["detail"].(string)
			if detail != "" {
				msgs = append(msgs, detail)
			} else if msg != "" {
				msgs = append(msgs, msg)
			}
		}
	}
	if len(msgs) == 0 {
		return headOf(strings.TrimSpace(string(raw)))
	}
	return strings.Join(msgs, "; ")
}

// cfStudioImportBatch 把本地已保存的 CF 账号批量提交到 R2 Studio。
// 读的是 results 目录下的 cf-s3-credentials.txt（邮箱----密码----accountID----bucket----apiToken----AK----SK----endpoint）。
//
// cfPermissionGroups 列出一个账号下所有可用的 CF API 权限组（id + 名称），
// 用来找 “Account Analytics: Read” 这类权限组 ID。
func cfPermissionGroups(ctx context.Context, b *cursorBrowser, accountID string) (map[string]string, error) {
	out := map[string]string{}
	// 页面刚跳过来时 fetch 容易抛异常（资源还没加载完），重试几次。
	//
	// 关键：建的是「账号级」token（POST /accounts/<id>/tokens），
	// 所以优先读账号级的权限组 /accounts/<id>/tokens/permission_groups；
	// 之前只读用户级的 /user/tokens/permission_groups，
	// 拿到的 id 可能是用户级专属的，塞进账号级 token 里不起作用，
	// 结果就是 token 建出来了但没带上 “Account Analytics Read”，
	// 面板查用量直接被拒。
	// 两边都读一遍合并，哪个有就用哪个。
	var lastErr error
	for _, p := range []string{
		fmt.Sprintf("/api/v4/accounts/%s/tokens/permission_groups", accountID),
		"/api/v4/user/tokens/permission_groups",
	} {
		for attempt := 0; attempt < 3; attempt++ {
			status, parsed, err := b.cfFetch(ctx, http.MethodGet, p, nil)
			if err != nil {
				lastErr = err
				time.Sleep(2 * time.Second)
				continue
			}
			if status != 200 {
				lastErr = fmt.Errorf("%s HTTP %d", p, status)
				time.Sleep(2 * time.Second)
				continue
			}
			list, _ := parsed["result"].([]any)
			for _, it := range list {
				m, _ := it.(map[string]any)
				if m == nil {
					continue
				}
				id, _ := m["id"].(string)
				name, _ := m["name"].(string)
				if id != "" {
					out[id] = name
				}
			}
			if len(out) > 0 {
				break
			}
			lastErr = fmt.Errorf("%s 权限组列表为空", p)
			time.Sleep(2 * time.Second)
		}
	}
	if len(out) == 0 {
		if lastErr == nil {
			lastErr = fmt.Errorf("未知错误")
		}
		return nil, lastErr
	}
	return out, nil
}

// cfFindPermissionGroup 按名称（忽略大小写）找权限组 ID。
func cfFindPermissionGroup(groups map[string]string, want string) (string, string) {
	lower := strings.ToLower(want)
	for id, name := range groups {
		if strings.ToLower(name) == lower {
			return id, name
		}
	}
	for id, name := range groups {
		if strings.Contains(strings.ToLower(name), lower) {
			return id, name
		}
	}
	// 界面上的权限名带 ": Read" / " Read" 后缀，
	// 接口里可能只叫 "Account Analytics"，
	// 去掉读写后缀再比一次，两种写法都能命中。
	base := cfPermCore(lower)
	if base != "" {
		for id, name := range groups {
			if cfPermCore(strings.ToLower(name)) == base {
				return id, name
			}
		}
	}
	return "", ""
}

// cfPermCore 把权限名归一成「主体名」：去掉 read / write / 冒号等修饰。
// "Account Analytics: Read" → "account analytics"
// "Workers R2 Storage Read"  → "workers r2 storage"
func cfPermCore(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	for _, cut := range []string{" read", " write", ": read", ": write", "read", "write", ":"} {
		name = strings.ReplaceAll(name, cut, " ")
	}
	return strings.Join(strings.Fields(name), " ")
}

// cfCreateAccountTokenWithPerm 调 CF 的账号级 token 接口建一个 token，
// 并把指定的权限组带上。返回 cfat_ 开头的 token 串。
//
// 接口：POST /api/v4/accounts/<accountID>/tokens
// body: {"name":..., "policies":[{"effect":"allow","permission_groups":[{"id":...}],
//
//	"resources":{"com.cloudflare.api.account.<accountID>":"*"}}],
//	"condition":{},"not_before":null,"expires_on":null}
func cfCreateAccountTokenWithPerm(ctx context.Context, b *cursorBrowser, accountID, name string, permIDs []string) (string, error) {
	tok, _, err := cfCreateAccountTokenWithPermID(ctx, b, accountID, name, permIDs)
	return tok, err
}

// cfCreateAccountTokenWithPermID 建账号级 token，同时把 token 的 id 带回来。
// 返回的 id 用来核对权限：建完之后再读一次 token 详情，
// 确认要的权限组真的挂上去了（不然面板查用量会以权限不足被拒）。
func cfCreateAccountTokenWithPermID(ctx context.Context, b *cursorBrowser, accountID, name string, permIDs []string) (string, string, error) {
	if len(permIDs) == 0 {
		return "", "", fmt.Errorf("没给权限组")
	}
	pgs := make([]map[string]any, 0, len(permIDs))
	for _, id := range permIDs {
		pgs = append(pgs, map[string]any{"id": id})
	}
	payload := map[string]any{
		// CF 不允许同名 token，重跑时会直接 400，
		// 所以名字后面永远带一段随机串。
		"name": fmt.Sprintf("%s-%s", name, randomAlnum(8)),
		"policies": []map[string]any{{
			"effect":            "allow",
			"permission_groups": pgs,
			"resources": map[string]any{
				"com.cloudflare.api.account." + accountID: "*",
			},
		}},
		"condition":  map[string]any{},
		"not_before": nil,
		"expires_on": nil,
	}
	status, parsed, err := b.cfFetch(ctx, http.MethodPost,
		fmt.Sprintf("/api/v4/accounts/%s/tokens", accountID), payload)
	if err != nil {
		return "", "", err
	}
	if status != 200 && status != 201 {
		return "", "", fmt.Errorf("HTTP %d: %s", status, cfAPIErr(parsed))
	}
	result, _ := parsed["result"].(map[string]any)
	tokenID := ""
	if result != nil {
		tokenID, _ = result["id"].(string)
	}
	if result != nil {
		if v, _ := result["value"].(string); v != "" {
			return v, tokenID, nil
		}
	}
	// 少数情况下接口不回 value，退回页面读。
	return "", tokenID, fmt.Errorf("接口没返回 token 值：%s", cfAPIErr(parsed))
}

// cfTokenPermNames 读回某个账号 token 的权限组名称。
// 建完 token 必须核对一遍：CF 会接受「权限组 id 不属于这个账号」的组合，
// 建出来的 token 能用但权限是空的，面板查用量时才会报权限不足。
func cfTokenPermNames(ctx context.Context, b *cursorBrowser, accountID, tokenID string) ([]string, error) {
	if tokenID == "" {
		return nil, fmt.Errorf("没有 token id")
	}
	status, parsed, err := b.cfFetch(ctx, http.MethodGet,
		fmt.Sprintf("/api/v4/accounts/%s/tokens/%s", accountID, tokenID), nil)
	if err != nil {
		return nil, err
	}
	if status != 200 {
		return nil, fmt.Errorf("HTTP %d: %s", status, cfAPIErr(parsed))
	}
	result, _ := parsed["result"].(map[string]any)
	if result == nil {
		return nil, fmt.Errorf("token 详情为空")
	}
	// 权限组名字有可能直接带在返回里，没有就用 id 去权限组表里查名字。
	groups, _ := cfPermissionGroups(ctx, b, accountID)
	names := []string{}
	policies, _ := result["policies"].([]any)
	for _, p := range policies {
		pm, _ := p.(map[string]any)
		if pm == nil {
			continue
		}
		pgs, _ := pm["permission_groups"].([]any)
		for _, g := range pgs {
			gm, _ := g.(map[string]any)
			if gm == nil {
				continue
			}
			gid, _ := gm["id"].(string)
			gname, _ := gm["name"].(string)
			if gname == "" && gid != "" {
				gname = groups[gid]
			}
			if gname != "" {
				names = append(names, gname)
			} else if gid != "" {
				names = append(names, gid)
			}
		}
	}
	return names, nil
}

// cfStudioFindAccount 在 R2 面板里按 accountID 找到配置项 id。
func cfStudioFindAccount(base, key, accountID string) (string, error) {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	req, _ := http.NewRequest(http.MethodGet, base+"/api/v1/accounts", nil)
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var parsed map[string]any
	_ = json.Unmarshal(raw, &parsed)
	list, _ := parsed["accounts"].([]any)
	for _, it := range list {
		m, _ := it.(map[string]any)
		if m == nil {
			continue
		}
		if aid, _ := m["accountId"].(string); aid == accountID {
			if id, _ := m["id"].(string); id != "" {
				return id, nil
			}
		}
	}
	return "", fmt.Errorf("accountID %s 不在面板里", accountID)
}

// cfStudioPatchToken 把新的 apiToken 回填到面板的某个配置项。
func cfStudioPatchToken(base, key, id, token string) error {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	body, _ := json.Marshal(map[string]any{"apiToken": token})
	req, _ := http.NewRequest(http.MethodPatch,
		fmt.Sprintf("%s/api/v1/accounts/%s", base, id), strings.NewReader(string(body)))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, headOf(strings.TrimSpace(string(raw))))
	}
	return nil
}

// cfStudioUpsert 把一个账号写进面板。
// 面板的 POST 接口是「upsert」：同一个 accountId + bucket 再提交一次就是更新，
// 所以回填 apiToken 用一次 POST 就够了，
// 不用先 GET 列表找行号再 PATCH（面板对同一个 Key 的请求次数有限流，
// 多一次列表查询就可能撞上限）。
func cfStudioUpsert(base, key string, acc map[string]any) error {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	key = strings.TrimSpace(key)
	if base == "" || key == "" {
		return fmt.Errorf("没配 R2 Studio 地址或 key")
	}
	body, _ := json.Marshal(map[string]any{"accounts": []map[string]any{acc}})
	req, _ := http.NewRequest(http.MethodPost, base+"/api/v1/accounts", strings.NewReader(string(body)))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 60 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode >= 400 {
		if resp.StatusCode == http.StatusUnauthorized {
			return fmt.Errorf("面板拒绝了请求（HTTP 401）：Key 可能已被撤销，或短时间请求次数超了 —— 等一两分钟再试一次，或在面板重新生成 r2s_ Key")
		}
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, cfStudioErrDetail(raw))
	}
	return nil
}

func cfStudioImportBatch(cfg Config, base, key string) (int, int) {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	key = strings.TrimSpace(key)
	if base == "" || key == "" {
		fmt.Println("[cf-studio] 没配 R2 Studio 地址或 key")
		return 0, 0
	}
	credPath := filepath.Join(cfTestDir(cfg), "results", "cf-s3-credentials.txt")
	raw, err := os.ReadFile(credPath)
	if err != nil {
		fmt.Printf("[cf-studio] 读不到 %s: %v\n", credPath, err)
		return 0, 0
	}
	items := []map[string]any{}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		p := strings.Split(line, "----")
		if len(p) < 7 {
			continue
		}
		email := strings.TrimSpace(p[0])
		accountID := strings.TrimSpace(p[2])
		bucket := strings.TrimSpace(p[3])
		apiToken := strings.TrimSpace(p[4])
		ak := strings.TrimSpace(p[5])
		sk := strings.TrimSpace(p[6])
		if accountID == "" || bucket == "" || ak == "" || sk == "" {
			continue
		}
		// 封禁 / token 失效的账号先探一下，别把死记录塞进面板。
		if alive, why := cfR2AccountAlive(accountID, apiToken); !alive {
			fmt.Printf("[cf-studio] 跳过 %s：%s\n", email, why)
			continue
		}
		items = append(items, map[string]any{
			"name":            email,
			"accountId":       accountID,
			"bucket":          bucket,
			"accessKeyId":     ak,
			"secretAccessKey": sk,
			"apiToken":        apiToken,
			"publicBaseUrl":   fmt.Sprintf("https://pub-%s.r2.dev", accountID),
			"joinPool":        true,
			"verify":          true,
		})
	}
	if len(items) == 0 {
		fmt.Println("[cf-studio] 本地没有可入库的账号")
		return 0, 0
	}
	ok, fail := 0, 0
	// 接口一次最多 100 个，超了就分批。
	for start := 0; start < len(items); start += 100 {
		end := start + 100
		if end > len(items) {
			end = len(items)
		}
		chunk := items[start:end]
		body, _ := json.Marshal(map[string]any{"accounts": chunk})
		req, _ := http.NewRequest(http.MethodPost, base+"/api/v1/accounts", strings.NewReader(string(body)))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		resp, err := (&http.Client{Timeout: 90 * time.Second}).Do(req)
		if err != nil {
			fmt.Printf("[cf-studio] 批次 %d-%d 请求失败: %v\n", start+1, end, err)
			fail += len(chunk)
			continue
		}
		rawResp, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode >= 400 {
			if resp.StatusCode == http.StatusUnauthorized {
				fmt.Printf("[cf-studio] 面板拒绝了请求：API Key 无效或已被撤销（HTTP 401），请在面板里重新生成 r2s_ Key\n")
				fail += len(chunk)
				continue
			}
			fmt.Printf("[cf-studio] 批次 %d-%d HTTP %d: %s\n", start+1, end, resp.StatusCode, headOf(strings.TrimSpace(string(rawResp))))
			fail += len(chunk)
			continue
		}
		ok += len(chunk)
		fmt.Printf("[cf-studio] 批次 %d-%d 提交成功\n", start+1, end)
	}
	fmt.Printf("[cf-studio] 完成：成功 %d，失败 %d\n", ok, fail)
	return ok, fail
}

// cfBrowserProxyOverride CLI/GUI 单独指定 CF 浏览器代理。
var cfBrowserProxyOverride = ""

// cfForceDirect MINIMAX_CF_DIRECT=1 强制浏览器直连（测 CF 对家用 IP 的风控基线用）。
var cfForceDirect = os.Getenv("MINIMAX_CF_DIRECT") == "1"

func resolveCFBrowserProxy(cfg Config) string {
	if cfForceDirect {
		return ""
	}
	// 环境变量优先：单次测试可以换一个出口 IP
	//（CF 对部分 IP 会直接弹整页机器人拦截 "Performing security verification"）
	if v := os.Getenv("MINIMAX_CF_PROXY"); v != "" {
		return v
	}
	if cfBrowserProxyOverride != "" {
		return cfBrowserProxyOverride
	}
	return cfg.ProxyURL
}

// Execute 跑完整 CF 注册 + R2 开通。
func (f *CloudflareFlow) Execute(ctx context.Context, email, password string, fetchCode func(ctx context.Context, notBefore time.Time) (string, error)) (*CFResult, error) {
	password = cfEnsureStrong(password)
	res := &CFResult{Email: email, Password: password, CreatedAt: time.Now()}
	f.cfStep("启动浏览器，打开 Cloudflare 注册页")

	b, err := launchCursorBrowserEx(ctx, f.ChromePath, f.ProxyBridge, f.ProfileRoot,
		"https://"+cfDashboardHost+"/sign-up",
		[]string{"--lang=en-US"}, !f.FreshProfile, "")
	if err != nil {
		return res, fmt.Errorf("启动浏览器失败: %w", err)
	}
	defer func() {
		if !res.OK {
			f.cfStep("保存失败现场快照")
			f.cfSnapshot(ctx, b, "fail")
		}
		// 调试保持模式：先进控制台，浏览器不关、站点缓存也不清，
		// 这样可以直接对着现场截图分析，改完再继续下一步。
		if f.Hold {
			f.cfStep("调试保持模式：浏览器保持打开（quit 之后才会关闭并清缓存）")
			cfHoldConsole(ctx, b, f)
		}
		// 全流程（注册 → 邮箱激活 → R2 → 绑卡 → Studio 入库）做完后，才清一次站点缓存，
		// 让下一次从干净的注册页开始；中途不清，避免打断还没做完的操作。
		f.cfClearSiteData(ctx, b)
		f.cfStep("流程结束，已清理站点缓存")
		b.close()
	}()

	// 预热：先访问官方站点，让 Turnstile 在可信域上累积风控信任（热 profile 跨次保留）。
	// 只有复用同一个 profile 时才需要重置上一个账号的登录态（否则 /sign-up 会被直接
	// 重定向到 dashboard）；用全新 profile 的时候根本没有残留登录态，不用清。
	f.cfStep("预热 Cloudflare 官方站点（累积风控信任）")
	if !f.FreshProfile {
		f.cfStep("复用 profile，先重置 dashboard 登录态")
		f.cfClearSiteData(ctx, b)
	}
	if !f.FreshProfile {
		_, _ = b.evalJS(ctx, `
			(function(){
			  try {
			    var d = document.cookie.split(";");
			    for (var i=0;i<d.length;i++){ var n=d[i].split("=")[0]; document.cookie = n+"=;expires=Thu, 01 Jan 1970 00:00:00 GMT;path=/"; }
			  } catch(e){}
			})()
		`, false)
	}
	warmOK := true
	for _, u := range []string{
		"https://www.cloudflare.com/",
		"https://" + cfDashboardHost + "/",
	} {
		navCtx, navCancel := context.WithTimeout(ctx, 45*time.Second)
		_, nErr := b.sendWait(navCtx, "Page.navigate", map[string]any{"url": u})
		navCancel()
		if nErr != nil {
			warmOK = false
			break
		}
		time.Sleep(4 * time.Second)
	}
	_ = warmOK
	// 回到注册页
	_, _ = b.sendWait(ctx, "Page.navigate", map[string]any{"url": "https://" + cfDashboardHost + "/sign-up"})
	time.Sleep(4 * time.Second)
	// 复用 profile 时可能带着上一个账号的登录态，被重定向到 dashboard。
	// 这里确认一下：不在注册页就清干净再来一次。
	if !f.FreshProfile {
		for i := 0; i < 2; i++ {
			cur, _ := b.evalJS(ctx, "location.pathname + location.hostname", false)
			curStr, _ := cur.(string)
			if strings.Contains(curStr, "/sign-up") {
				break
			}
			f.cfStep("被重定向到 %s，清掉登录态后重试", curStr)
			f.cfClearSiteData(ctx, b)
			_, _ = b.sendWait(ctx, "Page.navigate", map[string]any{"url": "https://" + cfDashboardHost + "/sign-up"})
			time.Sleep(5 * time.Second)
		}
	}

	if err := f.cfInjectHelper(ctx, b); err != nil {
		return res, err
	}
	capDur := f.CaptchaWait
	if capDur <= 0 {
		capDur = 3 * time.Minute
	}

	// 首屏加载容错：SPA 卡 Loading / 代理卡住时，刷新页面再等，一共 3 轮
	loaded := false
	for round := 0; round < 3 && !loaded; round++ {
		err = cfWaitFor(ctx, b, 60*time.Second, "注册页加载", func() (bool, error) {
			st, sErr := b.cfState(ctx)
			return sErr == nil && st["hasEmail"] == true, nil
		})
		if err == nil {
			loaded = true
			break
		}
		if round < 2 {
			f.cfStep("首屏没出现邮箱框，刷新页面重试（第 %d 轮）", round+1)
			_, _ = b.evalJS(ctx, "location.reload()", false)
			time.Sleep(5 * time.Second)
		}
	}
	if !loaded {
		return res, fmt.Errorf("注册页未出现邮箱框: %w", err)
	}
	// 页面更新/跳转会把早先注入的助手函数撇掉：本次使用前确认一遍，不在就重新注入
	if fn, e2 := b.evalJS(ctx, "typeof window.__cfFocus", false); e2 == nil {
		if s, ok := fn.(string); !ok || s != "function" {
			if e3 := f.cfInjectHelper(ctx, b); e3 != nil {
				return res, e3
			}
		}
	}

	// 真人行为填表：JS 先保证值在位（风控对空框极敏感）→ 聚焦+逐字键盘打字（真人轨迹）→ 校验兜底
	typeInto := func(kind, value string) error {
		if _, e := b.evalJS(ctx, fmt.Sprintf("window.__cfSet(%q, %q)", kind, value), false); e != nil {
			f.cfStep("填 %s 时 JS 预置失败: %v", kind, e)
		}
		if v, e := b.evalJS(ctx, fmt.Sprintf("window.__cfFocus(%q)", kind), false); e == nil {
			if m, ok := v.(map[string]any); ok {
				x, _ := m["x"].(float64)
				y, _ := m["y"].(float64)
				if x > 2 && y > 2 {
					b.cfRealClick(ctx, x, y)
				}
			}
		}
		time.Sleep(250 * time.Millisecond)
		b.cfTypeText(ctx, value)
		time.Sleep(200 * time.Millisecond)
		// 兜底：值仍不在就再 JS 置一次
		b.evalJS(ctx, fmt.Sprintf("window.__cfSet(%q, %q)", kind, value), false)
		return nil
	}
	checkTerms := func() {
		// 同意条款复选框：真实鼠标点
		if pos, e := b.evalJS(ctx, "window.__cfTermsPos()", false); e == nil {
			if m, ok := pos.(map[string]any); ok {
				if x, _ := m["x"].(float64); x > 2 {
					b.cfRealClick(ctx, x, m["y"].(float64))
				}
			}
		}
		time.Sleep(350 * time.Millisecond)
	}
	// 填完必须回读校验：刷新重填时 React 还没挂好，填了也等于没填。
	formFilled := func() bool {
		v, e := b.evalJS(ctx, `(function(){
		  var em = document.querySelector('input[type="email"], input[name="email"]');
		  var pw = document.querySelector('input[type="password"], input[autocomplete="new-password"]');
		  return !!(em && em.value && em.value.indexOf('@') > 0 && pw && pw.value && pw.value.length >= 8);
		})()`, false)
		if e != nil {
			return false
		}
		ok, _ := v.(bool)
		return ok
	}
	fillForm := func() bool {
		// 等表单渲染出来（输入框存在）再填
		for i := 0; i < 12; i++ {
			v, e := b.evalJS(ctx, `(function(){
			  var em = document.querySelector('input[type="email"], input[name="email"]');
			  var pw = document.querySelector('input[type="password"], input[autocomplete="new-password"]');
			  return !!(em && pw);
			})()`, false)
			if e == nil {
				if ok, _ := v.(bool); ok {
					break
				}
			}
			if i == 11 {
				return false
			}
			time.Sleep(1 * time.Second)
		}
		if !formFilled() {
			_ = typeInto("email", email)
			_ = typeInto("password", password)
			checkTerms()
			time.Sleep(600 * time.Millisecond)
			if !formFilled() {
				// 再来一次（有时第一次打字落在没聚焦的框上）
				_ = typeInto("email", email)
				_ = typeInto("password", password)
				checkTerms()
				time.Sleep(600 * time.Millisecond)
			}
		}
		return formFilled()
	}
	if !fillForm() {
		return res, fmt.Errorf("注册表单填写失败（邮箱/密码没填上）")
	}

	// 人机验证卡在 “Verifying…” 出不来时，刷新页面重新填一次表单
	// （刷新后 Turnstile 会重新出一个挑战，通常就能过）。
	f.RefillForm = func(ctx context.Context) bool {
		f.cfStep("人机验证卡住，刷新注册页重新填写")
		_, _ = b.evalJS(ctx, "location.reload()", false)
		time.Sleep(6 * time.Second)
		if iErr := f.cfInjectHelper(ctx, b); iErr != nil {
			return false
		}
		if !fillForm() {
			f.cfStep("重新填写表单没填上，再试一次")
			time.Sleep(2 * time.Second)
			if !fillForm() {
				return false
			}
		}
		return true
	}

	// 注意：这里不点 “Sign up”。CF 的注册接口必须带有效的 Turnstile token，
	// token 没生成就提交，服务端一律回 “unable to sign up at this time”。
	// 提交动作统一放在 cfWaitChallengePass 里：先过验证，再提交。
	f.cfStep("等待 Turnstile 人机验证放行（通过后自动提交注册）")
	if err := f.cfWaitChallengePassUIA(ctx, b, capDur); err != nil {
		return res, err
	}

	// CF 有两种路径：
	//   a) 弹出验证码输入框 -> 需要从邮箱取码填进去
	//   b) 直接放行进入 dashboard（账号已建好）-> 不需要验证码
	// 这里等“验证码框出现”或“已进入 dashboard”二者之一，避免在 b 路径上死等验证码。
	needCode := false
	_ = cfWaitFor(ctx, b, 90*time.Second, "验证码框或 dashboard", func() (bool, error) {
		st, sErr := b.cfState(ctx)
		if sErr != nil {
			return false, nil
		}
		if st["hasCode"] == true {
			needCode = true
			return true, nil
		}
		if id, _ := st["accountID"].(string); id != "" {
			return true, nil
		}
		return false, nil
	})
	if needCode {
		f.cfStep("正在取邮箱验证码")
		code, codeErr := fetchCode(ctx, time.Now())
		if codeErr != nil {
			return res, fmt.Errorf("取邮箱验证码失败: %w", codeErr)
		}
		f.cfStep("收到验证码，填入")
		if mode, _ := b.evalJS(ctx, fmt.Sprintf("window.__cfFillCode(%q)", code), false); mode != "single" && mode != "boxes" {
			return res, fmt.Errorf("找不到验证码输入框")
		}
		time.Sleep(1 * time.Second)
		if s := b.cfClickWords(ctx, cfVerifyWords); s == "" {
			{
				_, _ = b.evalJS(ctx, "var el=document.activeElement; if(el) el.dispatchEvent(new KeyboardEvent('keydown',{key:'Enter',keyCode:13,bubbles:true}));", false)
			}
		}
	} else {
		f.cfStep("CF 已直接放行（无需验证码）")
	}
	// 账号在提交 Sign up 的那一刻就建好了，后面取码/激活/R2 出问题也不能把密码丢了。
	res.Registered = true
	f.saveNow(res)
	f.cfStep("账号已创建，邮箱与密码已落盘")
	f.cfStep("验证码已提交，等待邮箱验证通过")
	verified := false
	_ = cfWaitFor(ctx, b, 90*time.Second, "邮箱验证通过", func() (bool, error) {
		st, sErr := b.cfState(ctx)
		if sErr != nil {
			return false, nil
		}
		if id, _ := st["accountID"].(string); id != "" {
			verified = true
			return true, nil
		}
		if host, _ := st["host"].(string); host == cfDashboardHost {
			if txt, _ := st["text"].(string); !strings.Contains(txt, "Verify your email") &&
				!strings.Contains(txt, "verification code") {
				verified = true
				return true, nil
			}
		}
		return false, nil
	})
	if verified {
		res.EmailVerified = true
		res.EmailCodeVerified = true
		f.cfStep("邮箱验证已完成")
	}

	f.cfStep("进入入驻向导")
	accountID, err := f.cfWalkOnboarding(ctx, b)
	if err != nil {
		res.Registered = true
		f.saveNow(res)
		return res, err
	}
	res.AccountID = accountID
	res.Registered = true
	f.saveNow(res)
	f.cfStep("注册成功，accountID=%s", accountID)

	return f.finishPostAuth(ctx, b, res)
}

func (f *CloudflareFlow) finishPostAuth(ctx context.Context, b *cursorBrowser, res *CFResult) (*CFResult, error) {
	// 邮箱没激活的话，CF 会把 R2 页面用 “Verify your account” 整页挡住，
	// 所以先激活邮箱，再开 R2 / 绑卡。
	f.cfEnsureEmailActivated(ctx, b, res)

	if f.EnableR2 {
		if err := f.cfActivateR2(ctx, b, res.AccountID); err != nil {
			f.cfStep("R2 开通失败：%s（账号本身已注册成功）", err)
			res.Error = "R2: " + err.Error()
			return res, nil
		}
		res.R2Active = true

		bucket, bErr := f.cfCreateBucket(ctx, b, res.AccountID)
		if bErr != nil {
			res.Error = res.Error + " bucket: " + bErr.Error()
			f.cfStep("建 bucket 失败：%s", bErr)
			return res, nil
		}
		res.Bucket = bucket
		f.cfStep("bucket 已建：%s", bucket)

		if tok, ak, sk, tErr := f.cfCreateS3Token(ctx, b, res.AccountID, bucket); tErr == nil {
			res.AccessKeyID = ak
			res.SecretAccessKey = sk
			res.PublicBaseURL = fmt.Sprintf("https://pub-%s.r2.dev", res.AccountID)
			f.cfStep("R2 S3 token 已建：CF token %s… / AK %s…", headOf(tok), headOf(ak))
			// 面板的「用量查询」用的是 apiToken，它必须有 Account Analytics: Read 权限；
			// 界面建的 S3 token 只有对象读写权限，所以另外补一个用量 token 顶上。
			if usageTok, uErr := f.cfCreateUsageToken(ctx, b, res.AccountID); uErr == nil {
				res.ApiToken = usageTok
				f.cfStep("用量查询 token 已建：%s…（含 Account Analytics 读权限）", headOf(usageTok))
			} else {
				// 补建失败就退回 S3 token，至少对象读写是通的。
				res.ApiToken = tok
				f.cfStep("用量查询 token 建失败（%v），暂时沿用 S3 token —— 面板「用量查询」会报权限不足，需用 -cf-token 重建带 Account Analytics 的 token", uErr)
			}
			// 凭据拿到了就立刻落盘：
			// 后面绑卡 / 入库都可能失败，不落盘的话这次开通的成果就丢了，
			// 而且早期那次 saveNow 写的空值会把它覆盖掉。
			f.saveNow(res)
		} else {
			res.Error = res.Error + " token: " + tErr.Error()
			f.cfStep("建 R2 token 失败：%s", tErr)
		}
	}

	// 绑卡放在最后做：R2 购买表单本身就会收卡，
	// 先绑卡反而会让 R2 表单变成“用已存卡”那条分支，多一层不确定性。
	// 这里只是补一个已保存的支付方式，尽力而为，失败不阻断。
	if f.BindCard {
		if cErr := f.cfBindCard(ctx, b, res.AccountID); cErr == nil {
			res.CardBound = true
			f.cfStep("绑卡成功")
		} else {
			f.cfStep("绑卡未完成：%s（不影响账号注册结果）", cErr)
		}
	}

	// 没拿到 bucket / AK 就不往面板塞空凭据：
	// 只注册模式下账号还等着后面补 R2，提前入库会造出一堆坏记录。
	if res.Bucket != "" && res.AccessKeyID != "" {
		if sErr := f.cfStudioImport(res); sErr != nil {
			f.cfStep("R2 Studio 入库失败：%s", sErr)
		} else if res.StudioImported {
			f.cfStep("已写入 R2 Studio")
		}
	}
	f.saveNow(res)

	res.OK = true
	// 注意：这里不清站点缓存。缓存统一由 Execute 收尾时清一次，
	// 保证 R2 / 绑卡 / Studio 入库这些后续操作不受影响。
	return res, nil
}

// cfSnapshot 保留当前页面现场（HTML+截图），排查“卡在哪”用。
func (f *CloudflareFlow) cfSnapshot(ctx context.Context, b *cursorBrowser, tag string) {
	if b == nil || b.conn == nil || f.SnapshotDir == "" {
		return
	}
	_ = os.MkdirAll(f.SnapshotDir, 0o755)
	ts := time.Now().Format("150405")
	if html, hErr := b.evalJS(ctx, "document.body ? document.body.innerHTML : document.documentElement.outerHTML", false); hErr == nil {
		s, _ := html.(string)
		if len(s) > 400000 {
			s = s[:400000]
		}
		_ = os.WriteFile(filepath.Join(f.SnapshotDir, fmt.Sprintf("%s-%s.html", ts, tag)), []byte(s), 0o600)
	}
	// 探针：定位 "human" 文字父链 + 后续兄弟 + 影子 DOM iframe，弄清真实可点目标
	if probe, pErr := b.evalJS(ctx, `(function(){
	  function collectShadow(root, out){
	    root.querySelectorAll('*').forEach(function(el){
	      if (el.shadowRoot) {
	        try { el.shadowRoot.querySelectorAll('iframe').forEach(function(f){ out.iframeShadows.push((f.src||'').slice(0,90)); }); } catch(e){}
	        collectShadow(el.shadowRoot, out);
	      }
	    });
	  }
	  var human = null;
	  var all = document.body.querySelectorAll('span,div,label,p,h1,h2,h3');
	  for (var i=0;i<all.length;i++){
	    var t=(all[i].textContent||'').trim();
	    if (t && t.length<40 && /let us know you are human|verify you are human/i.test(t)){ human=all[i]; break; }
	  }
	  var out = {
	    iframes: Array.prototype.slice.call(document.querySelectorAll('iframe')).map(function(f){ var r=f.getBoundingClientRect(); return { src:(f.src||'').slice(0,90), x:Math.round(r.x), y:Math.round(r.y), w:Math.round(r.width), h:Math.round(r.height), vis:!!(r.width>0&&r.height>0) }; }),
	    iframeShadows: [],
	    docH: document.body ? document.body.scrollHeight : 0,
	    winH: window.innerHeight,
	    scrollY: window.scrollY,
	    humanTag: human ? human.tagName : null,
	    humanParent: human && human.parentElement ? (human.parentElement.outerHTML||'').slice(0,700) : null,
	    nextSibling: human && human.parentElement && human.parentElement.nextElementSibling ? ((human.parentElement.nextElementSibling.outerHTML||'').slice(0,700)) : null,
	    bottomEls: Array.prototype.slice.call(document.body.querySelectorAll('div,button,iframe')).map(function(e){ var r=e.getBoundingClientRect(); return { tag:e.tagName, cls:String(e.className).slice(0,50), x:Math.round(r.x), y:Math.round(r.y), w:Math.round(r.width), h:Math.round(r.height) }; }).filter(function(o){ return o.h>40 && o.w>40 && o.y>600; }).slice(-20)
	  };
	  collectShadow(document, out);
	  return out;
	})()`, false); pErr == nil {
		raw, _ := json.Marshal(probe)
		_ = os.WriteFile(filepath.Join(f.SnapshotDir, fmt.Sprintf("%s-%s.probe.json", ts, tag)), raw, 0o600)
	}
	b.send("Page.enable", nil)
	out, sErr := b.sendWait(ctx, "Page.captureScreenshot", map[string]any{"format": "png"})
	if sErr == nil {
		if data, ok := out["result"].(map[string]any); ok {
			if b64, ok := data["data"].(string); ok {
				if png, dErr := base64.StdEncoding.DecodeString(b64); dErr == nil {
					_ = os.WriteFile(filepath.Join(f.SnapshotDir, fmt.Sprintf("%s-%s.png", ts, tag)), png, 0o600)
				}
			}
		}
	}
}

// cfEnsureStrong 保证密码满足 Cloudflare 要求：>=8 位、含数字、含特殊字符、无首尾空格。
func cfEnsureStrong(pw string) string {
	pw = strings.TrimSpace(pw)
	if len(pw) < 8 {
		pw = pw + randomAlnum(8-len(pw))
	}
	hasDigit := false
	hasSpecial := false
	for _, r := range pw {
		if r >= '0' && r <= '9' {
			hasDigit = true
		}
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			hasSpecial = true
		}
	}
	if !hasDigit {
		pw += "7"
	}
	if !hasSpecial {
		pw += "!"
	}
	return pw
}

func cfTestDir(cfg Config) string {
	return filepath.Join(cfg.OutputDir, "cloudflare")
}

func saveCFResult(cfg Config, res *CFResult) {
	dir := filepath.Join(cfTestDir(cfg), "results")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return
	}
	name := fmt.Sprintf("%d-%s.json", res.CreatedAt.Unix(), res.Email)
	data, _ := json.MarshalIndent(res, "", "  ")
	_ = os.WriteFile(filepath.Join(dir, name), data, 0o600)
	csv := filepath.Join(dir, "cf-accounts.csv")
	// 密码必须写明文：掩码过的密码拿去登录是不行的，账号密码要及时可用。
	line := fmt.Sprintf("%s,%s,%s,%s,%s,%s,%s,%s,%s,%s,%s,%s,%s\n",
		res.Email, res.Password, res.AccountID, res.Bucket, res.PublicBaseURL,
		res.ApiToken, res.AccessKeyID, res.SecretAccessKey,
		strconv.FormatBool(res.R2Active), strconv.FormatBool(res.CardBound),
		strconv.FormatBool(res.EmailCodeVerified), res.ActivationState,
		res.CreatedAt.Format("2006-01-02 15:04"))
	// 同一个邮箱会被保存多次（注册成功一次、R2 完成后一次、激活后一次），
	// 这里按邮箱去重后整表重写，避免出现一堆重复行。
	rows := readCFAccountsCSV(csv, ",")
	// 后一次保存如果字段是空的，不能把前面已经拿到的凭据冲掉：
	// 流程早期（还没开 R2）会先存一份空 bucket 的记录。
	if old, ok := rows[res.Email]; ok && old != "" {
		line = cfMergeCSVRow(old, line, ",")
	}
	rows[res.Email] = strings.TrimRight(line, "\n")
	writeCFAccountsCSV(csv, rows)
	// 再写一份方便直接复制的四段式账号文件：邮箱----密码----accountID----bucket
	txt := filepath.Join(dir, "cf-accounts.txt")
	trows := readCFAccountsCSV(txt, "----")
	tline := fmt.Sprintf("%s----%s----%s----%s",
		res.Email, res.Password, res.AccountID, res.Bucket)
	if old, ok := trows[res.Email]; ok && old != "" {
		tline = cfMergeCSVRow(old, tline, "----")
	}
	trows[res.Email] = tline
	writeCFAccountsCSV(txt, trows)
	// 再写一份带 S3 密钥的完整凭据表，拿来直接配 R2 客户端。
	cred := filepath.Join(dir, "cf-s3-credentials.txt")
	crows := readCFAccountsCSV(cred, "----")
	cline := fmt.Sprintf("%s----%s----%s----%s----%s----%s----%s----https://%s.r2.cloudflarestorage.com",
		res.Email, res.Password, res.AccountID, res.Bucket,
		res.ApiToken, res.AccessKeyID, res.SecretAccessKey, res.AccountID)
	if old, ok := crows[res.Email]; ok && old != "" {
		cline = cfMergeCSVRow(old, cline, "----")
	}
	crows[res.Email] = cline
	writeCFAccountsCSV(cred, crows)
}

// cfMergeCSVRow 合并两行同格式记录：新行里为空的字段沿用旧行已有的值。
// 用于避免「流程早期存的空值」覆盖掉「后面拿到的真实凭据」。
func cfMergeCSVRow(old, newRow, sep string) string {
	of := strings.Split(old, sep)
	nf := strings.Split(newRow, sep)
	if len(of) != len(nf) {
		return newRow
	}
	for i := range nf {
		if strings.TrimSpace(nf[i]) == "" && strings.TrimSpace(of[i]) != "" {
			nf[i] = of[i]
		}
	}
	return strings.Join(nf, sep)
}

// headOf 取字符串前 8 位做日志展示，避免把整串密钥打进日志。
func headOf(s string) string {
	if len(s) <= 8 {
		return s
	}
	return s[:8]
}

// sanitizeProfileName 把邮箱转成能当目录名的字符串（按账号隔离 profile 用）。
func sanitizeProfileName(s string) string {
	var b strings.Builder
	seenDot := false
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
			seenDot = false
		case r == '.' && !seenDot:
			b.WriteString("_at_")
			seenDot = true
		default:
			b.WriteRune('_')
		}
	}
	out := b.String()
	if len(out) > 60 {
		out = out[:60]
	}
	if out == "" {
		out = "acct"
	}
	return out
}

// readCFAccountsCSV 读回已保存的账号表（键为邮箱）。
func readCFAccountsCSV(path, sep string) map[string]string {
	rows := map[string]string{}
	raw, err := os.ReadFile(path)
	if err != nil {
		return rows
	}
	for _, l := range strings.Split(string(raw), "\n") {
		l = strings.TrimSpace(l)
		if l == "" {
			continue
		}
		key := l
		if i := strings.Index(l, sep); i > 0 {
			key = l[:i]
		}
		rows[key] = l
	}
	return rows
}

// writeCFAccountsCSV 整表重写账号表。
func writeCFAccountsCSV(path string, rows map[string]string) {
	keys := make([]string, 0, len(rows))
	for k := range rows {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var sb strings.Builder
	for _, k := range keys {
		sb.WriteString(rows[k])
		sb.WriteString("\n")
	}
	_ = os.WriteFile(path, []byte(sb.String()), 0o600)
}

func maybeMask(s string) string {
	if len(s) <= 8 {
		return s
	}
	return s[:8] + "…"
}
