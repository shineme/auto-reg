package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"time"
)

// cfLookupSavedAccount 从已保存的账号表里取密码和 accountID。
func cfLookupSavedAccount(cfg Config, email string) (string, string) {
	txt := filepath.Join(cfTestDir(cfg), "results", "cf-accounts.txt")
	line, ok := readCFAccountsCSV(txt, "----")[email]
	if !ok {
		return "", ""
	}
	parts := strings.Split(line, "----")
	if len(parts) < 3 {
		return "", ""
	}
	return parts[1], parts[2]
}

// cfPrintExitIP 打印浏览器实际会用到的出口 IP。
func cfPrintExitIP(bridgeAddr string) {
	client := &http.Client{Timeout: 25 * time.Second}
	if strings.TrimSpace(bridgeAddr) != "" {
		if u, err := url.Parse(bridgeAddr); err == nil {
			client.Transport = &http.Transport{Proxy: http.ProxyURL(u)}
		}
	}
	resp, err := client.Get("https://www.cloudflare.com/cdn-cgi/trace")
	if err != nil {
		fmt.Printf("[cf] 出口 IP 自检失败: %v\n", err)
		return
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	ip, loc := "", ""
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "ip="):
			ip = strings.TrimPrefix(line, "ip=")
		case strings.HasPrefix(line, "loc="):
			loc = strings.TrimPrefix(line, "loc=")
		}
	}
	fmt.Printf("[cf] 出口 IP 自检: %s (loc=%s)\n", ip, loc)
}

// cfDumpPageState 把当前页面的关键信息 dump 出来（地址 / 按钮 / 正文），排查用。
func cfDumpPageState(ctx context.Context, b *cursorBrowser) string {
	var sb strings.Builder
	if v, err := b.evalJS(ctx, "location.href", false); err == nil {
		s, _ := v.(string)
		sb.WriteString("URL: " + s + "\n")
	}
	if v, err := b.evalJS(ctx, `(function(){
  var bs = Array.prototype.slice.call(document.querySelectorAll('button, a[role="button"], [role="button"], input[type="submit"]'))
    .map(function(e){ return ((e.innerText||e.value||e.textContent||'')).trim().slice(0,40); })
    .filter(function(t){ return t.length>0; });
  var ins = Array.prototype.slice.call(document.querySelectorAll('input')).map(function(e){
    return { type:e.type||'', name:e.name||'', id:e.id||'', valLen:(e.value||'').length };
  });
  var body = (document.body && (document.body.innerText||'')) || '';
  var turn = !!document.querySelector('.cf-turnstile, iframe[src*="challenges.cloudflare.com"]');
  return JSON.stringify({buttons: bs.slice(0,20), inputs: ins.slice(0,12), turnstile: turn, text: body.replace(/\s+/g,' ').slice(0,600)});
})()`, false); err == nil {
		s, _ := v.(string)
		sb.WriteString(s)
		sb.WriteString("\n")
	}
	return sb.String()
}

// cfClickLoginButton 在登录页里点按钮（JS 点击，用于切换模式）。
func cfClickLoginButton(ctx context.Context, b *cursorBrowser, want string) string {
	expr := fmt.Sprintf(`(function(want){
  var all = Array.prototype.slice.call(document.querySelectorAll('button, input[type="submit"], a[role="button"], [role="button"]'));
  var skip = /sso|google|apple|github|cookie|english|sign up|create account/i;
  for (var i=0;i<all.length;i++){
    var el = all[i];
    var t = ((el.innerText||el.value||el.textContent||'')).trim();
    if (!t) continue;
    var low = t.toLowerCase();
    if (want) {
      if (low.indexOf(want.toLowerCase()) >= 0) { el.click(); return t; }
      continue;
    }
    if (skip.test(t)) continue;
    if (/log in|sign in|continue|submit|next/i.test(low)) { el.click(); return t; }
  }
  return '';
})(%q)`, want)
	v, err := b.evalJS(ctx, expr, false)
	if err != nil {
		return ""
	}
	s, _ := v.(string)
	return s
}

// cfTypeReal 用 CDP 的 Input.insertText 往指定输入框里打真实字符。
func cfTypeReal(ctx context.Context, b *cursorBrowser, kind, text string) bool {
	sel := "input[type=\"email\"], input[name=\"email\"]"
	if kind == "password" {
		sel = "input[type=\"password\"]"
	}
	return cfTypeRealSel(ctx, b, sel, text)
}

// cfTypeRealSel 用 CDP 的 Input.insertText 往指定选择器的输入框里打真实字符。
func cfTypeRealSel(ctx context.Context, b *cursorBrowser, sel, text string) bool {
	v, err := b.evalJS(ctx, fmt.Sprintf("(function(){var el=document.querySelector(%q);if(!el)return false;el.focus();try{el.select&&el.select();}catch(e){}return document.activeElement===el;})()", sel), false)
	if err != nil {
		return false
	}
	if ok, _ := v.(bool); !ok {
		return false
	}
	// Ctrl+A 全选后输入，覆盖旧内容
	_, _ = b.sendWait(ctx, "Input.dispatchKeyEvent", map[string]any{
		"type": "keyDown", "key": "a", "code": "KeyA",
		"modifiers": 2, "windowsVirtualKeyCode": 65,
	})
	_, _ = b.sendWait(ctx, "Input.dispatchKeyEvent", map[string]any{
		"type": "keyUp", "key": "a", "code": "KeyA",
		"modifiers": 2, "windowsVirtualKeyCode": 65,
	})
	time.Sleep(150 * time.Millisecond)
	if _, err := b.sendWait(ctx, "Input.insertText", map[string]any{"text": text}); err != nil {
		return false
	}
	return true
}

// cfClickRealButton 用真实鼠标事件点击匹配文本的按钮。
func cfClickRealButton(ctx context.Context, b *cursorBrowser, want string) string {
	expr := fmt.Sprintf(`(function(want){
  var all = Array.prototype.slice.call(document.querySelectorAll('button, input[type="submit"], [role="button"]'));
  var skip = /sso|google|apple|github|cookie|english|sign up|create account/i;
  for (var i=0;i<all.length;i++){
    var el = all[i];
    var t = ((el.innerText||el.value||el.textContent||'')).trim();
    if (!t) continue;
    if (skip.test(t)) continue;
    if (!want || t.toLowerCase().indexOf(want.toLowerCase())>=0) {
      var r = el.getBoundingClientRect();
      if (r.width<=0||r.height<=0) continue;
      try { el.scrollIntoView({block:'center'}); } catch(e) {}
      var r2 = el.getBoundingClientRect();
      return JSON.stringify({x: Math.round(r2.x+r2.width/2), y: Math.round(r2.y+r2.height/2), t: t});
    }
  }
  return '';
})(%q)`, want)
	v, err := b.evalJS(ctx, expr, false)
	if err != nil {
		return ""
	}
	s, _ := v.(string)
	if s == "" {
		return ""
	}
	var pos struct {
		X float64 `json:"x"`
		Y float64 `json:"y"`
		T string  `json:"t"`
	}
	if json.Unmarshal([]byte(s), &pos) != nil {
		return ""
	}
	mouse := func(t string, buttons int) {
		// 注意：mouseReleased 的 buttons 必须是 0（表示所有键都松开了）。
		// 之前这里按下和松开都传 buttons:1，Chrome 不会合成 click 事件，
		// 结果就是「点了 Sign in 页面纹丝不动、也没有任何请求」。
		_, _ = b.sendWait(ctx, "Input.dispatchMouseEvent", map[string]any{
			"type": t, "x": pos.X, "y": pos.Y, "button": "left",
			"clickCount": 1, "buttons": buttons, "pointerType": "mouse",
		})
	}
	mouse("mousePressed", 1)
	time.Sleep(80 * time.Millisecond)
	mouse("mouseReleased", 0)
	return pos.T
}

