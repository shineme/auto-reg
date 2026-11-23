package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"
)

// cursorUIState 是 Cursor 页面（deep-control / authenticator）的快照。
type cursorUIState struct {
	URL         string   `json:"url"`
	Host        string   `json:"host"`
	HasEmail    bool     `json:"hasEmail"`
	HasCode     bool     `json:"hasCode"`
	HasPassword bool     `json:"hasPassword"`
	HasName     bool     `json:"hasName"`
	Buttons     []string `json:"buttons"`
	BtnsHTML    []string `json:"btnsHtml"`
	CTA         []string `json:"cta"`
	Inputs      []string `json:"inputs"`
	Text        string   `json:"text"`
	DeepControl bool     `json:"deepControl"`
	SignedIn    bool     `json:"signedIn"`
}

// cursorUIHelperJS 注入页面，负责找输入框、点按钮、读状态。
const cursorUIHelperJS = `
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
    return st.visibility !== 'hidden' && st.display !== 'none' && st.opacity !== '0';
  }
  function firstVisible(list) {
    for (var i = 0; i < list.length; i++) { if (visible(list[i])) { return list[i]; } }
    return null;
  }
  function pick(kind) {
    var sels;
    if (kind === 'email') {
      sels = ['input[name=email]', 'input[type=email]', 'input[id*=email i]', 'input[autocomplete=email]', 'input[placeholder*=mail i]'];
    } else if (kind === 'code') {
      sels = ['input[autocomplete=one-time-code]', 'input[name=code]', 'input[id*=code i]', 'input[placeholder*=code i]', 'input[name*=otp i]', 'input[inputmode=numeric]', "input[maxlength='6']"];
    } else if (kind === 'password') {
      sels = ['input[type=password]', 'input[name=password]', 'input[id*=password i]'];
    } else {
      sels = ['input[name=name]', 'input[id*=name i]', 'input[autocomplete=name]', 'input[placeholder*=name i]'];
    }
    for (var i = 0; i < sels.length; i++) {
      var el = firstVisible(Array.prototype.slice.call(document.querySelectorAll(sels[i])));
      if (el) { return el; }
    }
    if (kind === 'code') {
      // magic-code 页的汇总输入框经常被 CSS 藏起来（opacity:0），
      // 真正可见的是一排无 name 的 digit box；不能因为 visible=false 就漏判。
      var fb = document.querySelector('input[name=code], input[autocomplete=one-time-code]');
      if (fb) { return fb; }
      var boxes = Array.prototype.slice.call(document.querySelectorAll('input[type=text],input[inputmode=numeric]'))
        .filter(function (i) {
          if (!i || i.disabled) return false;
          if (i.name === 'email' || i.type === 'password' || i.type === 'hidden') return false;
          var r = i.getBoundingClientRect();
          return r.width > 0 && r.height > 0;
        });
      if (boxes.length >= 4) { return boxes[0]; }
    }
    return null;
  }
  window.__mmSet = function (kind, value) {
    var el = pick(kind);
    if (!el) { return false; }
    el.focus();
    setNativeValue(el, value);
    return true;
  };
  window.__mmClick = function (words) {
    var all = Array.prototype.slice.call(document.querySelectorAll('button, a[role=button], [role=button], input[type=submit]'));
    for (var w = 0; w < words.length; w++) {
      var word = words[w].toLowerCase();
      for (var i = 0; i < all.length; i++) {
        var el = all[i];
        if (!visible(el)) { continue; }
        var t = (el.innerText || el.value || el.textContent || '').trim().toLowerCase();
        if (t === word) { el.click(); return t; }
      }
    }
    for (var w2 = 0; w2 < words.length; w2++) {
      var sub = words[w2].toLowerCase();
      for (var i2 = 0; i2 < all.length; i2++) {
        var el2 = all[i2];
        if (!visible(el2)) { continue; }
        var t2 = (el2.innerText || el2.value || el2.textContent || '').trim().toLowerCase();
        if (t2 && t2.indexOf(sub) >= 0) { el2.click(); return t2; }
      }
    }
    return '';
  };
  window.__mmFillCode = function (value) {
    var digits = String(value).split('');
    var el = document.querySelector('input[name=code]');
    if (el) { el.focus(); setNativeValue(el, value); }
    var boxes = Array.prototype.slice.call(document.querySelectorAll('input[type=text]'))
      .filter(function (i) { return visible(i) && !i.name; });
    for (var i = 0; i < boxes.length && i < digits.length; i++) {
      setNativeValue(boxes[i], digits[i]);
    }
    if (el) { return true; }
    return boxes.length > 0;
  };
  window.__mmClickOut = function (text) {
    var want = String(text).trim().toLowerCase();
    var all = Array.prototype.slice.call(document.querySelectorAll('button, a[role=button], [role=button]'));
    for (var i = 0; i < all.length; i++) {
      var el = all[i];
      if (!visible(el)) { continue; }
      if (el.closest && el.closest('#onetrust-consent-sdk, .onetrust-pc-dark-filter, #ot-sdk-container')) { continue; }
      var t = (el.innerText || el.getAttribute('aria-label') || el.value || el.title || el.textContent || '').trim();
      if (t.toLowerCase() === want) { el.click(); return t; }
    }
    return '';
  };
  window.__mmRect = function (text) {
    var want = String(text).trim().toLowerCase();
    var all = Array.prototype.slice.call(document.querySelectorAll('button, a[role=button], [role=button]'));
    // OneTrust 的同意框和全屏遮罩会挡住按钮，先让它们别挡路。
    var overlays = Array.prototype.slice.call(document.querySelectorAll(
      '#onetrust-consent-sdk, #ot-sdk-container, .onetrust-pc-dark-filter, .onetrust-pc-dark-overlay'));
    for (var oi = 0; oi < overlays.length; oi++) {
      try {
        overlays[oi].style.pointerEvents = 'none';
        overlays[oi].style.display = 'none';
      } catch (e) {}
    }
    for (var i = 0; i < all.length; i++) {
      var el = all[i];
      if (!visible(el)) { continue; }
      if (el.closest && el.closest('#onetrust-consent-sdk, #ot-sdk-container')) { continue; }
      var t = (el.innerText || el.getAttribute('aria-label') || el.value || el.title || '').trim();
      if (t.toLowerCase() === want) {
        try { el.scrollIntoView({ block: 'center', inline: 'center' }); } catch (e) {}
        var r = el.getBoundingClientRect();
        var cx = r.x + r.width / 2, cy = r.y + r.height / 2;
        var top = document.elementFromPoint(cx, cy);
        if (top && top !== el && !el.contains(top)) {
          var topInOverlay = top.closest && top.closest(
            '#onetrust-consent-sdk, #ot-sdk-container, .onetrust-pc-dark-filter, .onetrust-pc-dark-overlay');
          if (topInOverlay) {
            topInOverlay.style.pointerEvents = 'none';
            topInOverlay.style.display = 'none';
            top = document.elementFromPoint(cx, cy);
          }
        }
        if (top && top !== el && !el.contains(top)) {
          return { err: 'covered', x: cx, y: cy, top: top.tagName + '|' + (top.innerText || '').slice(0, 40) };
        }
        return { x: cx, y: cy };
      }
    }
    return { err: 'notfound' };
  };
  window.__mmSetAll = function (kind, value) {
    var sels = ['input[type=password]'];
    var n = 0;
    for (var i = 0; i < sels.length; i++) {
      var list = Array.prototype.slice.call(document.querySelectorAll(sels[i]));
      for (var j = 0; j < list.length; j++) {
        if (visible(list[j])) { setNativeValue(list[j], value); n++; }
      }
    }
    return n > 0;
  };
  window.__mmClickSel = function (sel) {
    var el = document.querySelector(sel);
    if (!el) { return ''; }
    el.click();
    return (el.innerText || el.value || '').trim();
  };
  window.__mmSubmit = function () {
    var all = Array.prototype.slice.call(document.querySelectorAll('button, input[type=submit]'))
      .filter(function (b) { return visible(b); })
      .filter(function (b) {
        var t = (b.innerText || b.value || '').trim().toLowerCase();
        return t && t.indexOf('cancel') < 0 && t.indexOf('取消') < 0 && t.indexOf('resend') < 0 && t.indexOf('重发') < 0;
      });
    if (!all.length) { return ''; }
    var last = all[all.length - 1];
    last.click();
    return (last.innerText || last.value || '').trim();
  };
  window.__mmState = function () {
    var email = pick('email');
    var code = pick('code');
    var pwd = pick('password');
    var name = pick('name');
    var btns = Array.prototype.slice.call(document.querySelectorAll('button'))
      .map(function (b) { return (b.innerText || '').trim(); })
      .filter(function (t) { return t.length > 0; });
    var body = (document.body && document.body.innerText) || '';
    var deep = false;
    for (var i = 0; i < btns.length; i++) {
      if (btns[i].toLowerCase().indexOf('continue to sign in') >= 0) { deep = true; }
    }
    var onMagic = /\/magic-code/i.test(location.href) ||
      /check your email|查看您的邮箱|输入发送到|enter the code|verification code/i.test(body);
    var hasCodeField = !!document.querySelector('input[name=code], input[autocomplete=one-time-code]');
    return {
      url: location.href,
      host: location.hostname,
      hasEmail: !!email,
      hasCode: !!code || onMagic || hasCodeField,
      hasPassword: !!pwd,
      hasName: !!name,
      buttons: btns.slice(0, 20),
      cta: Array.prototype.slice.call(document.querySelectorAll('button,[role=button],a,input[type=submit]')).map(function (e) { return [e.tagName, (e.innerText || e.getAttribute('aria-label') || e.value || '').trim().slice(0, 24), e.getAttribute('name') || '', e.getAttribute('value') || '', e.getAttribute('data-method') || ''].join('~'); }),
      inputs: Array.prototype.slice.call(document.querySelectorAll('input')).map(function (i) { return [i.type, i.name, i.id, i.placeholder, i.disabled ? 'disabled' : 'on', Math.round(i.getBoundingClientRect().width), (i.value || '').length].join('|'); }),
      text: body.slice(0, 2000),
      deepControl: deep,
      signedIn: /you'?re signed in|signed in to cursor|sign-in (is )?complete|授权成功|已登录/i.test(body)
    };
  };
})();
`

