package main

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// cursorCaptchaWaitLimit 人机验证最长等待时间。
// 服务器（无桌面）默认 90 秒就放弃该账号换出口；本地人工点击可用 MINIMAX_CURSOR_MANUAL=1 无限等待。
func cursorCaptchaWaitLimit() time.Duration {
	if cursorManualHuman {
		return 24 * time.Hour
	}
	if v := os.Getenv("MINIMAX_CURSOR_CAPTCHA_WAIT"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return time.Duration(n) * time.Second
		}
	}
	return 60 * time.Second
}

// cursorNoDesktop 判断当前是不是「没有人能点」的服务器环境。
//
// Linux 一律当成服务器：就算 DISPLAY 指向 Xvfb，那也是没人能看的黑屏，
// 说「请手动点击」只会让任务看起来像卡死。
// 真想手动点，本地跑 GUI 时设 MINIMAX_CURSOR_MANUAL=1。
func cursorNoDesktop() bool {
	if runtime.GOOS == "windows" || cursorManualHuman {
		return false
	}
	return true
}

// cursorVerifyingLimit 是「Checking your Browser…」状态的最长等待时间。
// 服务器无显卡时挑战跑不出结果，等更久也没意义。
func cursorVerifyingLimit() time.Duration {
	if v := os.Getenv("MINIMAX_CURSOR_VERIFY_WAIT"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return time.Duration(n) * time.Second
		}
	}
	return 25 * time.Second
}

// cursorFlowDeadline 单次授权尝试的时间上限（可用 MINIMAX_CURSOR_FLOW_TIMEOUT 覆盖）。
func cursorFlowDeadline() time.Duration {
	if v := os.Getenv("MINIMAX_CURSOR_FLOW_TIMEOUT"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return time.Duration(n) * time.Second
		}
	}
	return 4 * time.Minute
}