// cfLoginDashboard 登录 CF dashboard（profile 里已有会话就跳过登录）。
//
// CF 登录页是 React 受控表单：用 JS 直接赋值 input.value 的话
// React 的 state 拿不到值（DOM 里能看到字符，但点 Sign in 没反应）。
// 这里用 CDP 的 Input.insertText（isTrusted=true）+ 真实鼠标点击。
func cfLoginDashboard(ctx context.Context, b *cursorBrowser, email, password string,
	codeFn func(context.Context, time.Time) ([]string, error)) error {
	accountOf := func() string { return cfSessionLoggedIn(ctx, b) }
	if accountOf() != "" {
		fmt.Println("[cf-resume] profile 里已是登录态，直接进 R2 页面")
		return nil
	}
	_, _ = b.sendWait(ctx, "Page.navigate", map[string]any{"url": "https://" + cfDashboardHost + "/login"})
	time.Sleep(7 * time.Second)
	if !b.cfEnsureHelper(ctx) {
		return fmt.Errorf("注入页面脚本失败")
	}
	// 挂诊断探针：把网络请求 / 表单提交 / 点击都记下来，失败时能看出到底卡在哪
	if v, err := b.evalJS(ctx, cfProbeJS, false); err == nil {
		fmt.Printf("[cf-resume] 探针已挂上 %v\n", v)
	}
	if hit := cfClickLoginButton(ctx, b, "continue with password"); hit != "" {
		fmt.Printf("[cf-resume] 已切换到密码登录 %q\n", hit)
		time.Sleep(2500 * time.Millisecond)
	}
	ready := false
	for i := 0; i < 40; i++ {
		v, err := b.evalJS(ctx, "(function(){try{var s=window.__cfState();return (s&&s.hasEmail&&s.hasPassword)?1:0;}catch(e){return 0;}})()", false)
		if err == nil {
			if n, _ := v.(float64); n == 1 {
				ready = true
				break
			}
		}
		// 页面显示 “Loading dashboard …” 说明它在跳回已登录状态，
		// 等一下就好；如果一直是空的输入框，就重新加载登录页。
		if i == 12 {
			_, _ = b.sendWait(ctx, "Page.navigate", map[string]any{"url": "https://" + cfDashboardHost + "/login"})
			time.Sleep(6 * time.Second)
		}
		time.Sleep(1500 * time.Millisecond)
	}
	if !ready {
		return fmt.Errorf("登录页没出现邮箱/密码输入框\n页面：\n%s", cfDumpPageState(ctx, b))
	}
	if !cfTypeReal(ctx, b, "email", email) {
		return fmt.Errorf("邮箱输入失败")
	}
	time.Sleep(400 * time.Millisecond)
	if !cfTypeReal(ctx, b, "password", password) {
		return fmt.Errorf("密码输入失败")
	}
	time.Sleep(600 * time.Millisecond)
	if v, err := b.evalJS(ctx, `(function(){
  var e=document.querySelector('input[type="email"], input[name="email"]');
  var p=document.querySelector('input[type="password"]');
  return JSON.stringify({email:(e&&e.value||'').length, password:(p&&p.value||'').length});
})()`, false); err == nil {
		fmt.Printf("[cf-resume] 输入回读 %v\n", v)
	}
	hit := cfClickRealButton(ctx, b, "sign in")
	if hit != "" {
		fmt.Printf("[cf-resume] 已点击登录按钮 %q\n", hit)
	} else {
		return fmt.Errorf("没找到登录按钮\n页面：\n%s", cfDumpPageState(ctx, b))
	}
	// 点完之后可能落到三种情况：
	//   ① 已经进了 dashboard（URL 带 accountID）
	//   ② 落到 CF 的邮箱二次验证页 /two-factor（CF 强制 7 位邮箱验证码）
	//   ③ 还停在登录页（点击没生效）
	clickedFallback := false
	clickAt := time.Now()
	codeTried := map[string]bool{}
	var codes []string
	pollNotBefore := clickAt.Add(-30 * time.Second)
	deadline := time.Now().Add(4 * time.Minute)
	for time.Now().Before(deadline) {
		time.Sleep(2 * time.Second)
		if id := accountOf(); id != "" {
			fmt.Printf("[cf-resume] 登录成功 account=%s\n", id)
			return nil
		}
		// CF 登录后会弹「开启两步验证」引导页，点 “Skip for now” 跳过去，
		// 否则会一直卡在这一页，最后误报成「需要人工过人机验证」。
		if cfSkipTwoFactorInterstitial(ctx, b) {
			fmt.Println("[cf-resume] 已跳过两步验证引导页")
			time.Sleep(3 * time.Second)
			continue
		}
		if cfHasTwoFactor(ctx, b) {
			if codeFn == nil {
				return fmt.Errorf("CF 要求邮箱二次验证码，但没有取码回调")
			}
			if len(codes) == 0 {
				fmt.Println("[cf-resume] CF 要邮箱 7 位验证码，正在从邮箱取…")
				got, err := codeFn(ctx, pollNotBefore)
				if err != nil {
					return fmt.Errorf("取邮箱验证码失败: %w", err)
				}
				codes = got
				fmt.Printf("[cf-resume] 收到验证码 %v\n", codes)
			}
			picked := ""
			for _, c := range codes {
				if !codeTried[c] {
					picked = c
					break
				}
			}
			if picked == "" {
				// 候选都用过了：多半是邮件晚到，重新按「点击登录之后」收一次
				fmt.Println("[cf-resume] 候选验证码都用过了，重新按最新邮件取一次")
				pollNotBefore = time.Now().Add(-30 * time.Second)
				got, err := codeFn(ctx, pollNotBefore)
				if err != nil {
					return fmt.Errorf("验证码都不对，且取不到新的: %w", err)
				}
				codes = got
				picked = codes[0]
			}
			codeTried[picked] = true
			fmt.Printf("[cf-resume] 提交验证码 %s\n", picked)
			if !cfFillTwoFactor(ctx, b, picked) {
				return fmt.Errorf("验证码填不进二次验证输入框\n页面：\n%s", cfDumpPageState(ctx, b))
			}
			time.Sleep(500 * time.Millisecond)
			if v := cfClickRealButton(ctx, b, "verify"); v != "" {
				fmt.Printf("[cf-resume] 已提交验证码 %q\n", v)
			} else {
				cfClickByJS(ctx, b, "verify")
			}
			continue
		}
		// 还停在登录页且已经过去 12 秒：点击多半没生效，换 JS 点击 + 回车兜底
		if !clickedFallback && time.Since(clickAt) > 12*time.Second && cfPageIsLoginForm(ctx, b) {
			clickedFallback = true
			fmt.Println("[cf-resume] 点击没触发登录，改用 JS 点击 + 回车兜底")
			if jsHit := cfClickByJS(ctx, b, "sign in"); jsHit != "" {
				fmt.Printf("[cf-resume] JS 点击 %q\n", jsHit)
			}
			cfPressEnter(ctx, b)
		}
	}
	netDump := ""
	if v, err := b.evalJS(ctx, "(function(){ return window.__cfProbeDump ? window.__cfProbeDump() : ''; })()", false); err == nil {
		netDump, _ = v.(string)
	}
	return fmt.Errorf("登录超时，可能需要人工过人机验证\n页面：\n%s\n探针日志：\n%s", cfDumpPageState(ctx, b), netDump)
}