// cursorUIStateOf 读页面状态。
func (b *cursorBrowser) cursorUIState(ctx context.Context) (*cursorUIState, error) {
	href, _ := b.evalJS(ctx, "location.href", false)
	kind, _ := b.evalJS(ctx, "typeof window.__mmState", false)
	cursorDebug("href=%v typeof=%v", href, kind)
	v, err := b.evalJS(ctx, "window.__mmState ? window.__mmState() : null", false)
	if err != nil {
		cursorDebug("eval err=%v", err)
		return nil, err
	}
	m, ok := v.(map[string]any)
	if !ok {
		cursorDebug("raw=%v", v)
		if _, ierr := b.evalJS(ctx, cursorUIHelperJS, false); ierr == nil {
			return nil, fmt.Errorf("页面脚本已重新注入，稍后重试")
		}
		return nil, fmt.Errorf("页面状态读取失败")
	}
	raw, _ := json.Marshal(m)
	var st cursorUIState
	_ = json.Unmarshal(raw, &st)
	return &st, nil
}

// setUI 往页面里填值。
func (b *cursorBrowser) setUI(ctx context.Context, kind, value string) (bool, error) {
	v, err := b.evalJS(ctx, fmt.Sprintf("window.__mmSet(%q, %q)", kind, value), false)
	if err != nil {
		return false, err
	}
	ok, _ := v.(bool)
	return ok, nil
}

