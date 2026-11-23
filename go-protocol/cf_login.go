package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// cfHasTwoFactor 看当前是不是 CF 的邮箱二次验证页（/two-factor）。
func cfHasTwoFactor(ctx context.Context, b *cursorBrowser) bool {
	v, err := b.evalJS(ctx,
		"(function(){var el=document.querySelector('input[name=\"twofactor_token\"]');"+
			"if(!el)return false;var r=el.getBoundingClientRect();return r.width>0&&r.height>0;})()",
		false)
	if err != nil {
		return false
	}
	ok, _ := v.(bool)
	return ok
}

// cfSkipTwoFactorInterstitial 处理 CF 登录后弹的「开启两步验证」引导页。
//
// 页面路径是 /two-factor-interstitial，内容是
// “Let's make your profile extra secure … Set up two-factor authentication / Skip for now”。
// 它不是人机验证，但同样会挡住后续流程：
// 不点 “Skip for now” 的话，登录流程会一直等在那页，最后报「需要人工过人机验证」。
func cfSkipTwoFactorInterstitial(ctx context.Context, b *cursorBrowser) bool {
	v, err := b.evalJS(ctx, `(function(){
  if (String(location.pathname||'').indexOf('two-factor-interstitial') < 0) { return false; }
  var all = Array.prototype.slice.call(document.querySelectorAll('button, a[role="button"], [role="button"]'));
  for (var i=0;i<all.length;i++){
    var t = ((all[i].innerText||all[i].textContent||'')).trim().toLowerCase();
    if (t === 'skip for now' || t === 'skip' || t === 'not now' || t === 'later') {
      all[i].click();
      return true;
    }
  }
  return false;
})()`, false)
	if err != nil {
		return false
	}
	ok, _ := v.(bool)
	return ok
}

// cfResendVerificationEmail 在 “Verify your email address” 挡板上点一下
// “Resend verification email / Resend email”，让 CF 重发一封激活邮件。
//
// 场景：账号注册成功了，但当初的激活邮件没点 / 点晚了，
// 续跑时 R2 页面停在 /r2/verify-email，什么按钮都找不到。
// 这时候必须先重发邮件再点链接，否则永远开不了 R2。
func cfResendVerificationEmail(ctx context.Context, b *cursorBrowser) bool {
	v, err := b.evalJS(ctx, `(function(){
  var all = Array.prototype.slice.call(document.querySelectorAll('button, a[role="button"], [role="button"]'));
  for (var i=0;i<all.length;i++){
    var t = ((all[i].innerText||all[i].textContent||'')).trim().toLowerCase();
    if (t.indexOf('resend') >= 0) {
      try { all[i].scrollIntoView({block:'center'}); } catch(e) {}
      all[i].click();
      return true;
    }
  }
  return false;
})()`, false)
	if err != nil {
		return false
	}
	ok, _ := v.(bool)
	return ok
}

// cfPageSummary 打印当前页面的 URL / 标题 / 可见按钮 / 正文开头，用来判断页面到底渲染成什么样。
func cfPageSummary(ctx context.Context, b *cursorBrowser) string {
	v, err := b.evalJS(ctx, `(function(){
  var btns = Array.prototype.slice.call(document.querySelectorAll('button, a[role="button"], [role="button"]'))
    .filter(function(e){ var r=e.getBoundingClientRect(); return r.width>0&&r.height>0; })
    .map(function(e){ return ((e.innerText||e.value||e.textContent||'').trim().slice(0,40)); })
    .filter(function(t){ return t.length>0; }).slice(0, 20);
  var body = (document.body && (document.body.innerText||'')) || '';
  return JSON.stringify({
    url: location.href,
    title: document.title,
    buttons: btns,
    text: body.replace(/\s+/g,' ').slice(0, 800)
  });
})()`, false)
	if err != nil {
		return "(取页面概要失败: " + err.Error() + ")"
	}
	s, _ := v.(string)
	return s
}