// cfClickByJS 用 JS 直接触发 click（作为真实鼠标点击的兜底）。
func cfClickByJS(ctx context.Context, b *cursorBrowser, want string) string {
	expr := fmt.Sprintf(`(function(want){
  var all = Array.prototype.slice.call(document.querySelectorAll('button, input[type="submit"], [role="button"]'));
  for (var i=0;i<all.length;i++){
    var el = all[i];
    var t = ((el.innerText||el.value||el.textContent||'')).trim();
    if (!t) continue;
    if (t.toLowerCase().indexOf(want.toLowerCase())>=0) {
      try { el.scrollIntoView({block:'center'}); } catch(e) {}
      el.click();
      return t;
    }
  }
  return '';
})(%q)`, want)
	v, err := b.evalJS(ctx, expr, false)
	if err != nil {
		return ""
	}
	s, _ := v.(string)
	return s
}

// cfPressEnter 在当前聚焦的输入框里敲回车。
func cfPressEnter(ctx context.Context, b *cursorBrowser) {
	for _, key := range []map[string]any{
		{"type": "keyDown", "key": "Enter", "code": "Enter", "windowsVirtualKeyCode": 13, "nativeVirtualKeyCode": 13},
		{"type": "keyUp", "key": "Enter", "code": "Enter", "windowsVirtualKeyCode": 13, "nativeVirtualKeyCode": 13},
	} {
		_, _ = b.sendWait(ctx, "Input.dispatchKeyEvent", key)
	}
}

// runCLICFResume 复用已注册账号，只调试支付 / R2 环节：
// 不重新注册、不重新激活邮箱，也不消耗号池里的新账号。
func runCLICFResume(email string) {
	cfg := loadCLIConfig()
	cfg.applyDefaults()
	email = strings.TrimSpace(email)
	password, accountID := cfLookupSavedAccount(cfg, email)
	if password == "" {
		fmt.Printf("[cf-resume] 本地没有 %s 的密码，先跑一次完整注册再用这个模式\n", email)
		return
	}
	fmt.Printf("[cf-resume] 账号 %s，accountID=%s\n", email, accountID)

	bridgeAddr, _, bridge, berr := startCFBridge(cfg)
	if berr != nil {
		fmt.Printf("[cf-resume] %v\n", berr)
		return
	}
	if bridge != nil {
		defer bridge.Close()
	}
	cfPrintExitIP(bridgeAddr)

	ctx := context.Background()
	profileRoot := filepath.Join(cfTestDir(cfg), "chrome-profiles")
	poolAcc := cfPoolFindAccount(cfg.HotmailPool, email)
	mailClient := NewHotmailHTTPClient(30 * time.Second)
	// 每个账号一个独立 profile：否则续跑 A 账号时会带着 B 账号的登录态，
	// 结果是「复用已有会话 account=<别人的 ID>」，然后所有接口都 403。
	safeEmail := sanitizeProfileName(email)
	fixedProfile := filepath.Join(profileRoot, "cf-resume-"+safeEmail)
	b, err := launchCursorBrowserEx(ctx, cfg.ChromePath, bridgeAddr, profileRoot,
		"https://"+cfDashboardHost+"/", []string{"--lang=en-US"}, false, fixedProfile)
	if err != nil {
		fmt.Printf("[cf-resume] 启动浏览器失败: %v\n", err)
		return
	}
	hold := cfHoldRequested()

	flow := &CloudflareFlow{
		ChromePath:   cfg.ChromePath,
		ProxyBridge:  bridgeAddr,
		ProfileRoot:  profileRoot,
		FreshProfile: false,
		EnableR2:     true,
		BindCard:     true,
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
		SnapshotDir: filepath.Join(cfTestDir(cfg), "snapshots"),
		Hold:        cfHoldRequested(),
		StudioBase:  cfg.CFStudioBase,
		StudioKey:   cfg.CFStudioKey,
		VerifyMailLink: func(ctx context.Context, notBefore time.Time) (string, error) {
			return PollHotmailLinkMatch(ctx, mailClient, poolAcc, notBefore, 120*time.Second, "cloudflare",
				[]string{"dash.cloudflare.com/email-verification"})
		},
		OnStep: func(s string) { fmt.Printf("[cf-resume] %s\n", s) },
	}
	defer func() {
		if hold {
			// 调试模式：浏览器不关，可以继续截图 / 分析 / 改完再继续下一步。
			cfHoldConsole(ctx, b, flow)
		}
		b.close()
	}()
	// 调试期间固定 profile 会一直保留：会话还在就直接复用，
	// 不用重复注册、也不用重复收激活邮件。
	codeFn := func(ctx context.Context, notBefore time.Time) ([]string, error) {
		if poolAcc == nil {
			return nil, fmt.Errorf("号池里找不到 %s，没法取验证码", email)
		}
		return cfPollLoginCode(ctx, mailClient, poolAcc, notBefore, 3*time.Minute)
	}
	time.Sleep(6 * time.Second)
	if id := cfSessionLoggedIn(ctx, b); id != "" {
		if accountID == "" || id == accountID {
			fmt.Printf("[cf-resume] 复用已有会话 account=%s\n", id)
			if accountID == "" {
				accountID = id
			}
		} else {
			// 登录的是别的账号：先清掉站点数据，再用本账号密码重新登。
			fmt.Printf("[cf-resume] 当前会话是 %s，不是目标账号 %s，清站点数据重新登录\n", id, accountID)
			flow.cfClearSiteData(ctx, b)
			time.Sleep(2 * time.Second)
			if err := cfLoginDashboard(ctx, b, email, password, codeFn); err != nil {
				fmt.Printf("[cf-resume] 密码登录没成功: %v\n", err)
				fmt.Println("[cf-resume] 改用该账号的激活邮件链接建立会话")
				if err2 := cfLoginViaVerifyLink(ctx, flow, b, cfg, email); err2 != nil {
					fmt.Printf("[cf-resume] %v\n", err2)
					return
				}
			}
		}
	} else if err := cfLoginDashboard(ctx, b, email, password, codeFn); err != nil {
		fmt.Printf("[cf-resume] 密码登录没成功: %v\n", err)
		fmt.Println("[cf-resume] 改用该账号的激活邮件链接建立会话")
		if err2 := cfLoginViaVerifyLink(ctx, flow, b, cfg, email); err2 != nil {
			fmt.Printf("[cf-resume] %v\n", err2)
			return
		}
	}
	if err := flow.cfResumeR2(ctx, b, accountID); err != nil {
		fmt.Printf("[cf-resume] %v\n", err)
		return
	}
	// R2 开通之后还要建 bucket + 建 S3 token + 落盘凭据，
	// 这一段跟完整注册流程（finishPostAuth）保持一致。
	res := &CFResult{
		Email:         email,
		Password:      password,
		AccountID:     accountID,
		Registered:    true,
		EmailVerified: true,
		R2Active:      true,
		CardBound:     true,
		CreatedAt:     time.Now(),
	}
	bucket, bErr := flow.cfCreateBucket(ctx, b, accountID)
	if bErr != nil {
		fmt.Printf("[cf-resume] 建 bucket 失败: %v\n", bErr)
		res.Error = "bucket: " + bErr.Error()
	} else {
		res.Bucket = bucket
		fmt.Printf("[cf-resume] bucket 已建：%s\n", bucket)
		if tok, ak, sk, tErr := flow.cfCreateS3Token(ctx, b, accountID, bucket); tErr == nil {
			res.AccessKeyID = ak
			res.SecretAccessKey = sk
			res.PublicBaseURL = fmt.Sprintf("https://pub-%s.r2.dev", accountID)
			fmt.Printf("[cf-resume] R2 S3 token 已建：CF token %s… / AK %s…\n", headOf(tok), headOf(ak))
			// 面板查用量要用带 Account Analytics 读权限的 token。
			if usageTok, uErr := flow.cfCreateUsageToken(ctx, b, accountID); uErr == nil {
				res.ApiToken = usageTok
				fmt.Printf("[cf-resume] 用量查询 token 已建：%s…\n", headOf(usageTok))
			} else {
				res.ApiToken = tok
				fmt.Printf("[cf-resume] 用量查询 token 建失败（%v），沿用 S3 token\n", uErr)
			}
		} else {
			fmt.Printf("[cf-resume] 建 R2 token 失败: %v\n", tErr)
			res.Error = res.Error + " token: " + tErr.Error()
		}
	}
	res.OK = true
	saveCFResult(cfg, res)
	// 续跑也要入库：不然本地凭据有了，面板里查不到这个账号。
	if sErr := flow.cfStudioImport(res); sErr != nil {
		fmt.Printf("[cf-resume] R2 Studio 入库失败: %v\n", sErr)
	} else if res.StudioImported {
		fmt.Println("[cf-resume] 已写入 R2 Studio")
	}
	saveCFResult(cfg, res)
	fmt.Println("[cf-resume] 全部完成")
}