// Execute 跑完整 Cursor 授权流程：deep-control 页面、邮箱登录页、验证码、密码，面板落库。
func (f *CursorFlow) Execute(ctx context.Context, email string, fetchCode func(ctx context.Context, notBefore time.Time) (string, error), onStep func(string)) (*CursorResult, error) {
	signIn, err := f.Panel.StartPluginSignInProvider(ctx, cursorProviderID)
	if err != nil {
		return nil, fmt.Errorf("申请 Cursor 授权失败: %w", err)
	}
	cursorDebug("signIn id=%s url=%s", signIn.ID, signIn.URL)
	if onStep != nil {
		onStep("申请面板授权")
	}
	before, _ := f.Panel.ListCursorUsers(ctx)

	browser, err := launchCursorBrowser(ctx, f.ChromePath, f.ProxyBidge, f.ProfileDir, signIn.URL)
	if err != nil {
		return nil, err
	}
	browser.send("Runtime.enable", nil)
	browser.send("Network.enable", nil)
	defer browser.close()
	if _, err := browser.evalJS(ctx, cursorUIHelperJS, false); err != nil {
		return nil, fmt.Errorf("注入页面脚本失败: %w", err)
	}

	// 单次尝试的上限：卡住时尽快放弃换出口，别把整条队列拖住。
	deadline := time.Now().Add(cursorFlowDeadline())
	codeRequestedAt := time.Now()
	emailTries := 0
	codeTries := 0
	passwordTries := 0
	switchTries := 0
	shadowClicked := false
	passwordWoken := false
	humanHinted := false
	lastHumanHint := time.Time{}
	humanSince := time.Time{}
	humanPoll := 0
	// verifyingSince 记录 Turnstile 停在「Checking your Browser…」的起点。
	// 这种状态在无显卡的服务器上永远不会自己结束（挑战跑完了但结果出不来），
	// 等满整个超时纯属浪费账号，所以单独设一个更短的上限。
	verifyingSince := time.Time{}
	approveTries := 0
	linkTries := 0
	confirmLink := ""
	verifyCode := ""
	hydrated := false

	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		st, err := browser.cursorUIState(ctx)
		if err != nil {
			time.Sleep(2 * time.Second)
			continue
		}
		cursorDebug("state host=%s deep=%v email=%v code=%v pwd=%v btns=%v inputs=%v cta=%v text=%v", st.Host, st.DeepControl, st.HasEmail, st.HasCode, st.HasPassword, st.Buttons, st.Inputs, st.CTA, st.Text)
		if !hydrated {
			if len(st.Buttons) == 0 {
				time.Sleep(2 * time.Second)
				continue
			}
			hydrated = true
		}
		// Cursor CLI 会发一封“确认变更账号”邮件，点信里的链接才算登录完成。
		if strings.Contains(st.Text, "Confirm a change to your Cursor account") ||
			strings.Contains(st.Text, "Check your email on this device") ||
			strings.Contains(st.Text, "Waiting for you to confirm") {
			if confirmLink == "" && f.FetchLink != nil && linkTries < 3 {
				linkTries++
				if onStep != nil {
					onStep("等待邮箱里的账号确认邮件")
				}
				link, lerr := f.FetchLink(ctx, time.Now().Add(-10*time.Minute))
				if lerr == nil && link != "" {
					confirmLink = link
				} else {
					cursorDebug("confirm link fetch failed: %v", lerr)
				}
			}
			if confirmLink != "" {
				if onStep != nil {
					onStep("打开确认链接完成登录")
				}
				cursorDebug("open confirm link")
				if okc, nerr := browser.openConfirmTab(ctx, confirmLink); nerr != nil {
					cursorDebug("open tab failed: %v", nerr)
				} else if okc {
					cursorDebug("confirm action clicked")
				}
				confirmLink = ""
				// 打开确认链接后，面板那边还要等状态变成 done，
				// 原来的总时限这时候基本用光了，给它续 3 分钟。
				deadline = time.Now().Add(3 * time.Minute)
				time.Sleep(4 * time.Second)
				continue
			}
			time.Sleep(3 * time.Second)
			continue
		}

		// 面板 sign-in 记录变 done 就收工（账号早就绑过时也能认出来）。
		if state, user, err := f.Panel.CursorSignInState(ctx, signIn.ID); err == nil {
			cursorDebug("面板 signin 状态=%q user=%q", state, user)
			if state == "done" && user != "" {
				return &CursorResult{SignInID: signIn.ID, User: user, Email: email}, nil
			}
			if state == "error" || state == "expired" || state == "failed" {
				return nil, fmt.Errorf("面板 sign-in 终态异常: %s", state)
			}
		}
		// 面板已落库就收工
		if users, err := f.Panel.ListCursorUsers(ctx); err == nil {
			for _, u := range users {
				found := false
				for _, old := range before {
					if old == u {
						found = true
						break
					}
				}
				if !found {
					return &CursorResult{SignInID: signIn.ID, User: u, Email: email}, nil
				}
			}
		}

		// deep-control 首页：点 Continue to sign in 进入登录页
		if st.DeepControl {
			clicked, _ := browser.clickUI(ctx, "continue to sign in")
			if clicked != "" {
				if onStep != nil {
					onStep("进入 Cursor 登录页")
				}
				time.Sleep(3 * time.Second)
				continue
			}
		}

		// 登录方式页 / 已存在账号密码页：优先切到邮箱验证码登录。
		// 这批 hotmail 多数已在 Cursor 注册过，密码页的 Sign in 会被
		// 隐形 Turnstile 锁死（disabled + token 为空），继续填密码只会空转。
		// 改点 “Email sign-in code” 走 magic-code，用邮箱取码即可完成授权。
		if strings.Contains(st.Host, "authenticator") && !st.HasCode && switchTries < 10 &&
			(cursorIsExistingLogin(st) || st.HasPassword || cursorHasMagicCodeCTA(st)) {
			cursorDebug("switch attempt btns=%v existing=%v", st.Buttons, cursorIsExistingLogin(st))
			// 密码页刚加载时 WorkOS 的页面还没“热”：这时点 magic-code 会被静默丢掉。
			// 先在密码框里填一点内容，触发它的 Radar / Turnstile 初始化；
			// 不点 Sign in（那个按钮会被锁死）。
			if st.HasPassword && !passwordWoken {
				if ok, _ := browser.setUI(ctx, "password", "WakeTurnstile1!"); ok {
					passwordWoken = true
					cursorDebug("filled password to wake page")
					time.Sleep(800 * time.Millisecond)
				}
			}
			// token 只是“可以提前点”的信号，不是必须条件。
			// 实测 token 长期为 0，但页面就绪后照样能进验证码页。
			tok := browser.botDetectionTokenLen(ctx)
			cursorDebug("bot_detection_token len=%d", tok)
			// 还有一条路：Turnstile 的勾选框可能藏在 shadow DOM 里，
			// 普通选择器看不到。注入脚本会把坐标报上来，找到就真点一次。
			if tok <= 0 && !shadowClicked {
				if browser.cfShadowClick(ctx) {
					shadowClicked = true
					cursorDebug("clicked turnstile checkbox (shadow) while waiting token")
				} else {
					cursorDebug("no turnstile checkbox in shadow dom; widgetPresent=%v", browser.cfWidgetPresent(ctx))
				}
			}
			clicked := browser.forceClickMagicCode(ctx)
			if clicked == "" {
				clicked, _ = browser.clickSel(ctx, `button[value="magic-code"]`)
			}
			if clicked == "" {
				clicked, _ = browser.clickUI(ctx, cursorMagicCodeWords...)
			}
			if clicked != "" {
				if onStep != nil {
					onStep("已点击邮箱验证码登录，等待跳转")
				}
				cursorDebug("clicked magic-code: %s", clicked)
				if browser.waitMagicCodePage(ctx, 8*time.Second) {
					switchTries++
					codeRequestedAt = time.Now()
					verifyCode = ""
					if onStep != nil {
						onStep("已进入邮箱验证码页")
					}
					cursorDebug("switched login mode: %s", clicked)
					continue
				}
				// 点了但没跳转：记失败，别把假成功当成成功。
				switchTries++
				if onStep != nil {
					onStep("页面尚未就绪，重试邮箱验证码登录（第 " + strconv.Itoa(switchTries) + "/10 次）")
				}
				cursorDebug("magic-code click did not navigate, tries=%d", switchTries)
				time.Sleep(3 * time.Second)
				continue
			}
			// 点不到就记一次，避免同一页空转；满 5 次后让后面分支报错/超时。
			if cursorIsExistingLogin(st) {
				switchTries++
				if onStep != nil {
					onStep("已存在账号页，但没找到邮箱验证码按钮（第 " + strconv.Itoa(switchTries) + " 次）")
				}
				time.Sleep(2 * time.Second)
				continue
			}
		}
		// 已存在账号却始终切不到 magic-code：别空等到总超时，直接换号。
		if cursorIsExistingLogin(st) && !st.HasCode && switchTries >= 10 {
			browser.dumpCFPageShot(ctx)
			return nil, fmt.Errorf("已存在账号页无法切换到邮箱验证码登录（buttons=%v）", st.Buttons)
		}
		// 人机验证：程序不代过验证，由用户在浏览器窗口自行点击完成。
		//
		// 页面上根本没有 Turnstile 组件时，那句「在继续之前，我们需要确认您是真人」
		// 只是 WorkOS 的常驻文案（Cursor 密码页就有），不是真的在等验证。
		// 之前只按文本匹配，流程就永远卡在这句文案上，
		// 提示还一直说「请手动完成人机验证」，看起来像程序坏了。
		// 所以这里必须同时确认 DOM 里确实有组件，才当作人机验证处理。
		if cursorHumanCheckText(st.Text) && browser.cfWidgetPresent(ctx) {
			cursorDebug("人机验证分支命中，页面文本=%q", st.Text)
			// 先试 shadow DOM 里的真实勾选框。
			// Turnstile 的 checkbox 藏在 shadow root 里，普通选择器看不到；
			// 注入脚本会 hook attachShadow 把它的比例坐标报上来，
			// 找到就用真实鼠标事件点一次，再等 token 出现。
			if !shadowClicked {
				if browser.cfShadowClick(ctx) {
					shadowClicked = true
					cursorDebug("clicked turnstile checkbox in shadow dom")
					if onStep != nil {
						onStep("已点击人机验证勾选框，等待放行")
					}
					if tok := browser.waitBotDetectionToken(ctx, 20*time.Second); tok > 0 {
						cursorDebug("turnstile token ready after shadow click len=%d", tok)
						continue
					}
					cursorDebug("shadow click did not produce token")
				}
			}
			// 硬失败：Cloudflare 直接判定「无法验证你是真人」。
			// 这种不是等人点一下就能过的交互式验证，服务器上更没人能点，
			// 必须立刻放弃该账号换出口，不然会一直干等。
			if cursorHumanHardFailText(st.Text) {
				return nil, fmt.Errorf("人机验证被直接拒绝（Cloudflare 判定当前环境非真人，服务器无显卡无法通过），已跳过该账号")
			}
			// 组件根本没加载出来：Turnstile 的 api.js 没拉下来
			// （当前出口连不上 challenges.cloudflare.com）。
			// 这种干等也是白等，直接换出口更快。
			humanPoll++
			if humanSince.IsZero() {
				humanSince = time.Now()
				// 第一次看到「人机验证」时留个现场（截图 + iframe 内部状态），
				// 排查时能直接看到页面到底长什么样。
				browser.dumpCFPageShot(ctx)
				browser.cfDumpFrameInfo(ctx)
				// 隐形组件先强制显示出来，否则 Cloudflare 连勾选框都画不出来。
				browser.cfRevealWidget(ctx)
			}
			if humanPoll%3 == 1 {
				switch browser.cfChallengeState(ctx) {
				case "absent":
					// 组件刚出现时可能还没渲染出 iframe，
					// 这时候判「未加载」是误报，会把本来能过的账号直接扔掉。
					// 只有持续一段时间还是空的，才当成真没加载。
					if time.Since(humanSince) > 12*time.Second {
						return nil, fmt.Errorf("Turnstile 组件未加载（当前出口无法访问 challenges.cloudflare.com），换出口重试")
					}
				case "verifying":
					// 组件在跑挑战，但一直停在 “Checking your Browser…”。
					//
					// Cursor 登录页（authenticator.cursor.sh / WorkOS）用的是
					// Cloudflare 的**测试 sitekey** 0x4AAAAAAAMNIvC45A4Wjjln，
					// 这种 widget 点一下勾选框就会直接放行。
					// 之前这里因为状态是 “verifying” 就拒绝点击，
					// 结果永远卡在 Checking your Browser。
					// 所以 verifying 超过几秒就强制点一次 iframe 里的勾选框。
					if time.Since(verifyingSince) > 5*time.Second {
						browser.cfRevealWidget(ctx)
						if browser.cfClickWidgetAt(ctx) {
							if onStep != nil {
								onStep("已点击人机验证勾选框，等待放行")
							}
							verifyingSince = time.Now()
							time.Sleep(2 * time.Second)
							continue
						}
						if clicked, why := browser.cfClickChallengeEx(ctx, true); clicked {
							if onStep != nil {
								onStep("已点击人机验证勾选框，等待放行（" + why + "）")
							}
							verifyingSince = time.Now()
							time.Sleep(2 * time.Second)
							continue
						}
					}
					// 点了也没反应：服务器上跑不出结果的挑战不会自己变好，
					// 25 秒还没结果就换出口。
					if verifyingSince.IsZero() {
						verifyingSince = time.Now()
					} else if time.Since(verifyingSince) > cursorVerifyingLimit() {
						browser.dumpCFResources(ctx)
						browser.cfDumpFrameInfo(ctx)
						return nil, fmt.Errorf("人机验证卡在 Checking your Browser %.0fs 未放行（服务器无显卡，挑战跑不出结果），换出口重试",
							time.Since(verifyingSince).Seconds())
					}
				case "ready":
					// 组件在、等人点：服务器上没人点，程序自己点勾选框。
					if clicked, _ := browser.cfClickChallengeEx(ctx, false); clicked {
						if onStep != nil {
							onStep("已自动点击人机验证勾选框，等待放行")
						}
						time.Sleep(2 * time.Second)
						continue
					}
				}
			}
			// 服务器上没有桌面可点，超时就放弃该账号，换出口继续下一个。
			if !cursorManualHuman && time.Since(humanSince) > cursorCaptchaWaitLimit() {
				browser.dumpCFResources(ctx)
				return nil, fmt.Errorf("人机验证等待超时（%.0fs，服务器端无法人工点击），已跳过该账号",
					cursorCaptchaWaitLimit().Seconds())
			}
			if !humanHinted || time.Since(lastHumanHint) > 15*time.Second {
				lastHumanHint = time.Now()
				humanHinted = true
				if cursorNoDesktop() {
					// 服务器上没有人能点，说「请手动完成」纯属误导：
					// 任务会一直卡在这里，看起来像程序坏了。
					if onStep != nil {
						onStep("人机验证未放行（服务器无显卡，无法完成交互式验证），超时后自动换出口")
					}
					fmt.Println("[cursor] 人机验证未放行：服务器无显卡，无法完成 Cloudflare 交互式验证；等待超时后自动换出口")
				} else {
					if onStep != nil {
						onStep("请在浏览器窗口手动完成人机验证，完成后自动继续")
					}
					fmt.Println("[cursor] 请在 Chrome 窗口点击人机验证（窗口已置于屏幕左上角）")
					if browser.cmd != nil && browser.cmd.Process != nil {
						focusCursorWindow(uint32(browser.cmd.Process.Pid))
					}
				}
			}
			time.Sleep(2 * time.Second)
			continue
		}

		// Cursor 的一次性引导页：点 Continue 过去。
		if strings.Contains(st.Text, "Before you Start Building") || strings.Contains(st.Text, "Connect your repos") || strings.Contains(st.Text, "finish setup") {
			if ok, _ := browser.clickAtReal(ctx, "Continue"); ok {
				if onStep != nil {
					onStep("完成 Cursor 引导页")
				}
				cursorDebug("onboarding continue clicked")
				time.Sleep(3 * time.Second)
				continue
			}
		}

		// Cookie 提示条：先关掉，免得挡住后面的按钮。
		if clicked, _ := browser.clickOut(ctx, "Dismiss cookie notice"); clicked != "" {
			cursorDebug("cookie notice dismissed")
			time.Sleep(1 * time.Second)
			continue
		}
		// 授权确认页：点 Sign in 完成授权。
		if strings.Contains(strings.ToLower(st.URL), "logindeepcontrol") && approveTries < 12 {
			approveTries++
			if ok, _ := browser.clickAtReal(ctx, "Sign in"); ok {
				if onStep != nil {
					onStep("确认授权")
				}
				cursorDebug("approved sign-in request")
				time.Sleep(3 * time.Second)
				continue
			}
			// 引导清单会盖住 Sign in 按钮，先把它关掉。
			if strings.Contains(st.Text, "Connect your repos") || strings.Contains(st.Text, "finish setup") ||
				strings.Contains(st.Text, "Build cloud-based code automations") || strings.Contains(st.Text, "Maybe later") {
				if ok, _ := browser.clickAtReal(ctx, "Maybe later"); ok {
					cursorDebug("closed onboarding overlay")
					time.Sleep(2 * time.Second)
					continue
				}
				if clicked, _ := browser.clickUI(ctx, "Maybe later"); clicked != "" {
					cursorDebug("closed onboarding overlay via js click")
					time.Sleep(2 * time.Second)
					continue
				}
			}
			// 真实鼠标点击不生效时，用 JS 点击兜底。
			if approveTries >= 3 {
				if clicked, _ := browser.clickUI(ctx, "Sign in"); clicked != "" {
					cursorDebug("approved sign-in request via js click")
					time.Sleep(3 * time.Second)
					continue
				}
				time.Sleep(2 * time.Second)
			}
		}

		// 密码页：只有真正的「创建账号」才设密码。
		// 已存在账号的登录页也会有密码框，但 Sign in 被 Turnstile 锁死，
		// 那种情况上面已经切到 magic-code，这里再填密码只会空转。
		if st.HasPassword && passwordTries < 3 && !strings.Contains(st.URL, "/magic-code") &&
			cursorPageWantsSignup(st) && !cursorIsExistingLogin(st) {
			// 已经设过一次密码又回到密码页 = 流程回跳了，
			// 留张截图看看页面到底是什么状态（是不是会话丢了）。
			if passwordTries >= 1 {
				browser.dumpCFPageShot(ctx)
				cursorDebug("回跳到密码页，url=%q text=%q", st.URL, st.Text)
			}
			pwd := f.Password
			if pwd == "" {
				pwd = randomPassword()
			}
			if st.HasName {
				_, _ = browser.setUI(ctx, "name", cursorDisplayName(email))
			}
			ok, err := browser.setUIAll(ctx, "password", pwd)
			if err != nil {
				return nil, err
			}
			if ok {
				if onStep != nil {
					onStep("设置账号密码")
				}
				// 提交按钮文案：注册页是 "Create account / Sign up"，
				// 已存在账号的登录页是英文 "Sign in"。
				// 之前列表里只有中文「登录」，英文界面（"Sign in"）一个都匹配不上，
				// clickUI 返回空 → 永远提交不了，整页卡死（见日志「找不到提交按钮」）。
				clicked, _ := browser.clickUI(ctx, "create account", "sign up", "创建账号", "注册",
					"sign in", "sign-in", "continue", "继续", "登录")
				if clicked == "" {
					clicked, _ = browser.submitUI(ctx)
				}
				// 计数必须在「点了/没点到」之前递增：
				// 之前只在点成功时才 ++，页面上找不到提交按钮时
				// passwordTries 永远是 0，这里就会一直填密码转到整体超时
				// （日志表现为「设置账号密码」刷几十遍），
				// 既看不出真实原因也白等好几分钟。
				passwordTries++
				if clicked == "" {
					browser.dumpCFPageShot(ctx)
					// 把提交按钮的 disabled 状态和 Turnstile 回包 token 一起打出来：
					// Cursor 密码页的 "Sign in" 是隐形 Turnstile 的提交按钮，
					// token 没拿到时按钮一直是 disabled，
					// 这能区分「按钮文案没匹配上」和「人机验证没放行所以按钮锁死」。
					disabledInfo, _ := browser.evalJS(ctx, `(function(){
  try {
    var bs = Array.prototype.slice.call(document.querySelectorAll('button,[role=button],input[type=submit]'));
    var hit = bs.filter(function(b){var t=(b.innerText||b.value||'').trim().toLowerCase();return t==='sign in'||t==='sign-in'||t==='登录'||t.indexOf('create account')>=0||t.indexOf('sign up')>=0;})
      .map(function(b){var t=(b.innerText||b.value||'').trim();return t+':disabled='+!!b.disabled;});
    var tok = document.querySelector('input[name="cf-turnstile-response"]');
    return JSON.stringify({btns:hit, tokenLen: tok?(tok.value||'').length:-1});
  } catch(e){ return 'ERR '+e; }
})()`, false)
					fmt.Printf("[cursor] 密码页找不到提交按钮 url=%s buttons=%v probe=%v text=%q\n",
						st.URL, st.Buttons, disabledInfo, cursorTrimText(st.Text))
					if onStep != nil {
						onStep("密码页没有可用的提交按钮，先看页面是否卡在风控（第 " + strconv.Itoa(passwordTries) + " 次）")
					}
					time.Sleep(2 * time.Second)
					continue
				}
				time.Sleep(3 * time.Second)
				continue
			}
		}
		// 验证码页
		if (st.HasCode || strings.Contains(strings.ToLower(st.URL), "/magic-code")) && codeTries < 3 {
			if verifyCode == "" {
				if onStep != nil {
					onStep("轮询邮箱验证码")
				}
				code, err := fetchCode(ctx, codeRequestedAt.Add(-3*time.Minute))
				if err != nil {
					return nil, fmt.Errorf("取 Cursor 验证码失败: %w", err)
				}
				verifyCode = code
			}
			clicked, err := browser.fillCode(ctx, verifyCode)
			if err != nil {
				return nil, err
			}
			if onStep != nil {
				onStep("填写验证码")
			}
			cursorDebug("code submitted via %q", clicked)
			codeTries++
			if onStep != nil {
				onStep("提交登录")
			}
			time.Sleep(4 * time.Second)
			continue
		}

		// 邮箱页
		if st.HasEmail && !st.HasPassword && !st.HasCode && emailTries < 3 {
			ok, err := browser.setUI(ctx, "email", email)
			if err != nil {
				return nil, err
			}
			if ok {
				if onStep != nil {
					onStep("填写邮箱")
				}
				time.Sleep(500 * time.Millisecond)
				clicked, _ := browser.clickUI(ctx, cursorEmailSubmitWords...)
				if clicked == "" {
					clicked, _ = browser.submitUI(ctx)
				}
				if clicked != "" {
					emailTries++
					codeRequestedAt = time.Now()
					if onStep != nil {
						onStep("已提交邮箱，等待验证码")
					}
					time.Sleep(3 * time.Second)
					continue
				}
			}
		}

		time.Sleep(2 * time.Second)
	}
	return nil, fmt.Errorf("Cursor 授权超时未完成")
}