// clickUI 按关键词点按钮。
func (b *cursorBrowser) clickUI(ctx context.Context, words ...string) (string, error) {
	list, _ := json.Marshal(words)
	v, err := b.evalJS(ctx, "window.__mmClick("+string(list)+")", false)
	if err != nil {
		return "", err
	}
	s, _ := v.(string)
	return s, nil
}

// setUIAll 往页面里所有同类输入框填值（密码 + 确认密码）。
func (b *cursorBrowser) setUIAll(ctx context.Context, kind, value string) (bool, error) {
	v, err := b.evalJS(ctx, fmt.Sprintf("window.__mmSetAll(%q, %q)", kind, value), false)
	if err != nil {
		return false, err
	}
	ok, _ := v.(bool)
	return ok, nil
}

// clickSel 按 CSS 选择器直接点击元素。
func (b *cursorBrowser) clickSel(ctx context.Context, sel string) (string, error) {
	v, err := b.evalJS(ctx, fmt.Sprintf("window.__mmClickSel(%q)", sel), false)
	if err != nil {
		return "", err
	}
	s, _ := v.(string)
	return s, nil
}

// submitUI 点最后一个可见按钮（表单提交）。
func (b *cursorBrowser) submitUI(ctx context.Context) (string, error) {
	v, err := b.evalJS(ctx, "window.__mmSubmit ? window.__mmSubmit() : ''", false)
	if err != nil {
		return "", err
	}
	s, _ := v.(string)
	return s, nil
}