// runCLICFAnalyticsToken 给已有账号补一个带 “Account Analytics: Read” 权限的
// CF API Token（R2 面板要用它查精确用量），并把 token 回填到 R2 面板。
// cfWaitLoggedIn 等 dashboard 跳到账号页（复用已有 cookie 会话）。
//
// 之前只 sleep 5 秒就判断，页面还没重定向完，就误判成“没登录”，
// 白白走一遍登录流程。这里改成轮询：URL 里出现账号 ID，
// 或者根本不在登录页（说明已经登进去了），都算成功。
func cfWaitLoggedIn(ctx context.Context, b *cursorBrowser, accountID string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if id := cfSessionLoggedIn(ctx, b); id != "" && (accountID == "" || id == accountID) {
			return true
		}
		// 不在登录页就当作已登录（dashboard 首页 URL 里可能没有账号 ID）。
		if v, err := b.evalJS(ctx, "location.href", false); err == nil {
			if url, _ := v.(string); url != "" &&
				!strings.Contains(url, "/log-in") && !strings.Contains(url, "/login") &&
				!strings.Contains(url, "/sign-up") {
				return true
			}
		}
		time.Sleep(2 * time.Second)
	}
	return false
}

func runCLICFAnalyticsToken(email, permName, studioBase, studioKey string) {
	cfg := loadCLIConfig()
	cfg.applyDefaults()
	email = strings.TrimSpace(email)
	password, accountID := cfLookupSavedAccount(cfg, email)
	if accountID == "" {
		fmt.Printf("[cf-token] 本地没有 %s 的账号信息\n", email)
		return
	}
	if strings.TrimSpace(permName) == "" {
		permName = "Account Analytics Read"
	}
	fmt.Printf("[cf-token] 账号 %s，accountID=%s，目标权限 “%s”\n", email, accountID, permName)

	bridgeAddr, _, bridge, berr := startCFBridge(cfg)
	if berr != nil {
		fmt.Printf("[cf-token] %v\n", berr)
		return
	}
	if bridge != nil {
		defer bridge.Close()
	}
	cfPrintExitIP(bridgeAddr)

	ctx := context.Background()
	profileRoot := filepath.Join(cfTestDir(cfg), "chrome-profiles")
	fixedProfile := filepath.Join(profileRoot, "cf-resume-"+sanitizeProfileName(email))
	b, err := launchCursorBrowserEx(ctx, cfg.ChromePath, bridgeAddr, profileRoot,
		"https://"+cfDashboardHost+"/", []string{"--lang=en-US"}, false, fixedProfile)
	if err != nil {
		fmt.Printf("[cf-token] 启动浏览器失败: %v\n", err)
		return
	}
	defer b.close()

	flow := &CloudflareFlow{
		ChromePath:  cfg.ChromePath,
		ProxyBridge: bridgeAddr,
		ProfileRoot: profileRoot,
		SnapshotDir: filepath.Join(cfTestDir(cfg), "snapshots"),
	}
	_ = flow
	// 复用已有会话；没有就登一次。
	if !cfWaitLoggedIn(ctx, b, accountID, 40*time.Second) {
		poolAcc := cfPoolFindAccount(cfg.HotmailPool, email)
		mailClient := NewHotmailHTTPClient(30 * time.Second)
		codeFn := func(ctx context.Context, notBefore time.Time) ([]string, error) {
			if poolAcc == nil {
				return nil, fmt.Errorf("号池里找不到 %s", email)
			}
			return cfPollLoginCode(ctx, mailClient, poolAcc, notBefore, 3*time.Minute)
		}
		if err := cfLoginDashboard(ctx, b, email, password, codeFn); err != nil {
			fmt.Printf("[cf-token] 登录失败: %v\n", err)
			return
		}
	}
	if !b.cfEnsureHelper(ctx) {
		fmt.Println("[cf-token] 注入页面脚本失败")
		return
	}

	groups, gErr := cfPermissionGroups(ctx, b, accountID)
	if gErr != nil {
		fmt.Printf("[cf-token] 读权限组失败: %v\n", gErr)
		return
	}
	if strings.EqualFold(strings.TrimSpace(permName), "list") {
		fmt.Println("[cf-token] 该账号可用的权限组：")
		for id, name := range groups {
			fmt.Printf("   %s  %s\n", id, name)
		}
		return
	}
	// 多个权限组一起给（逗号分隔），例如
	// "Account Analytics Read,Workers R2 Storage Read" ——
	// 面板查用量要 Analytics 权限，列 bucket / 读对象要 R2 权限，缺一不可。
	wants := []string{}
	for _, w := range strings.Split(permName, ",") {
		if w = strings.TrimSpace(w); w != "" {
			wants = append(wants, w)
		}
	}
	permIDs := []string{}
	permNames := []string{}
	for _, want := range wants {
		wid, wname := cfFindPermissionGroup(groups, want)
		if wid == "" {
			fmt.Printf("[cf-token] 权限 “%s” 没找到匹配\n", want)
			continue
		}
		fmt.Printf("[cf-token] 权限组：%s = %s\n", wid, wname)
		dup := false
		for _, p := range permIDs {
			if p == wid {
				dup = true
				break
			}
		}
		if !dup {
			permIDs = append(permIDs, wid)
			permNames = append(permNames, wname)
		}
	}
	if len(permIDs) == 0 {
		fmt.Println("[cf-token] 没找到任何匹配的权限组，当前可用权限组（全部）：")
		for id, name := range groups {
			fmt.Printf("   %s  %s\n", id, name)
		}
		return
	}
	// 面板要查用量 + 列 bucket，所以 R2 存储读取权限必须一起带上。
	if r2id, r2name := cfFindPermissionGroup(groups, "Workers R2 Storage Read"); r2id != "" {
		found := false
		for _, p := range permIDs {
			if p == r2id {
				found = true
				break
			}
		}
		if !found {
			permIDs = append(permIDs, r2id)
			permNames = append(permNames, r2name)
		}
	}
	fmt.Printf("[cf-token] 最终权限：%v\n", permNames)

	// 建一个账号级 token，带上这些权限组。
	tok, tokID, tErr := cfCreateAccountTokenWithPermID(ctx, b, accountID, "r2-usage", permIDs)
	if tErr != nil {
		fmt.Printf("[cf-token] 建 token 失败: %v\n", tErr)
		return
	}
	fmt.Printf("[cf-token] 新 token: %s…\n", headOf(tok))
	// 核对权限真的挂上去了：CF 接受不属于该账号的权限组 id 时不报错，
	// 但建出来的 token 没有对应权限，面板查用量时才被拒。
	if names, pErr := cfTokenPermNames(ctx, b, accountID, tokID); pErr != nil {
		fmt.Printf("[cf-token] 读不到 token 权限详情，跳过核对: %v\n", pErr)
	} else {
		fmt.Printf("[cf-token] token 实际权限: %v\n", names)
		hasAnalytics := false
		for _, n := range names {
			if cfPermCore(n) == "account analytics" {
				hasAnalytics = true
				break
			}
		}
		if !hasAnalytics {
			fmt.Printf("[cf-token] ⚠ 这个 token 没有 Account Analytics Read 权限，别拿它查用量\n")
		}
	}

	// 读本地凭据表（邮箱----密码----accountID----bucket----apiToken----AK----SK----endpoint）。
	// 面板回填和落盘更新都用这一份，避免重复读文件后互相覆盖。
	cred := filepath.Join(cfTestDir(cfg), "results", "cf-s3-credentials.txt")
	rows := readCFAccountsCSV(cred, "----")
	cols := strings.Split(strings.TrimSpace(rows[email]), "----")
	cfField := func(i int) string {
		if i < len(cols) {
			return strings.TrimSpace(cols[i])
		}
		return ""
	}
	bucket, ak, sk := cfField(3), cfField(5), cfField(6)

	// 回填到 R2 面板：更新已存在账号的 apiToken。
	if studioBase != "" && studioKey != "" {
		if ak == "" || sk == "" || bucket == "" {
			fmt.Printf("[cf-token] 本地凭据缺少 bucket / AK / SK，先跑一遍 -cf-r2 再回填面板\n")
		} else {
			// 用 upsert（POST）而不是「先查列表再 PATCH」：
			// 面板对同一个 Key 的请求次数有限流，少一次请求就少一次被拒的机会。
			acc := map[string]any{
				"name":            email,
				"accountId":       accountID,
				"bucket":          bucket,
				"accessKeyId":     ak,
				"secretAccessKey": sk,
				"apiToken":        tok,
				"publicBaseUrl":   fmt.Sprintf("https://pub-%s.r2.dev", accountID),
				"joinPool":        true,
				"verify":          true,
			}
			if err := cfStudioUpsert(studioBase, studioKey, acc); err != nil {
				fmt.Printf("[cf-token] 回填面板失败: %v\n", err)
			} else {
				fmt.Printf("[cf-token] 已回填面板（账号 %s / bucket %s）\n", accountID, bucket)
			}
		}
	}
	// 落盘，方便以后重建。
	if line, ok := rows[email]; ok {
		parts := strings.Split(line, "----")
		if len(parts) >= 5 {
			parts[4] = tok
			rows[email] = strings.Join(parts, "----")
			writeCFAccountsCSV(cred, rows)
			fmt.Println("[cf-token] 已更新本地凭据文件")
		}
	}
}