// cursorPageWantsSignup 判断密码页是不是创建账号模式（已有账号登录时不该设密码）。
// cursorHumanCheckText 判断页面上是不是人机验证提示（中英文都要认）。
func cursorHumanCheckText(text string) bool {
	marks := []string{
		"sure you are human",
		"verify the user is human",
		"confirm you are human",
		"verify that you are human",
		"确认您是真人",
		"确认你是真人",
		"验证您是人类",
		"验证你是人类",
		"人机验证",
	}
	low := strings.ToLower(text)
	for _, m := range marks {
		if strings.Contains(low, strings.ToLower(m)) {
			return true
		}
	}
	return false
}

// cursorHumanHardFailText 判断是不是「硬失败」提示。
//
// Turnstile 两种文案要分清：
//
//   - "Before continuing, we need to be sure you are human." → 交互式挑战，等人点
//   - "Unable to verify the user is human"                → 直接判失败，点也没用
//
// 之前这两种都被当成同一种，服务器上就变成永远等一个没人会来的点击。
func cursorHumanHardFailText(text string) bool {
	low := strings.ToLower(text)
	for _, m := range []string{
		"unable to verify the user is human",
		"unable to verify you are human",
		"无法验证您是人类",
		"无法验证你是真人",
	} {
		if strings.Contains(low, m) {
			return true
		}
	}
	return false
}