// cursorEmailSubmitWords 是在邮箱页点继续的候选文案（中英文都覆盖）。
var cursorEmailSubmitWords = []string{
	"continue with email", "continue with e-mail", "continue",
	"使用电子邮件继续", "继续", "使用电子邮件",
	"sign in", "sign up", "next", "下一步",
	"发送验证码", "send code",
}

// cursorCodeSubmitWords 是在验证码页点确认的候选文案。
var cursorCodeSubmitWords = []string{
	"verify", "continue", "submit", "confirm",
	"登录", "验证", "确认", "继续", "提交",
}

// cursorMagicCodeWords 是「邮箱验证码登录」按钮的候选文案。
// Cursor 已存在账号的密码页上，密码提交按钮会被 Turnstile 锁死，
// 必须改点这个按钮走 magic-code 路径。
var cursorMagicCodeWords = []string{
	"email sign-in code", "email sign in code", "email sign-in",
	"sign-in code", "sign in code", "magic code",
	"verification code", "验证码", "邮箱登录", "邮箱验证码", "验证码登录",
}

// forceClickMagicCode 强制点「邮箱验证码登录」。
// 不走 visible()/disabled 过滤：密码页的 Sign in 被 Turnstile 锁死时，
// 这个按钮通常仍可点；用文案/value 双通道定位，避免 CSS 选择器漏匹配。
func (b *cursorBrowser) forceClickMagicCode(ctx context.Context) string {
	// 注意：不要在这里用 bot_detection_token 做硬门槛。
	// 实测（本地 + VPS）token 经常一直是 0，但页面在后台完成风控后
	// magic-code 提交照样能成功；卡在 token 上反而永远进不去验证码页。
	if tokLen := b.botDetectionTokenLen(ctx); tokLen <= 0 {
		cursorDebug("magic-code click without bot_detection_token (allowed)")
	}
	// 先取按钮中心坐标，再发真实鼠标事件。
	// 之前只用 el.click()：日志里像点成功了，但 React/WorkOS 表单不跳转，
	// 页面一直停在密码页，最终被判「无法切换到邮箱验证码登录」。
	v, err := b.evalJS(ctx, `(function(){
  try {
    var byVal = document.querySelector('button[value="magic-code"], button[name="intent"][value="magic-code"], [value="magic-code"]');
    var words = ['email sign-in code','email sign in code','email sign-in','sign-in code','sign in code','magic code','verification code','验证码','邮箱登录','邮箱验证码','验证码登录'];
    var all = Array.prototype.slice.call(document.querySelectorAll('button, a[role=button], [role=button], input[type=submit]'));
    var el = byVal;
    if (!el) {
    for (var w = 0; w < words.length; w++) {
      var want = words[w];
      for (var i = 0; i < all.length; i++) {
        var cand = all[i];
        var t = (cand.innerText || cand.value || cand.textContent || '').trim().toLowerCase();
        if (!t) continue;
        if (t === want || t.indexOf(want) >= 0) {
          el = cand;
          break;
        }
      }
      if (el) break;
    }
    }
    if (!el) return '';
    try { el.disabled = false; } catch (e) {}
    try { el.scrollIntoView({ block: 'center', inline: 'center' }); } catch (e) {}
    var r = el.getBoundingClientRect();
    if (r.width <= 0 || r.height <= 0) return '';
    // 注意：绝对不要调用 form.requestSubmit() / form.submit()。
    // React 19 会把表单 action 换成 javascript:throw(new Error(
    // "A React form was unexpectedly submitted..."))，原生提交一旦触发
    // 就会抛错并中止流程，页面永远停在密码页。
    // 这里先发一个 DOM click（走 React 的 onClick），Go 侧再补一次
    // CDP 可信鼠标事件；两条通道任一生效即可。
    var form = el.form || (el.closest && el.closest('form'));
    var reactClicked = false;
    try { el.click(); reactClicked = true; } catch (e) {}
    var covered = false, top = '';
    try {
      var tp = document.elementFromPoint(r.x + r.width / 2, r.y + r.height / 2);
      if (tp) {
        covered = !(tp === el || (el.contains && el.contains(tp)));
        top = (tp.tagName || '') + '|' + ((tp.innerText || tp.value || '').trim().slice(0, 24));
      }
    } catch (e) {}
    // React 是否已经 hydrate：hydrate 后元素上会挂 __reactProps$ / __reactFiber$。
    // 如果为 0，说明页面只是 SSR 静态快照，点按钮只会走原生提交（React 会抛
    // "A React form was unexpectedly submitted"），所以永远不跳转。
    var reactKeys = 0;
    try {
      reactKeys = Object.keys(el).filter(function(k) {
        return k.indexOf('__reactProps') === 0 || k.indexOf('__reactFiber') === 0;
      }).length;
    } catch (e) {}
    return JSON.stringify({
      label: (el.innerText || el.value || 'magic-code').trim(),
      x: r.x + r.width / 2,
      y: r.y + r.height / 2,
      disabled: !!el.disabled,
      submitted: reactClicked,
      covered: covered,
      top: top,
      reactKeys: reactKeys,
      ready: document.readyState,
      formAction: form ? (form.getAttribute('action') || '') : '',
      method: form ? (form.getAttribute('method') || '') : '',
      botToken: (function(){
        var t = document.querySelector('input[name="bot_detection_token"]');
        return t && t.value ? t.value.length : 0;
      })()
    });
  } catch (e) { return ''; }
})()`, false)
	if err != nil {
		return ""
	}
	switch x := v.(type) {
	case string:
		if strings.TrimSpace(x) == "" {
			return ""
		}
		var info struct {
			Label      string  `json:"label"`
			X          float64 `json:"x"`
			Y          float64 `json:"y"`
			Disabled   bool    `json:"disabled"`
			Submitted  bool    `json:"submitted"`
			Covered    bool    `json:"covered"`
			Top        string  `json:"top"`
			ReactKeys  int     `json:"reactKeys"`
			Ready      string  `json:"ready"`
			FormAction string  `json:"formAction"`
			Method     string  `json:"method"`
			BotToken   int     `json:"botToken"`
		}
		if json.Unmarshal([]byte(x), &info) != nil || (info.X == 0 && info.Y == 0) {
			return ""
		}
		cursorDebug("magic-code click label=%q disabled=%v reactClick=%v covered=%v top=%q reactKeys=%d ready=%q action=%q method=%q botToken=%d",
			info.Label, info.Disabled, info.Submitted, info.Covered, info.Top, info.ReactKeys, info.Ready, info.FormAction, info.Method, info.BotToken)
		// 只发可信鼠标事件（press → 80ms → release），模拟真人点击。
		// 之前的 requestSubmit 会触发 React 19 的表单保护，必须去掉。
		_, _ = b.sendWait(ctx, "Input.dispatchMouseEvent", map[string]any{
			"type": "mouseMoved", "x": info.X, "y": info.Y, "button": "none",
		})
		time.Sleep(40 * time.Millisecond)
		_, _ = b.sendWait(ctx, "Input.dispatchMouseEvent", map[string]any{
			"type": "mousePressed", "x": info.X, "y": info.Y,
			"button": "left", "buttons": 1, "clickCount": 1,
		})
		time.Sleep(80 * time.Millisecond)
		_, _ = b.sendWait(ctx, "Input.dispatchMouseEvent", map[string]any{
			"type": "mouseReleased", "x": info.X, "y": info.Y,
			"button": "left", "buttons": 0, "clickCount": 1,
		})
		if info.Label == "" {
			return "magic-code"
		}
		return info.Label
	default:
		return ""
	}
}