// prepareCFStore 取号池存储（CF 用自己的平台标记，不碰 MiniMax/Cursor 的已用记录）。
func prepareCFStore(cfg Config) *HotmailPoolStore {
	return NewHotmailPoolStore(cfg.HotmailPool)
}

// startCFBridge 起本地代理桥给 CF 浏览器用。
func startCFBridge(cfg Config) (string, *ProxyDialer, *LocalHTTPBridge, error) {
	if cfg.ProxyURL != "" {
		d, err := NewProxyDialer(cfg.ProxyURL)
		if err != nil {
			return "", nil, nil, fmt.Errorf("代理配置错误: %w", err)
		}
		d.SetOptionsEx(splitRegions(cfg.ProxyRegionRotate), cfg.ProxySessTime,
			parseProxyStyle(cfg.ProxyStyle), cfg.ProxyState, cfg.StickyEnabled(), cfg.ProxyRotateSession)
	}
	bridgeAddr := ""
	bd, berr := NewProxyDialer(resolveCFBrowserProxy(cfg))
	if berr == nil {
		bd.SetOptionsEx(splitRegions(cfg.ProxyRegionRotate), cfg.ProxySessTime,
			parseProxyStyle(cfg.ProxyStyle), cfg.ProxyState, cfg.StickyEnabled(), cfg.ProxyRotateSession)
		if bd.Enabled() {
			if bridge, addr, err := StartLocalHTTPBridgeWithDialer(bd); err == nil {
				bridgeAddr = addr
				return bridgeAddr, bd, bridge, nil
			}
		}
	}
	return bridgeAddr, bd, nil, nil
}