// cfPageIsLoginForm 看当前是不是还停在登录表单（邮箱 + 密码）。
func cfPageIsLoginForm(ctx context.Context, b *cursorBrowser) bool {
	v, err := b.evalJS(ctx,
		"(function(){try{var s=window.__cfState();return !!(s&&s.hasEmail&&s.hasPassword);}catch(e){return false;}})()",
		false)
	if err != nil {
		return false
	}
	ok, _ := v.(bool)
	return ok
}

// cfFillTwoFactor 把 7 位邮箱验证码填进二次验证框并回车。
func cfFillTwoFactor(ctx context.Context, b *cursorBrowser, code string) bool {
	sel := "input[name=\"twofactor_token\"]"
	if !cfTypeRealSel(ctx, b, sel, code) {
		return false
	}
	time.Sleep(300 * time.Millisecond)
	cfPressEnter(ctx, b)
	return true
}

// cfSevenDigitPatterns 是 CF 邮箱二次验证码（7 位）的几种写法。
//
// CF 的 2FA 邮件正文固定是：
//
//	"Enter this code on the challenge page to continue: 0838199"
var cfSevenDigitPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)challenge page to continue[:\s]*(\d{7})\b`),
	regexp.MustCompile(`(?i)verification code(?: is)?[:\s]*(\d{7})\b`),
	regexp.MustCompile(`(?i)\bcode\b[^0-9]{0,40}(\d{7})\b`),
	regexp.MustCompile(`(?i)(\d{7})\b`),
}

// cfSpaceDigits 把「1 234 567」这种被空格拆开的数字拼回去。
var cfSpaceDigits = regexp.MustCompile(`(?:\d\s){6}\d`)

// cfPollLoginCode 取 CF 登录二次验证用的 7 位邮箱验证码。
//
// CF 的登录二次验证码是 7 位（和 MiniMax/Cursor 的 6 位不一样），
// 所以这里单独写一套匹配规则，只认 Cloudflare 发来的邮件。
//
// 重要：notBefore 要卡死在「这次登录点击」之后。之前不卡时间，
// 会把上一次登录留下的旧邮件当成这次的验证码，CF 直接回
// “The provided authentication code does not match”。
func cfPollLoginCode(ctx context.Context, client *http.Client, acc *HotmailAccount,
	notBefore time.Time, timeout time.Duration) ([]string, error) {
	if acc == nil {
		return nil, fmt.Errorf("没有邮箱账号，无法取验证码")
	}
	accessToken, err := RefreshHotmailToken(ctx, client, acc)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(timeout)
	notBeforeUTC := notBefore.UTC().Add(-15 * time.Second)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet,
			hotmailGraphAPI+"/me/messages?$top=15&$select=subject,bodyPreview,body,receivedDateTime,from&$orderby=receivedDateTime%20desc",
			nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+accessToken)
		resp, err := client.Do(req)
		if err == nil {
			raw, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode == 401 {
				if tok, rerr := RefreshHotmailToken(ctx, client, acc); rerr == nil {
					accessToken = tok
				}
			} else if resp.StatusCode == 200 {
				var list struct {
					Value []struct {
						Subject          string `json:"subject"`
						BodyPreview      string `json:"bodyPreview"`
						ReceivedDateTime string `json:"receivedDateTime"`
						From             struct {
							EmailAddress struct {
								Address string `json:"address"`
							} `json:"emailAddress"`
						} `json:"from"`
						Body struct {
							Content string `json:"content"`
						} `json:"body"`
					} `json:"value"`
				}
				if json.Unmarshal(raw, &list) == nil {
					for _, msg := range list.Value {
						sender := strings.ToLower(msg.From.EmailAddress.Address)
						subject := strings.ToLower(msg.Subject)
						if !strings.Contains(sender, "cloudflare") && !strings.Contains(subject, "cloudflare") {
							continue
						}
						if !notBeforeUTC.IsZero() && msg.ReceivedDateTime != "" {
							received, perr := time.Parse(time.RFC3339, msg.ReceivedDateTime)
							if perr == nil && received.Before(notBeforeUTC) {
								continue
							}
						}
						text := cleanMailBody(msg.Body.Content)
						if codes := cfExtractSevenDigits(text); len(codes) > 0 {
							return codes, nil
						}
						if codes := cfExtractSevenDigits(msg.Subject + " " + msg.BodyPreview); len(codes) > 0 {
							return codes, nil
						}
					}
				}
			}
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(4 * time.Second):
		}
	}
	return nil, fmt.Errorf("Hotmail Graph 轮询超时，未收到 %s 的 CF 登录验证码", acc.Email)
}

// cfExtractSevenDigits 从邮件正文里抠出所有 7 位验证码候选（按可信度排序）。
func cfExtractSevenDigits(text string) []string {
	var out []string
	seen := map[string]bool{}
	if m := cfSpaceDigits.FindString(text); m != "" {
		digits := strings.Map(func(r rune) rune {
			if r >= '0' && r <= '9' {
				return r
			}
			return -1
		}, m)
		if len(digits) == 7 && !seen[digits] {
			seen[digits] = true
			out = append(out, digits)
		}
	}
	for _, re := range cfSevenDigitPatterns {
		for _, m := range re.FindAllStringSubmatch(text, -1) {
			if len(m) > 1 && len(m[1]) == 7 && !seen[m[1]] {
				seen[m[1]] = true
				out = append(out, m[1])
			}
		}
	}
	return out
}

// cfProbeJS 是一份「诊断探针」：挂在 CF 登录页上，把所有网络请求、表单提交、
// 按钮点击、JS 报错都记下来。之前登录点了没反应但不知道为什么，就是靠它定位的。
const cfProbeJS = `
(function () {
  if (window.__cfProbeOn) { return 'already'; }
  window.__cfProbeOn = true;
  window.__cfProbe = [];
  function log(s) { try { window.__cfProbe.push(String(s)); } catch (e) {} }
  window.__cfProbeDump = function () { return (window.__cfProbe || []).slice(-80).join('\n'); };
  try {
    var of = window.fetch;
    window.fetch = function (input, init) {
      var u = (typeof input === 'string') ? input : (input && input.url);
      var m = (init && init.method) || 'GET';
      var rb = '';
      try { if (init && init.body && typeof init.body === 'string') { rb = init.body.slice(0, 200); } } catch (e) {}
      log('FETCH ' + m + ' ' + u + (rb ? (' body=' + rb) : ''));
      var p = of.apply(this, arguments);
      return p.then(function (r) {
        log('  RESP ' + r.status + ' ' + u);
        try {
          var c = r.clone();
          c.text().then(function (t) {
            log('  BODY ' + r.status + ' ' + u + ' :: ' + t.slice(0, 400).replace(/\s+/g, ' '));
          });
        } catch (e) {}
        return r;
      }, function (e) {
        log('  FETCH-ERR ' + u + ' ' + String(e));
        throw e;
      });
    };
  } catch (e) { log('fetch-hook-failed ' + e); }
  try {
    var oo = XMLHttpRequest.prototype.open;
    XMLHttpRequest.prototype.open = function (method, url) {
      try { log('XHR ' + method + ' ' + url); } catch (e) {}
      return oo.apply(this, arguments);
    };
  } catch (e) {}
  document.addEventListener('submit', function (e) {
    try {
      var f = e.target;
      var vals = {};
      var els = f.querySelectorAll('input,select');
      for (var i = 0; i < els.length; i++) {
        var n = els[i].name || els[i].id || els[i].type;
        vals[n] = (els[i].value || '').slice(0, 40);
      }
      log('SUBMIT action=' + f.action + ' method=' + f.method + ' vals=' + JSON.stringify(vals));
    } catch (e) { log('SUBMIT-ERR ' + e); }
  }, true);
  document.addEventListener('click', function (e) {
    try {
      var t = e.target;
      if (!t) { return; }
      if (t.tagName === 'BUTTON' || t.tagName === 'INPUT' || t.getAttribute('role') === 'button') {
        var txt = (t.innerText || t.value || t.textContent || '').trim().slice(0, 30);
        log('CLICK ' + t.tagName + ' "' + txt + '" trusted=' + e.isTrusted +
            ' type=' + (t.getAttribute('type') || '-') + ' disabled=' + (t.disabled === undefined ? '-' : t.disabled));
      }
    } catch (e) {}
  }, true);
  window.addEventListener('error', function (e) { log('JS-ERROR ' + e.message); });
  window.addEventListener('unhandledrejection', function (e) { log('PROMISE-REJECT ' + String(e.reason).slice(0, 200)); });
  return 'on';
})()
`

// cfPoolFindAccount 按邮箱从号池里找账号（不领取、不改状态）。
func cfPoolFindAccount(path, email string) *HotmailAccount {
	pool, err := LoadHotmailPool(path)
	if err != nil {
		return nil
	}
	target := strings.ToLower(strings.TrimSpace(email))
	for i := range pool.Accounts {
		if strings.ToLower(strings.TrimSpace(pool.Accounts[i].Email)) == target {
			acc := pool.Accounts[i]
			return &acc
		}
	}
	return nil
}

// cfSessionLoggedIn 看当前页面是不是已经在 dashboard 里（URL 里带 accountID）。
func cfSessionLoggedIn(ctx context.Context, b *cursorBrowser) string {
	v, err := b.evalJS(ctx,
		"(function(){var m=(location.href||'').match(/dash\\.cloudflare\\.com\\/([0-9a-f]{32})/);return m?m[1]:'';})()",
		false)
	if err != nil {
		return ""
	}
	s, _ := v.(string)
	return s
}

// cfLoginViaVerifyLink 不走密码登录表单，改用「同一个账号的激活邮件链接」换取 dashboard 会话。
//
// 背景：CF 的登录表单点 Sign in 前会打 /api/v4/captcha/challenge，人机验证过不去就静默失败；
// 而激活链接 GET 一下就能完成校验并直接进 dashboard，同一个账号、同一份 cookie，
// 调试时不用重复注册、也不消耗号池里的新账号。
func cfLoginViaVerifyLink(ctx context.Context, f *CloudflareFlow, b *cursorBrowser, cfg Config, email string) error {
	acc := cfPoolFindAccount(cfg.HotmailPool, email)
	if acc == nil {
		return fmt.Errorf("号池里找不到 %s，无法用邮件链接登录", email)
	}
	if strings.TrimSpace(acc.RefreshToken) == "" {
		return fmt.Errorf("%s 在号池里没有 refreshToken，无法取邮件", email)
	}
	client := &http.Client{Timeout: 30 * time.Second}
	fmt.Println("[cf-resume] 从邮箱找 Cloudflare 激活链接…")
	// 优先用 email-verification 链接（注册时发的那封）。
	// 没有的话，退而求其次用登录验证邮件里的链接
	// （CF 的二次验证邮件里也有一个 dashboard 链接，点它同样能建立会话，
	//  这样就不用依赖 7 位验证码了）。
	link, err := PollHotmailLinkMatch(ctx, client, acc, time.Now().Add(-120*24*time.Hour),
		60*time.Second, "cloudflare", []string{"dash.cloudflare.com/email-verification"})
	if err != nil || strings.TrimSpace(link) == "" {
		link, err = PollHotmailLinkMatch(ctx, client, acc, time.Now().Add(-120*24*time.Hour),
			60*time.Second, "cloudflare", []string{"dash.cloudflare.com"})
	}
	if err != nil {
		return fmt.Errorf("取激活邮件失败: %w", err)
	}
	if strings.TrimSpace(link) == "" {
		return fmt.Errorf("邮箱里没找到 Cloudflare 激活链接")
	}
	fmt.Println("[cf-resume] 打开激活链接建立会话…")
	if !f.cfOpenVerifyLink(ctx, b, link) {
		return fmt.Errorf("激活链接没通过验证")
	}
	// 激活页处理完后回到 dashboard，确认拿到会话
	_, _ = b.evalJS(ctx, fmt.Sprintf("window.location.href = \"https://%s/\"", cfDashboardHost), false)
	for i := 0; i < 20; i++ {
		time.Sleep(2 * time.Second)
		if id := cfSessionLoggedIn(ctx, b); id != "" {
			fmt.Printf("[cf-resume] 已建立会话 account=%s\n", id)
			return nil
		}
	}
	return fmt.Errorf("激活链接打开后仍没拿到 dashboard 会话")
}