// botDetectionTokenLen 读 WorkOS 密码页的 bot_detection_token 长度。
// 没有这个字段（或值为空）时，magic-code / Sign in 提交都会被静默丢弃。
func (b *cursorBrowser) botDetectionTokenLen(ctx context.Context) int {
	v, err := b.evalJS(ctx, `(function(){
  try {
    var el = document.querySelector('input[name="bot_detection_token"]');
    if (!el || !el.value) return 0;
    return el.value.length;
  } catch (e) { return 0; }
})()`, false)
	if err != nil {
		return 0
	}
	if f, ok := v.(float64); ok {
		return int(f)
	}
	return 0
}

// waitBotDetectionToken 等 bot_detection_token / Turnstile token 就绪。
// 返回最终 token 长度；超时仍为 0。
func (b *cursorBrowser) waitBotDetectionToken(ctx context.Context, timeout time.Duration) int {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if n := b.botDetectionTokenLen(ctx); n > 0 {
			return n
		}
		if n := b.cfTurnstileTokenLen(ctx); n > 0 {
			return n
		}
		select {
		case <-ctx.Done():
			return 0
		case <-time.After(500 * time.Millisecond):
		}
	}
	return 0
}

// waitMagicCodePage 点完 magic-code 后等页面真正进入验证码态。
func (b *cursorBrowser) waitMagicCodePage(ctx context.Context, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		st, err := b.cursorUIState(ctx)
		if err == nil && st != nil {
			if st.HasCode || strings.Contains(strings.ToLower(st.URL), "/magic-code") {
				return true
			}
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(700 * time.Millisecond):
		}
	}
	return false
}