// runCLITestCF 用号池里一个 hotmail 账号跑一遍 CF 注册 + R2。
func runCLITestCF(enableR2 bool) {
	cfg := loadCLIConfig()
	cfg.applyDefaults()
	fmt.Printf("[cf] 号池 %s，R2=%v\n", cfg.HotmailPool, enableR2)

	bridgeAddr, bd, bridge, berr := startCFBridge(cfg)
	if berr != nil {
		fmt.Printf("[cf] %v\n", berr)
		return
	}
	if bridge != nil {
		defer bridge.Close()
	}
	if bridgeAddr == "" {
		fmt.Printf("[cf] 浏览器直连（不走代理）\n")
	}
	cfPrintExitIP(bridgeAddr)

	store := prepareCFStore(cfg)
	acc, idx, cerr := store.ClaimFor(PlatformCloudflare)
	if cerr != nil {
		fmt.Printf("[cf] 号池取号失败: %v\n", cerr)
		return
	}
	fmt.Printf("[cf] 使用邮箱 %s\n", acc.Email)
	if acc.Email == "" {
		return
	}

	mailClient := NewHotmailHTTPClient(30 * time.Second)
	flow := &CloudflareFlow{
		ChromePath:   cfg.ChromePath,
		ProxyBridge:  bridgeAddr,
		ProfileRoot:  filepath.Join(cfTestDir(cfg), "chrome-profiles"),
		FreshProfile: true,
		EnableR2:     enableR2,
		BindCard:     true,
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
		SnapshotDir: filepath.Join(cfTestDir(cfg), "snapshots"),
		Hold:        cfHoldRequested(),
		StudioBase:  cfg.CFStudioBase,
		StudioKey:   cfg.CFStudioKey,
		SaveNow:     func(r *CFResult) { saveCFResult(cfg, r) },
		VerifyMailLink: func(ctx context.Context, notBefore time.Time) (string, error) {
			return PollHotmailLinkMatch(ctx, mailClient, acc, notBefore, 180*time.Second, "cloudflare",
				[]string{"dash.cloudflare.com/email-verification"})
		},
		OnStep: func(s string) { fmt.Printf("[cf] %s\n", s) },
	}
	ctx := context.Background()
	var res *CFResult
	var err error
	for attempt := 1; attempt <= 3; attempt++ {
		res, err = flow.Execute(ctx, acc.Email, randomPassword(), func(ctx context.Context, notBefore time.Time) (string, error) {
			return PollHotmailCodeFor(ctx, mailClient, acc, notBefore, 3*time.Minute, "cloudflare")
		})
		if err == nil {
			break
		}
		retryable := strings.Contains(err.Error(), "Turnstile") || strings.Contains(err.Error(), "注册页未出现")
		if attempt < 3 && retryable {
			fmt.Printf("[cf] %s → 换出口 IP 第 %d 次重试\n", err.Error(), attempt)
			if bd != nil {
				bd.RotateSession()
			}
			time.Sleep(4 * time.Second)
			continue
		}
		break
	}
	if err != nil {
		store.FinalizeFor(PlatformCloudflare, idx, acc.Email, "available", err.Error(), "")
		fmt.Printf("[cf] 失败: %v\n", err)
		return
	}
	store.FinalizeFor(PlatformCloudflare, idx, acc.Email, "used", "", acc.RefreshToken)
	store.MarkPlatformUsed(PlatformCloudflare, idx, acc.Email, "cf-"+res.AccountID, "")
	saveCFResult(cfg, res)
	fmt.Printf("[cf] 成功：邮箱 %s account %s r2=%v bucket=%s s3token=%s\n",
		acc.Email, res.AccountID, res.R2Active, res.Bucket, maybeMask(res.ApiToken))
}