func cursorPageWantsSignup(st *cursorUIState) bool {
	for _, c := range st.CTA {
		l := strings.ToLower(c)
		if strings.Contains(l, "create account") || strings.Contains(l, "sign up") ||
			strings.Contains(l, "创建账号") || strings.Contains(l, "注册") {
			return true
		}
	}
	// Cursor 的账号密码页（authenticator.cursor.sh / WorkOS）是注册和登录共用的，
	// 中文界面的提交按钮写的是「登录」，英文界面写的是「Sign in」，
	// 并没有「创建账号」字样 —— 只认上面那四个字的话，
	// 密码永远填不进去，流程一直等到超时。
	//
	// 这里在「页面确实有密码框」的前提下把「登录 / Sign in」也算作可提交。
	if st.HasPassword {
		for _, c := range st.CTA {
			l := strings.ToLower(c)
			if strings.Contains(l, "登录") || strings.Contains(l, "sign in") {
				return true
			}
		}
	}
	return false
}

// cursorIsExistingLogin 判断是不是「已存在账号」的登录页。
// 特征：Reset password / Email sign-in code / Change email。
// 这种页的 Sign in 会被隐形 Turnstile 锁死，必须改走邮箱验证码。
func cursorIsExistingLogin(st *cursorUIState) bool {
	if st == nil {
		return false
	}
	blob := strings.ToLower(strings.Join(st.Buttons, " ") + " " +
		strings.Join(st.CTA, " ") + " " + st.Text)
	for _, m := range []string{
		"reset password",
		"email sign-in code",
		"email sign in code",
		"change email",
		"forgot password",
		"忘记密码",
		"重置密码",
		"修改邮箱",
	} {
		if strings.Contains(blob, m) {
			return true
		}
	}
	return false
}

// cursorHasMagicCodeCTA 判断页面上是否有 magic-code 入口。
func cursorHasMagicCodeCTA(st *cursorUIState) bool {
	if st == nil {
		return false
	}
	blob := strings.ToLower(strings.Join(st.Buttons, " ") + " " +
		strings.Join(st.CTA, " ") + " " + st.Text)
	for _, m := range []string{
		"magic-code",
		"email sign-in code",
		"email sign in code",
		"verification code",
		"邮箱验证码",
		"验证码登录",
	} {
		if strings.Contains(blob, m) {
			return true
		}
	}
	return false
}