// cursorDisplayName 用邮箱前缀生成一个显示名。
func cursorDisplayName(email string) string {
	name := email
	if i := strings.Index(name, "@"); i > 0 {
		name = name[:i]
	}
	name = strings.ReplaceAll(name, ".", " ")
	name = strings.ReplaceAll(name, "_", " ")
	if len(name) > 24 {
		name = name[:24]
	}
	return name
}

// cursorDebug 输出调试日志（MINIMAX_CURSOR_DEBUG=1 时开启）。
// cursorTrimText 把页面长文本压成一行，便于写进调试日志。
func cursorTrimText(text string) string {
	t := strings.Join(strings.Fields(text), " ")
	const max = 240
	if len(t) > max {
		return t[:max] + "…"
	}
	return t
}

func cursorDebug(format string, args ...any) {
	if os.Getenv("MINIMAX_CURSOR_DEBUG") != "1" {
		return
	}
	fmt.Printf("[cursor-debug] "+format+"\n", args...)
}

// cursorCDPEvent 记录浏览器控制台错误和网络失败，调试用。
func cursorCDPEvent(method string, data []byte) {
	if os.Getenv("MINIMAX_CURSOR_CDP") != "1" {
		return
	}
	switch method {
	case "Runtime.consoleAPICalled", "Runtime.exceptionThrown", "Network.loadingFailed", "Network.responseReceived":
		if len(data) > 600 {
			data = data[:600]
		}
		fmt.Printf("[cursor-cdp] %s %s\n", method, string(data))
	}
}

// fillCode 填入验证码：写入 OTP 输入框后发真实回车事件，再尝试点提交按钮。
func (b *cursorBrowser) fillCode(ctx context.Context, code string) (string, error) {
	v, err := b.evalJS(ctx, fmt.Sprintf("window.__mmFillCode(%q)", code), false)
	if err != nil {
		return "", err
	}
	ok, _ := v.(bool)
	if !ok {
		return "", fmt.Errorf("找不到验证码输入框")
	}
	enterText := string(rune(13))
	for _, typ := range []string{"keyDown", "char", "keyUp"} {
		payload := map[string]any{
			"type": typ, "key": "Enter", "code": "Enter",
			"windowsVirtualKeyCode": 13, "nativeVirtualKeyCode": 13,
		}
		if typ == "char" {
			payload["text"] = enterText
		}
		_, _ = b.sendWait(ctx, "Input.dispatchKeyEvent", payload)
	}
	time.Sleep(1500 * time.Millisecond)
	clicked, _ := b.clickUI(ctx, cursorCodeSubmitWords...)
	if clicked == "" {
		// 没有明确提交按钮就再回车一次，避免误点“重新发送”。
		for _, typ := range []string{"keyDown", "char", "keyUp"} {
			payload := map[string]any{
				"type": typ, "key": "Enter", "code": "Enter",
				"windowsVirtualKeyCode": 13, "nativeVirtualKeyCode": 13,
			}
			if typ == "char" {
				payload["text"] = enterText
			}
			_, _ = b.sendWait(ctx, "Input.dispatchKeyEvent", payload)
		}
		time.Sleep(1500 * time.Millisecond)
	}
	return clicked, nil
}