// runCLICFBatch 批量注册 CF，成功 count 个收工。
func runCLICFBatch(count int, enableR2 bool) {
	if count <= 0 {
		count = 1
	}
	cfg := loadCLIConfig()
	cfg.applyDefaults()
	fmt.Printf("[cf] 批量开始：目标 %d 个，R2=%v，浏览器代理 %s\n", count, enableR2, resolveCFBrowserProxy(cfg))

	store := prepareCFStore(cfg)
	mailClient := NewHotmailHTTPClient(30 * time.Second)
	ctx := context.Background()
	ok, fail := 0, 0

	bridgeAddr, bd, bridge, berr := startCFBridge(cfg)
	if berr != nil {
		fmt.Printf("[cf] 代理桥启动失败: %v（改直连继续）\n", berr)
	}
	if bridge != nil {
		defer bridge.Close()
	}

	for ok < count {
		acc, idx, cerr := store.ClaimFor(PlatformCloudflare)
		if cerr != nil {
			fmt.Printf("[cf] 号池取号失败: %v\n", cerr)
			break
		}
		if bd != nil {
			bd.RotateSession()
		}
		flow := &CloudflareFlow{
			ChromePath:   cfg.ChromePath,
			ProxyBridge:  bridgeAddr,
			ProfileRoot:  filepath.Join(cfTestDir(cfg), "chrome-profiles"),
			FreshProfile: true,
			EnableR2:     enableR2,
			// 只注册模式（-cf-r2=false）下不绑卡：
			// 卡被 CF 风控后，绑卡这一步同样会把账号搞封。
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
			SaveNow:     func(r *CFResult) { saveCFResult(cfg, r) },
			SnapshotDir: filepath.Join(cfTestDir(cfg), "snapshots"),
			VerifyMailLink: func(ctx context.Context, notBefore time.Time) (string, error) {
				return PollHotmailLinkMatch(ctx, mailClient, acc, notBefore, 180*time.Second, "cloudflare",
					[]string{"dash.cloudflare.com/email-verification"})
			},
			OnStep: func(s string) {
				// 之前只打「启动浏览器」「成功」两类日志，
				// 结果 R2 没开通、建 bucket 被 403 这类关键错误全被吞掉了，
				// 只看到「成功 1/27」却其实什么都没配好。
				// 现在把错误行和关键步骤都打出来。
				if strings.Contains(s, "启动浏览器") || strings.Contains(s, "成功") ||
					strings.Contains(s, "失败") || strings.Contains(s, "未") ||
					strings.Contains(s, "错误") || strings.Contains(s, "已点击") ||
					strings.Contains(s, "bucket") || strings.Contains(s, "入库") {
					fmt.Printf("[cf][%s] %s\n", acc.Email, s)
				}
			},
		}
		var res *CFResult
		var err error
		for attempt := 1; attempt <= 3; attempt++ {
			res, err = flow.Execute(ctx, acc.Email, randomPassword(), func(ctx context.Context, notBefore time.Time) (string, error) {
				return PollHotmailCodeFor(ctx, mailClient, acc, notBefore, 3*time.Minute, "cloudflare")
			})
			if err == nil {
				break
			}
			retryable := strings.Contains(err.Error(), "Turnstile") || strings.Contains(err.Error(), "注册页未出现")
			if attempt < 3 && retryable {
				fmt.Printf("[cf][%s] %s → 换出口 IP 第 %d 次重试\n", acc.Email, err.Error(), attempt)
				if bd != nil {
					bd.RotateSession()
				}
				time.Sleep(4 * time.Second)
				continue
			}
			break
		}
		if err != nil {
			fail++
			// CF 明确说这个账号被封了，重试也没用，直接跳过，
			// 不然它会一直占着号池反复被领出来。
			if strings.Contains(err.Error(), "is banned") || strings.Contains(err.Error(), "10003") {
				store.FinalizeFor(PlatformCloudflare, idx, acc.Email, "skipped", err.Error(), "")
				fmt.Printf("[cf] 失败 %d: %v（账号已被 CF 封禁，跳过）\n", fail, err)
				continue
			}
			store.FinalizeFor(PlatformCloudflare, idx, acc.Email, "available", err.Error(), "")
			fmt.Printf("[cf] 失败 %d: %v\n", fail, err)
		} else {
			// 只注册模式：CF 账号建好就算成功（邮箱+密码+accountID 落盘），
			// R2 / bucket / S3 token 等后面有卡了再用 -cf-fill 补。
			if !enableR2 {
				if res.Registered && res.AccountID != "" {
					ok++
					store.FinalizeFor(PlatformCloudflare, idx, acc.Email, "used", "", acc.RefreshToken)
					store.MarkPlatformUsed(PlatformCloudflare, idx, acc.Email, "cf-"+res.AccountID, "")
					saveCFResult(cfg, res)
					fmt.Printf("[cf] 已注册 %d/%d：%s -> %s（R2 待补）\n",
						ok, count, acc.Email, res.AccountID)
				} else {
					fail++
					store.FinalizeFor(PlatformCloudflare, idx, acc.Email, "available",
						fmt.Sprintf("注册未完成: %s", res.Error), acc.RefreshToken)
					fmt.Printf("[cf] 注册未完成 %d：%s (%s)\n", fail, acc.Email, res.Error)
				}
				continue
			}
			// 「注册成功但 R2 没开通」不算成功：
			// 否则目标数会被这些半成品凑满，
			// 最后号池耗尽也没有几个真正配好的账号。
			if res.R2Active && res.Bucket != "" && res.AccessKeyID != "" {
				ok++
				store.FinalizeFor(PlatformCloudflare, idx, acc.Email, "used", "", acc.RefreshToken)
				store.MarkPlatformUsed(PlatformCloudflare, idx, acc.Email, "cf-"+res.AccountID, "")
				saveCFResult(cfg, res)
				fmt.Printf("[cf] 成功 %d/%d：%s -> %s r2=%v bucket=%s\n",
					ok, count, acc.Email, res.AccountID, res.R2Active, res.Bucket)
			} else {
				// 注册成功但 R2 没成：账号留着（后面可以 -cf-resume 补），
				// 号池状态记成 available，等下轮重试。
				fail++
				store.FinalizeFor(PlatformCloudflare, idx, acc.Email, "available",
					fmt.Sprintf("R2 未就绪: %s", res.Error), acc.RefreshToken)
				fmt.Printf("[cf] 半成品 %d：%s 注册成功但 R2 未就绪（%s），下轮重试\n",
					fail, acc.Email, res.Error)
				// 这个邮箱已经在 CF 注册过了，再跑一遍完整注册会失败，
				// 所以立刻做一次「续跑补 R2」：
				// 复用已注册的账号，只补 R2 开通 / bucket / token / 入库。
				if ok2 := cfResumeR2ForAccount(ctx, cfg, acc.Email, res, mailClient, acc); ok2 {
					ok++
					store.MarkPlatformUsed(PlatformCloudflare, idx, acc.Email, "cf-"+res.AccountID, "")
					fmt.Printf("[cf] 半成品已补齐：%s -> %s bucket=%s\n", acc.Email, res.AccountID, res.Bucket)
				}
			}
		}
	}
	fmt.Printf("[cf] 批量结束：成功 %d，失败尝试 %d\n", ok, fail)
}

// cfResumeR2ForAccount 对「已注册但 R2 没就绪」的账号做续跑补齐：
// 复用账号密码重新登录，只补 R2 开通 / bucket / S3 token / 面板入库。
func cfResumeR2ForAccount(ctx context.Context, cfg Config, email string, res *CFResult,
	mailClient *http.Client, acc *HotmailAccount) bool {
	password := res.Password
	accountID := res.AccountID
	if password == "" || accountID == "" {
		return false
	}
	bridgeAddr, _, bridge, berr := startCFBridge(cfg)
	if berr != nil {
		return false
	}
	if bridge != nil {
		defer bridge.Close()
	}
	profileRoot := filepath.Join(cfTestDir(cfg), "chrome-profiles")
	fixedProfile := filepath.Join(profileRoot, "cf-resume-"+sanitizeProfileName(email))
	b, err := launchCursorBrowserEx(ctx, cfg.ChromePath, bridgeAddr, profileRoot,
		"https://"+cfDashboardHost+"/", []string{"--lang=en-US"}, false, fixedProfile)
	if err != nil {
		return false
	}
	defer b.close()
	flow := &CloudflareFlow{
		ChromePath:   cfg.ChromePath,
		ProxyBridge:  bridgeAddr,
		ProfileRoot:  profileRoot,
		FreshProfile: false,
		EnableR2:     true,
		BindCard:     false,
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
		SnapshotDir: filepath.Join(cfTestDir(cfg), "snapshots"),
		StudioBase:  cfg.CFStudioBase,
		StudioKey:   cfg.CFStudioKey,
		SaveNow:     func(r *CFResult) { saveCFResult(cfg, r) },
		VerifyMailLink: func(ctx context.Context, notBefore time.Time) (string, error) {
			if acc == nil {
				return "", fmt.Errorf("号池里找不到 %s", email)
			}
			return PollHotmailLinkMatch(ctx, mailClient, acc, notBefore, 120*time.Second, "cloudflare",
				[]string{"dash.cloudflare.com/email-verification"})
		},
		OnStep: func(s string) {
			fmt.Printf("[cf][续跑 %s] %s\n", email, s)
		},
	}
	codeFn := func(ctx context.Context, notBefore time.Time) (string, error) {
		if acc == nil {
			return "", fmt.Errorf("号池里找不到 %s", email)
		}
		return PollHotmailCodeFor(ctx, mailClient, acc, notBefore, 3*time.Minute, "cloudflare")
	}
	time.Sleep(5 * time.Second)
	if id := cfSessionLoggedIn(ctx, b); id == "" || id != accountID {
		flow.cfClearSiteData(ctx, b)
		time.Sleep(2 * time.Second)
		if err := cfLoginDashboard(ctx, b, email, password, func(ctx context.Context, nb time.Time) ([]string, error) {
			code, cErr := codeFn(ctx, nb)
			if cErr != nil {
				return nil, cErr
			}
			return []string{code}, nil
		}); err != nil {
			fmt.Printf("[cf][续跑 %s] 登录失败: %v\n", email, err)
			return false
		}
		// 登录完必须核对账号：CF 有时会把浏览器带到别的账号上
		// （共用 profile / 旧的 cookie 残留），
		// 不核对的话会对别人的账号建 bucket，号就白费了。
		if got := cfSessionLoggedIn(ctx, b); got != "" && got != accountID {
			fmt.Printf("[cf][续跑 %s] 登录到的账号不对（期望 %s，实际 %s），跳过\n", email, accountID, got)
			return false
		}
	}
	// 邮箱没激活的话，R2 页面会停在 /r2/verify-email，什么都点不了。
	// 这里先补做激活：重发验证邮件 → 去邮箱取链接 → 打开链接。
	if flow.cfAccountNeedsActivation(ctx, b, accountID) {
		fmt.Printf("[cf][续跑 %s] 邮箱还没激活，先补激活流程\n", email)
		if cfResendVerificationEmail(ctx, b) {
			fmt.Printf("[cf][续跑 %s] 已点重发验证邮件，等邮件到达…\n", email)
			time.Sleep(8 * time.Second)
		}
		if acc != nil {
			link, lErr := PollHotmailLinkMatch(ctx, mailClient, acc, time.Now().Add(-30*time.Minute),
				90*time.Second, "cloudflare", []string{"dash.cloudflare.com/email-verification"})
			if lErr != nil || link == "" {
				fmt.Printf("[cf][续跑 %s] 没取到激活邮件: %v\n", email, lErr)
				return false
			}
			if !flow.cfOpenVerifyLink(ctx, b, link) {
				fmt.Printf("[cf][续跑 %s] 激活链接打开失败\n", email)
				return false
			}
			fmt.Printf("[cf][续跑 %s] 邮箱激活完成\n", email)
			time.Sleep(6 * time.Second)
		}
	}
	if err := flow.cfResumeR2(ctx, b, accountID); err != nil {
		if strings.Contains(err.Error(), "is banned") || strings.Contains(err.Error(), "10003") {
			fmt.Printf("[cf][续跑 %s] 账号已被 CF 封禁，跳过\n", email)
		}
		fmt.Printf("[cf][续跑 %s] R2 开通失败: %v\n", email, err)
		return false
	}
	bucket, bErr := flow.cfCreateBucket(ctx, b, accountID)
	if bErr != nil {
		if strings.Contains(bErr.Error(), "is banned") || strings.Contains(bErr.Error(), "10003") {
			fmt.Printf("[cf][续跑 %s] 账号已被 CF 封禁，跳过\n", email)
			return false
		}
		fmt.Printf("[cf][续跑 %s] 建 bucket 失败: %v\n", email, bErr)
		return false
	}
	res.Bucket = bucket
	res.R2Active = true
	tok, ak, sk, tErr := flow.cfCreateS3Token(ctx, b, accountID, bucket)
	if tErr != nil {
		fmt.Printf("[cf][续跑 %s] 建 R2 token 失败: %v\n", email, tErr)
		return false
	}
	res.AccessKeyID = ak
	res.SecretAccessKey = sk
	res.PublicBaseURL = fmt.Sprintf("https://pub-%s.r2.dev", accountID)
	if usageTok, uErr := flow.cfCreateUsageToken(ctx, b, accountID); uErr == nil {
		res.ApiToken = usageTok
		fmt.Printf("[cf][续跑 %s] 用量查询 token 已建（含 Account Analytics 读权限）\n", email)
	} else {
		res.ApiToken = tok
		fmt.Printf("[cf][续跑 %s] 用量查询 token 建失败（%v），沿用 S3 token —— 面板「用量查询」会报权限不足\n", email, uErr)
	}
	if sErr := flow.cfStudioImport(res); sErr != nil {
		fmt.Printf("[cf][续跑 %s] 面板入库失败: %v\n", email, sErr)
	} else {
		res.StudioImported = true
	}
	res.OK = true
	saveCFResult(cfg, res)
	return res.AccessKeyID != ""
}

// runCLICFFill 补齐「已注册但 R2 没配好」的 CF 账号。
//
// 场景：注册成功但支付/开通那一步失败，账号在 CF 里已经存在，
// 再跑完整注册会失败。这里扫本地 results 目录，
// 找出「有 accountID 但没 bucket 或没 AK」的账号，逐个续跑补齐。
func runCLICFFill(limit int, onlyEmail string) {
	cfg := loadCLIConfig()
	cfg.applyDefaults()
	ctx := context.Background()
	mailClient := NewHotmailHTTPClient(30 * time.Second)
	store := prepareCFStore(cfg)

	dir := filepath.Join(cfTestDir(cfg), "results")
	rows := readCFAccountsCSV(filepath.Join(dir, "cf-accounts.txt"), "----")
	credRows := readCFAccountsCSV(filepath.Join(dir, "cf-s3-credentials.txt"), "----")
	if len(rows) == 0 {
		fmt.Println("[cf-fill] 本地没有已注册的 CF 账号")
		return
	}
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
		// 已经配好 bucket + AK 的跳过
		if cl, ok := credRows[email]; ok {
			cf := strings.Split(cl, "----")
			if len(cf) >= 7 && cf[3] != "" && cf[5] != "" {
				continue
			}
		}
		list = append(list, todo{email: email, password: f[1], accountID: f[2]})
	}
	fmt.Printf("[cf-fill] 需要补齐 %d 个账号\n", len(list))
	if onlyEmail != "" {
		filtered := list[:0]
		for _, it := range list {
			if strings.EqualFold(it.email, onlyEmail) {
				filtered = append(filtered, it)
			}
		}
		list = filtered
		fmt.Printf("[cf-fill] 只处理 %s，命中 %d 个\n", onlyEmail, len(list))
	}
	if limit > 0 && len(list) > limit {
		list = list[:limit]
	}
	ok, fail := 0, 0
	for _, it := range list {
		res := &CFResult{
			Email:     it.email,
			Password:  it.password,
			AccountID: it.accountID,
			CreatedAt: time.Now(),
		}
		var acc *HotmailAccount
		if poolAcc := cfPoolFindAccount(cfg.HotmailPool, it.email); poolAcc != nil {
			acc = poolAcc
		}
		if cfResumeR2ForAccount(ctx, cfg, it.email, res, mailClient, acc) {
			ok++
			fmt.Printf("[cf-fill] 完成 %d：%s bucket=%s\n", ok, it.email, res.Bucket)
			if acc != nil {
				if idx := cfPoolIndexOf(cfg.HotmailPool, it.email); idx >= 0 {
					store.MarkPlatformUsed(PlatformCloudflare, idx, it.email, "cf-"+it.accountID, "")
				}
			}
		} else {
			fail++
			fmt.Printf("[cf-fill] 失败 %d：%s\n", fail, it.email)
		}
	}
	fmt.Printf("[cf-fill] 结束：完成 %d，失败 %d\n", ok, fail)
}

// cfPoolIndexOf 在号池里按邮箱找下标，找不到返回 -1。
func cfPoolIndexOf(poolPath, email string) int {
	pool, err := LoadHotmailPool(poolPath)
	if err != nil {
		return -1
	}
	for i := range pool.Accounts {
		if strings.EqualFold(pool.Accounts[i].Email, email) {
			return i
		}
	}
	return -1
}