// clickOut 点按文案完全一致的按钮，跳过 Cookie 同意框里的元素。
func (b *cursorBrowser) clickOut(ctx context.Context, text string) (string, error) {
	v, err := b.evalJS(ctx, fmt.Sprintf("window.__mmClickOut(%q)", text), false)
	if err != nil {
		return "", err
	}
	s, _ := v.(string)
	return s, nil
}

// clickAtReal 用真实鼠标事件点按文案完全一致的按钮（部分页面只认 trusted 事件）。
func (b *cursorBrowser) clickAtReal(ctx context.Context, text string) (bool, error) {
	v, err := b.evalJS(ctx, fmt.Sprintf("window.__mmRect(%q)", text), false)
	if err != nil {
		return false, err
	}
	m, ok := v.(map[string]any)
	if !ok {
		cursorDebug("clickAtReal %q: 页面未返回坐标", text)
		return false, nil
	}
	if reason, _ := m["err"].(string); reason != "" {
		cursorDebug("clickAtReal %q 失败: %s %v", text, reason, m["top"])
		return false, nil
	}
	x, _ := m["x"].(float64)
	y, _ := m["y"].(float64)
	if x == 0 && y == 0 {
		cursorDebug("clickAtReal %q 失败: 坐标为 0", text)
		return false, nil
	}
	for _, typ := range []string{"mouseMoved", "mousePressed", "mouseReleased"} {
		button := "left"
		if typ == "mouseMoved" {
			button = "none"
		}
		payload := map[string]any{
			"type": typ, "x": x, "y": y, "button": button, "clickCount": 1,
		}
		if typ != "mouseMoved" {
			payload["buttons"] = 1
		}
		_, _ = b.sendWait(ctx, "Input.dispatchMouseEvent", payload)
	}
	return true, nil
}

// openNewTab 在同一个浏览器里新开一个标签页打开链接（确认链接必须留在原浏览器里）。
func (b *cursorBrowser) openNewTab(ctx context.Context, url string) error {
	if b.bc == nil {
		return fmt.Errorf("浏览器级连接不可用")
	}
	_, err := b.bc.send("Target.createTarget", map[string]any{"url": url}, "", 20*time.Second)
	return err
}

// browserSend 发一条浏览器级 CDP 命令并等它的结果。
func (b *cursorBrowser) browserSend(ctx context.Context, method string, params map[string]any, sessionID string) (map[string]any, error) {
	if b.bc == nil {
		return nil, fmt.Errorf("浏览器级连接不可用")
	}
	return b.bc.send(method, params, sessionID, 20*time.Second)
}

// openConfirmTab 在同一浏览器新开标签打开确认链接，并点下页面上的 Confirm。
func (b *cursorBrowser) openConfirmTab(ctx context.Context, url string) (bool, error) {
	res, err := b.browserSend(ctx, "Target.createTarget", map[string]any{"url": url}, "")
	if err != nil {
		return false, err
	}
	result, _ := res["result"].(map[string]any)
	tid, _ := result["targetId"].(string)
	if tid == "" {
		return false, fmt.Errorf("新标签页创建失败")
	}
	ares, err := b.browserSend(ctx, "Target.attachToTarget", map[string]any{"targetId": tid, "flatten": true}, "")
	if err != nil {
		return false, err
	}
	aresult, _ := ares["result"].(map[string]any)
	sid, _ := aresult["sessionId"].(string)
	if sid == "" {
		return false, fmt.Errorf("无法附加到新标签页")
	}
	expr := "(function(){var bs=document.querySelectorAll('button');for(var i=0;i<bs.length;i++){var t=(bs[i].innerText||'').trim().toLowerCase();if(t==='confirm'||t==='确认'){bs[i].click();return true;}}return false;})()"
	for i := 0; i < 12; i++ {
		time.Sleep(1500 * time.Millisecond)
		out, err := b.browserSend(ctx, "Runtime.evaluate", map[string]any{"expression": expr, "returnByValue": true}, sid)
		if err != nil {
			continue
		}
		r2, _ := out["result"].(map[string]any)
		val, _ := r2["result"].(map[string]any)
		if v, _ := val["value"].(bool); v {
			return true, nil
		}
	}
	return false, nil
}
