package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image/png"
	"io"
	"math/rand"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/websocket"
)

// Cursor provider 的授权流程（与 MiniMax Code 并列的第二种面板 provider）：
//
//	1) 面板 /api/plugin-signin {provider:"cursor"} → 得到 deep-control 授权页 URL
//	2) 浏览器打开该页面 → 点「Continue to sign in」→ 进入 Cursor 登录页
//	3) 填邮箱 → Cursor 发 6 位验证码到邮箱（Graph 号池取码）
//	4) 填验证码 → 登录完成 → 页面回调 /api/auth/loginDeepCallbackControl
//	5) 面板 pending 的 /auth/poll 拿到 accessToken → 面板落库
//	6) 轮询面板 /api/signin/<id> 直到 done，账号出现在 cursor provider 的 logins 里

const cursorProviderID = "cursor"

// StartPluginSignInProvider 向面板申请某个 provider 的授权会话。
func (p *PanelClient) StartPluginSignInProvider(ctx context.Context, provider string) (*PluginSignInResp, error) {
	payload, _ := json.Marshal(map[string]any{
		"provider": provider,
		"method":   0,
		"inputs":   map[string]any{},
		"proxy":    "",
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/api/plugin-signin", strings.NewReader(string(payload)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("POST /api/plugin-signin(%s) HTTP %d: %s", provider, resp.StatusCode, string(body))
	}
	var out PluginSignInResp
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("解析 plugin-signin 失败: %w", err)
	}
	if out.ID == "" || out.URL == "" {
		return nil, fmt.Errorf("plugin-signin(%s) 返回缺少 id/url: %s", provider, string(body))
	}
	return &out, nil
}

var cursorEmailPattern = regexp.MustCompile(`^[^\s@]+@[^\s@]+\.[^\s@]+$`)

// extractCursorLogins 从 /api/providers 里取出已绑定的 Cursor 账号（邮箱）。
func extractCursorLogins(providers map[string]any) []string {
	set := map[string]struct{}{}
	add := func(v any) {
		s, ok := v.(string)
		if !ok {
			return
		}
		s = strings.TrimSpace(s)
		if cursorEmailPattern.MatchString(s) {
			set[s] = struct{}{}
		}
	}
	provs, _ := providers["providers"].([]any)
	for _, pv := range provs {
		pm, ok := pv.(map[string]any)
		if !ok {
			continue
		}
		if id, _ := pm["id"].(string); id != cursorProviderID {
			continue
		}
		if acc, ok := pm["account"].(map[string]any); ok {
			logins, _ := acc["logins"].([]any)
			for _, lv := range logins {
				if lm, ok := lv.(map[string]any); ok {
					add(lm["user"])
				}
			}
			add(acc["user"])
		}
	}
	out := make([]string, 0, len(set))
	for u := range set {
		out = append(out, u)
	}
	return out
}

// ListCursorUsers 列出面板上已绑定的 Cursor 账号。
func (p *PanelClient) ListCursorUsers(ctx context.Context) ([]string, error) {
	providers, err := p.CheckProviders(ctx)
	if err != nil {
		return nil, err
	}
	return extractCursorLogins(providers), nil
}

// WaitForCursorBinding 等面板把 Cursor 账号落库，返回绑定成功的邮箱。
func (p *PanelClient) WaitForCursorBinding(ctx context.Context, signInID string, before []string, timeout time.Duration) (string, error) {
	known := map[string]struct{}{}
	for _, u := range before {
		known[u] = struct{}{}
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.baseURL+"/api/signin/"+url.PathEscape(signInID), nil)
		if err != nil {
			return "", err
		}
		if resp, err := p.http.Do(req); err == nil {
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode == 200 {
				var out SignInPollResp
				if json.Unmarshal(body, &out) == nil {
					switch out.State {
					case "done":
						if u := strings.TrimSpace(out.User); u != "" {
							return u, nil
						}
					case "error", "expired", "failed":
						return "", fmt.Errorf("面板 sign-in 终态异常: %s (%s)", out.State, out.Error)
					}
				}
			}
		}
		if users, err := p.ListCursorUsers(ctx); err == nil {
			for _, u := range users {
				if _, ok := known[u]; ok {
					continue
				}
				return u, nil
			}
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	return "", fmt.Errorf("轮询 /api/signin/%s 超时", signInID)
}

// CursorSignInState 读一次 sign-in 记录的状态（waiting/done/error）。
func (p *PanelClient) CursorSignInState(ctx context.Context, signInID string) (string, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.baseURL+"/api/signin/"+url.PathEscape(signInID), nil)
	if err != nil {
		return "", "", err
	}
	resp, err := p.http.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		return "", "", fmt.Errorf("GET /api/signin/%s -> %d", signInID, resp.StatusCode)
	}
	var out SignInPollResp
	if err := json.Unmarshal(body, &out); err != nil {
		return "", "", err
	}
	return out.State, out.User, nil
}

// ============================ 浏览器驱动 ============================

// cursorBrowser 用 CDP 驱动一个真实 Chrome 走完 Cursor 的 deep-control 登录。
type cursorBrowser struct {
	cmd    *exec.Cmd
	conn   *websocket.Conn
	cancel context.CancelFunc
	msgID  int
	// profileDir 是本次运行用的临时 Chrome 配置目录，结束时删掉。
	profileDir string
	// keepProfile=true 时保留 profile 目录（CF 热 profile 累积 Turnstile 信任）。
	keepProfile bool
	// bws 是浏览器级 CDP 连接，用来开新标签页。
	bc *browserConn
	// port 是 Chrome 的调试端口，页面级连接断了以后要靠它重连。
	port int
}

// cursorPageState 是页面快照，用来决定下一步点哪里。
type cursorPageState struct {
	URL      string   `json:"url"`
	HasEmail bool     `json:"hasEmail"`
	HasCode  bool     `json:"hasCode"`
	Buttons  []string `json:"buttons"`
	Text     string   `json:"text"`
	Done     bool     `json:"done"`
}

const cursorPageHelperJS = `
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
  function pick(kind) {
    var sels = kind === 'email'
      ? ['input[type="email"]','input[name="email"]','input[id*="email" i]','input[placeholder*="mail" i]','input[autocomplete="email"]']
      : ['input[autocomplete="one-time-code"]','input[name="code"]','input[id*="code" i]','input[placeholder*="code" i]','input[inputmode="numeric"]','input[maxlength="6"]'];
    for (var i = 0; i < sels.length; i++) {
      var el = document.querySelector(sels[i]);
      if (visible(el)) { return el; }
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
    var all = Array.prototype.slice.call(document.querySelectorAll('button, a[role="button"], [role="button"], input[type="submit"]'));
    // 先做一轮「完全相等」的匹配，再做「包含」匹配。
    //
    // 不分先后的话，「登录」会先命中「邮箱登录验证码」——
    // 那是切换成验证码登录的按钮，不是提交按钮，
    // 点一下流程就被打回验证码模式，然后原地死循环。
    for (var pass = 0; pass < 2; pass++) {
      for (var w = 0; w < words.length; w++) {
        var word = words[w].toLowerCase();
        for (var i = 0; i < all.length; i++) {
          var el = all[i];
          if (!visible(el)) { continue; }
          var t = (el.innerText || el.value || el.textContent || '').trim().toLowerCase();
          if (!t) { continue; }
          if (pass === 0 ? (t === word) : (t.indexOf(word) >= 0)) { el.click(); return t; }
        }
      }
    }
    return '';
  };
  window.__mmState = function () {
    var email = pick('email');
    var code = pick('code');
    var btns = Array.prototype.slice.call(document.querySelectorAll('button'))
      .map(function (b) { return (b.innerText || '').trim(); })
      .filter(function (t) { return t.length > 0; });
    var body = (document.body && document.body.innerText) || '';
    return {
      url: location.href,
      hasEmail: !!email,
      hasCode: !!code,
      buttons: btns.slice(0, 16),
      text: body.slice(0, 400),
      done: /click continue to sign in|sign in to cursor cli|you'?re signed in|已登录/i.test(body)
    };
  };
})();
`

// sendWait 发送一条 CDP 命令并等待它的响应。
func (b *cursorBrowser) sendWait(ctx context.Context, method string, params map[string]any) (map[string]any, error) {
	if b.conn == nil {
		return nil, fmt.Errorf("浏览器连接未建立")
	}
	b.msgID++
	if params == nil {
		params = map[string]any{}
	}
	raw, _ := json.Marshal(map[string]any{"id": b.msgID, "method": method, "params": params})
	_ = b.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	if err := b.conn.WriteMessage(websocket.TextMessage, raw); err != nil {
		return nil, err
	}
	for {
		_ = b.conn.SetReadDeadline(time.Now().Add(20 * time.Second))
		_, data, err := b.conn.ReadMessage()
		if err != nil {
			return nil, err
		}
		var resp map[string]any
		if json.Unmarshal(data, &resp) != nil {
			continue
		}
		if meth, _ := resp["method"].(string); meth != "" {
			cursorCDPEvent(meth, data)
			continue
		}
		if id, _ := resp["id"].(float64); int(id) == b.msgID {
			return resp, nil
		}
	}
}

// attachFrameTarget 找 URL 含 urlSub 的 iframe（Turnstile 挑战）并 attach，返回 sessionId。
func (b *cursorBrowser) attachFrameTarget(ctx context.Context, urlSub string) string {
	res, err := b.browserSend(ctx, "Target.getTargets", map[string]any{}, "")
	if err != nil {
		return ""
	}
	targetID := ""
	if lst, ok := res["result"].(map[string]any); ok {
		for _, t := range lst["targetInfos"].([]any) {
			tm, _ := t.(map[string]any)
			if tm == nil {
				continue
			}
			if ty, _ := tm["type"].(string); ty != "iframe" {
				continue
			}
			u, _ := tm["url"].(string)
			if urlSub == "" || strings.Contains(u, urlSub) {
				targetID, _ = tm["targetId"].(string)
				break
			}
		}
	}
	if targetID == "" {
		return ""
	}
	return b.attachTargetID(ctx, targetID)
}

// attachTargetID attach 到指定 target，返回 sessionId。
func (b *cursorBrowser) attachTargetID(ctx context.Context, targetID string) string {
	if targetID == "" {
		return ""
	}
	res, err := b.browserSend(ctx, "Target.attachToTarget", map[string]any{"targetId": targetID, "flatten": true}, "")
	if err != nil {
		return ""
	}
	if r, ok := res["result"].(map[string]any); ok {
		return r["sessionId"].(string)
	}
	return ""
}

// frameLayout 读 Turnstile iframe 相对父文档的位置。
func (b *cursorBrowser) frameLayout(ctx context.Context) (float64, float64, bool) {
	v, err := b.evalJS(ctx, `(function(){
	  var f = document.querySelector('iframe[src*="challenges.cloudflare.com"], .cf-turnstile iframe');
	  if (!f) { return null; }
	  var r = f.getBoundingClientRect();
	  return { x: r.x, y: r.y, w: r.width, h: r.height };
	})()`, false)
	if err != nil {
		return 0, 0, false
	}
	if m, ok := v.(map[string]any); ok {
		x, _ := m["x"].(float64)
		y, _ := m["y"].(float64)
		return x, y, true
	}
	return 0, 0, false
}

// windowGeom 用 CDP Browser.getWindowBounds 取窗口内容区原点（物理像素，与屏幕坐标同窗）。
func (b *cursorBrowser) windowGeom(ctx context.Context) (outerX, outerY float64, contentW, contentH float64, contentX, contentY float64, ok bool) {
	res, err := b.browserSend(ctx, "Browser.getWindowBounds", map[string]any{}, "")
	if err != nil {
		return 0, 0, 0, 0, 0, 0, false
	}
	r, _ := res["result"].(map[string]any)
	if r == nil {
		return 0, 0, 0, 0, 0, 0, false
	}
	num := func(k string) float64 {
		v, _ := r[k].(float64)
		return v
	}
	return num("left"), num("top"), num("windowBoundsWidth"), num("windowBoundsHeight"), num("contentBoundsWidth"), num("contentBoundsHeight"), true
}

// cfCheckboxScreenXY 把 Turnstile iframe 内部 CSS 坐标 (fx,fy) 换算成屏幕绝对坐标（物理像素）。
// 用 CDP Page.getLayoutMetrics（CSS 像素 + devicePixelRatio）+ Browser.getWindowBounds（物理像素），
// 自洽换算，不依赖 window.outerHeight 之类不可靠的量。
func (b *cursorBrowser) cfCheckboxScreenXY(ctx context.Context, fx, fy float64) (float64, float64, bool) {
	v, err := b.evalJS(ctx, `(function(){
	  var f = document.querySelector('iframe[src*="challenges.cloudflare.com"], .cf-turnstile iframe');
	  if (!f) { return null; }
	  var r = f.getBoundingClientRect();
	  return { x: r.x, y: r.y, w: r.width, h: r.height };
	})()`, false)
	if err != nil {
		return 0, 0, false
	}
	im, ok := v.(map[string]any)
	if !ok {
		return 0, 0, false
	}
	ix, _ := im["x"].(float64)
	iy, _ := im["y"].(float64)
	iw, _ := im["w"].(float64)

	// iframe 内部勾选框：300x65 标准挑战框左上 (28,33)；
	// 若 iframe 更宽（responsive 300+）勾选框仍在左侧；用 iframe 宽自适应。
	if iw > 0 {
		fx = iw * 0.093 // ≈ 28/300
		fy = iw * 0.11  //  ≈ 33/300（65 高时 ≈ 33）
	}

	// layout metrics：CSS 视口 + devicePixelRatio
	lm, err := b.sendWait(ctx, "Page.getLayoutMetrics", map[string]any{})
	if err != nil {
		return 0, 0, false
	}
	lmr, _ := lm["result"].(map[string]any)
	if lmr == nil {
		return 0, 0, false
	}
	cv, _ := lmr["cssLayoutViewport"].(map[string]any)
	cssW, _ := cv["width"].(float64)
	cssH, _ := cv["height"].(float64)
	dpr, _ := lmr["devicePixelRatio"].(float64)
	if dpr <= 0 {
		dpr = 1
	}
	if cssW <= 0 {
		return 0, 0, false
	}

	// 窗口物理几何
	wbr := map[string]any{}
	if res, err := b.browserSend(ctx, "Browser.getWindowForTarget", map[string]any{}, ""); err == nil {
		if r2, ok := res["result"].(map[string]any); ok {
			if id, ok := r2["windowId"].(float64); ok {
				if res3, err3 := b.browserSend(ctx, "Browser.getWindowBounds", map[string]any{"windowId": id}, ""); err3 == nil {
					if r3, ok := res3["result"].(map[string]any); ok {
						wbr = r3
					}
				}
			}
		}
	}
	get := func(k, alt string) float64 {
		// Chrome 新结构：windowBounds/contentBounds；旧结构：bounds/content
		if m, ok := wbr[k].(map[string]any); ok {
			return m["x"].(float64) + 0 // placeholder
		}
		return 0
	}
	_ = get
	// 直接解析两种结构
	bounds := map[string]any{}
	if m, ok := wbr["windowBounds"].(map[string]any); ok {
		bounds = m
	} else if m, ok := wbr["bounds"].(map[string]any); ok {
		bounds = m
	}
	content := map[string]any{}
	if m, ok := wbr["contentBounds"].(map[string]any); ok {
		content = m
	} else if m, ok := wbr["content"].(map[string]any); ok {
		content = m
	}
	get2 := func(m map[string]any, k string) float64 {
		f, _ := m[k].(float64)
		return f
	}
	left := get2(bounds, "left")
	top := get2(bounds, "top")
	winH := get2(bounds, "height")
	clientW := get2(content, "width")
	clientH := get2(content, "height")
	if clientW <= 0 || clientH <= 0 {
		return 0, 0, false
	}
	// 内容区物理尺寸 vs CSS 视口物理尺寸
	physW := clientW
	physH := clientH
	titleH := winH - clientH // 顶部非内容区（含标签栏+地址栏+标题栏）
	leftPad := physW - cssW*dpr
	topPad := physH - cssH*dpr
	absX := left + leftPad + (ix+fx)*dpr
	absY := top + titleH + topPad + (iy+fy)*dpr
	return absX, absY, true
}

// cfFrameVisibleText 在某个 iframe 会话里读它的**可见正文**。
// Turnstile iframe 里 documentElement.textContent 会把 <style> 的内容也带出来，
// 而样式表里含有 success-badge-orbit-in / success-orbit-resolve 之类的类名，
// 直接全文匹配 "success" 会把"还在验证中"误判成"已放行"。
// 可见正文一定排在样式表前面，所以这里只取**样式表之前**的那一小段。
func (b *cursorBrowser) cfFrameVisibleText(ctx context.Context, sess string) string {
	if sess == "" {
		return ""
	}
	res, err := b.browserSend(ctx, "Runtime.evaluate", map[string]any{
		"expression": `(function(){
  function collect(root, depth, out){
    if(!root || depth>6) return;
    var all = root.querySelectorAll('*');
    for(var i=0;i<all.length;i++){
      var el = all[i];
      if(el.children.length === 0){
        var t = (el.textContent||'').trim();
        if(t){
          var rects = null;
          try { rects = el.getClientRects(); } catch(e) {}
          if(rects && rects.length > 0){ out.push(t); }
        }
      }
      if(el.shadowRoot){ collect(el.shadowRoot, depth+1, out); }
    }
  }
  var out = [];
  try { collect(document, 0, out); } catch(e) {}
  return out.join(' | ');
})()`,
	}, sess)
	if err != nil {
		return ""
	}
	val := ""
	if r, ok := res["result"].(map[string]any); ok {
		// CDP 响应嵌套：{"result":{"result":{"type":"string","value":"..."}}}
		if inner, ok := r["result"].(map[string]any); ok {
			if v, ok := inner["value"].(string); ok {
				val = v
			}
		}
		if v, ok := r["value"].(string); ok {
			val = v
		}
	}
	val = strings.TrimSpace(strings.ReplaceAll(val, "\n", " "))
	if len(val) > 200 {
		val = val[:200]
	}
	if val == "" {
		// 兜底：可见文本取不到时退回整段 textContent 的前缀（样式表一定在正文之后）
		if raw, e2 := b.browserSend(ctx, "Runtime.evaluate", map[string]any{
			"expression": "(document.documentElement && document.documentElement.textContent) || ''",
		}, sess); e2 == nil {
			if r, ok := raw["result"].(map[string]any); ok {
				if inner, ok := r["result"].(map[string]any); ok {
					if v, ok := inner["value"].(string); ok {
						val = v
					}
				}
			}
			for _, mark := range []string{"@keyframes", "@media", "@font-face", "{", "<"} {
				if i := strings.Index(val, mark); i >= 0 {
					val = val[:i]
				}
			}
			val = strings.TrimSpace(val)
			if len(val) > 200 {
				val = val[:200]
			}
		}
	}
	return val
}

// iframeText 读第一个匹配的 Turnstile iframe 的可见正文。
func (b *cursorBrowser) iframeText(ctx context.Context, urlSub string) string {
	sess := b.attachFrameTarget(ctx, urlSub)
	return b.cfFrameVisibleText(ctx, sess)
}

// iframeTexts 读**所有**匹配 URL 的 iframe 可见正文。
// 页面上可能同时存在多个 challenges.cloudflare.com 的 iframe（旧的/隐藏的/当前渲染的），
// 只读第一个会读到过期的那个，导致状态判断失真。
func (b *cursorBrowser) iframeTexts(ctx context.Context, urlSub string) []string {
	res, err := b.browserSend(ctx, "Target.getTargets", map[string]any{}, "")
	if err != nil {
		return nil
	}
	if os.Getenv("MINIMAX_CF_DEBUG") == "1" {
		_ = os.WriteFile(filepath.Join(os.TempDir(), "cf-targets-debug.json"),
			[]byte(fmt.Sprintf("%v", res)), 0o644)
	}
	var ids []string
	if lst, ok := res["result"].(map[string]any); ok {
		if arr, ok := lst["targetInfos"].([]any); ok {
			for _, t := range arr {
				tm, _ := t.(map[string]any)
				if tm == nil {
					continue
				}
				if ty, _ := tm["type"].(string); ty != "iframe" {
					continue
				}
				u, _ := tm["url"].(string)
				if urlSub == "" || strings.Contains(u, urlSub) {
					if id, _ := tm["targetId"].(string); id != "" {
						ids = append(ids, id)
					}
				}
			}
		}
	}
	var out []string
	for _, id := range ids {
		sess := b.attachTargetID(ctx, id)
		if sess == "" {
			continue
		}
		if txt := b.cfFrameVisibleText(ctx, sess); txt != "" {
			out = append(out, txt)
		}
	}
	return out
}

// cfTurnstileTokenLen 读 Turnstile 通过后生成的隐藏 token 字段长度。
// 这是最可靠的"已放行"信号：token 只有真正验证通过才会出现。
//
// CF 的注册页把 token 放在：
//
//	<input type="hidden" name="cf_challenge_response" id="cf-chl-widget-xxx_response" value="1.XXXX...">
//
// 所以关键字要覆盖 cf_challenge_response / turnstile / _response 三种，
// 而且 widget 可能挂在 shadow DOM 里，要递归进所有 shadow root 找。
func (b *cursorBrowser) cfTurnstileTokenLen(ctx context.Context) int {
	v, err := b.evalJS(ctx, `(function(){
  try {
    function scan(root, depth) {
      if (!root || depth > 6) return 0;
      try {
        var inputs = root.querySelectorAll('input, textarea');
        for (var i = 0; i < inputs.length; i++) {
          var el = inputs[i];
          var nm = (el.getAttribute('name')||'') + ' ' + (el.getAttribute('id')||'');
          if (!/turnstile|cf_challenge_response|_response|cf-response/i.test(nm)) continue;
          var val = el.value || '';
		          // 真正的 Turnstile token 很长，阈值太低会把占位值当成已放行
		          if (val.length > 30) return val.length;
        }
      } catch (e) {}
      var all = root.querySelectorAll('*');
      for (var j = 0; j < all.length; j++) {
        var sr = all[j].shadowRoot;
        if (sr) {
          var n = scan(sr, depth + 1);
          if (n > 0) return n;
        }
      }
      return 0;
    }
    return scan(document, 0);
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

// cfChallengeState 读 Turnstile iframe 内部状态：
// success（已放行）/ verifying（验证中）/ ready（待点勾选框）/ absent（没渲染）。
func (b *cursorBrowser) cfChallengeState(ctx context.Context) string {
	// 1) 最强信号：Turnstile token 已生成 -> 已放行
	tok := b.cfTurnstileTokenLen(ctx)
	texts := b.iframeTexts(ctx, "challenges.cloudflare.com")
	joined := strings.ToLower(strings.Join(texts, " | "))
	byText := ""
	switch {
	case strings.Contains(joined, "success"):
		byText = "success"
	case strings.Contains(joined, "verifying"), strings.Contains(joined, "checking your browser"):
		byText = "verifying"
	}
	if os.Getenv("MINIMAX_CF_DEBUG") == "1" {
		b.cfDumpInputs(ctx)
		_ = os.WriteFile(filepath.Join(os.TempDir(), "cf-state-debug.json"),
			[]byte(fmt.Sprintf(`{"tokenLen":%d,"texts":%q,"byText":%q}`,
				tok, strings.Join(texts, " || "), byText)), 0o644)
	}
	if tok > 0 {
		return "success"
	}
	if byText == "success" {
		return "success"
	}
	// 2) 像素判据：出现 Turnstile 成功徽标的深绿色实心圆环 -> 已放行
	if b.cfWidgetSuccessByPixel(ctx) {
		return "success"
	}
	if byText == "verifying" {
		return "verifying"
	}
	if len(texts) == 0 {
		return "absent"
	}
	return "ready"
}

// cfDumpInputs 仅调试用：把页面上所有 input/textarea 的 name/id/value 长度写盘。
func (b *cursorBrowser) cfDumpInputs(ctx context.Context) {
	v, err := b.evalJS(ctx, `(function(){
  var out = [];
  function scan(root, depth){
    if(!root || depth>6) return;
    try{
      var els = root.querySelectorAll('input, textarea');
      for(var i=0;i<els.length;i++){
        out.push((els[i].getAttribute('name')||'') + '#' + (els[i].getAttribute('id')||'') + '#' + ((els[i].value||'').length));
      }
    }catch(e){}
    var all = root.querySelectorAll('*');
    for(var j=0;j<all.length;j++){
      if(all[j].shadowRoot){ scan(all[j].shadowRoot, depth+1); }
    }
  }
  scan(document,0);
  return out.join(' | ');
})()`, false)
	if err != nil {
		_ = os.WriteFile(filepath.Join(os.TempDir(), "cf-inputs-debug.json"),
			[]byte(fmt.Sprintf(`{"err":%q}`, fmt.Sprint(err))), 0o644)
		return
	}
	_ = os.WriteFile(filepath.Join(os.TempDir(), "cf-inputs-debug.json"),
		[]byte(fmt.Sprintf("%v", v)), 0o644)
}

// dumpCFResources 仅调试用：把页面所有资源请求（尤其是 Cloudflare 的）
// 连同 HTTP 状态写盘。
//
// responseStatus=0 表示请求根本没完成（DNS/连接/被拒），
// 这是判断「挑战的第二阶段请求有没有发出去」最直接的证据。
func (b *cursorBrowser) dumpCFResources(ctx context.Context) {
	v, err := b.evalJS(ctx, `(function(){
  try {
    var out = [];
    var r = performance.getEntriesByType('resource');
    for (var i = 0; i < r.length; i++) {
      var x = r[i];
      out.push(x.name + '  #' + x.responseStatus + '  ' + Math.round(x.duration) + 'ms  ' + x.initiatorType);
    }
    return out.join('\n') || '(页面没有任何资源请求)';
  } catch (e) { return 'ERR ' + e.message; }
})()`, false)
	if err != nil {
		_ = os.WriteFile(filepath.Join(os.TempDir(), "cf-res-debug.json"),
			[]byte(fmt.Sprintf(`{"err":%q}`, fmt.Sprint(err))), 0o644)
		return
	}
	_ = os.WriteFile(filepath.Join(os.TempDir(), "cf-res-debug.json"),
		[]byte(fmt.Sprint(v)), 0o644)
}

// cfWidgetRect 取 Turnstile widget 在**页面坐标系**里的矩形。
// Turnstile 显式渲染会插入 <div id="cf-chl-widget-xxx">，widget 本体可能再套一层 shadow DOM，
// 所以要递归进所有 shadow root 找。
// cfWidgetSuccessByPixel 截整页图，找 Turnstile 成功徽标那种深绿色（#228b49 附近）的实心圆环。
// 判据：存在一行连续 12px 以上的绿色像素（徽标圆环直径约 30px）。
// 页面里“密码要求”那些绿色小对勾很细（连续宽度 < 10px），不会误判。
func (b *cursorBrowser) cfWidgetSuccessByPixel(ctx context.Context) bool {
	// 只在 Turnstile 组件所在的那块区域里找绿色成功徽标。
	// 扫全页会误判：密码强度那几行的绿色对勾同样是绿色，
	// 一旦误判成“已放行”，就会带着无效 token 去提交注册，CF 必然拒。
	rect, ok := b.cfWidgetRect(ctx)
	if !ok {
		return false
	}
	out, err := b.sendWait(ctx, "Page.captureScreenshot", map[string]any{
		"format": "png",
	})
	if err != nil {
		return false
	}
	data, _ := out["result"].(map[string]any)
	b64, _ := data["data"].(string)
	if b64 == "" {
		return false
	}
	raw, derr := base64.StdEncoding.DecodeString(b64)
	if derr != nil {
		return false
	}
	img, perr := png.Decode(bytes.NewReader(raw))
	if perr != nil {
		return false
	}
	bounds := img.Bounds()
	// 截图是设备像素，rect 是 CSS 像素
	dpr := rect.dpr
	if dpr <= 0 {
		dpr = 1
	}
	x0 := int(rect.x*dpr) + bounds.Min.X
	y0 := int(rect.y*dpr) + bounds.Min.Y
	x1 := int((rect.x+rect.w)*dpr) + bounds.Min.X
	y1 := int((rect.y+rect.h)*dpr) + bounds.Min.Y
	if x1 <= x0 || y1 <= y0 {
		return false
	}
	if x0 < bounds.Min.X {
		x0 = bounds.Min.X
	}
	if y0 < bounds.Min.Y {
		y0 = bounds.Min.Y
	}
	if x1 > bounds.Max.X {
		x1 = bounds.Max.X
	}
	if y1 > bounds.Max.Y {
		y1 = bounds.Max.Y
	}
	for py := y0; py < y1; py++ {
		run := 0
		for px := x0; px < x1; px++ {
			r, g, bl, _ := img.At(px, py).RGBA()
			r8, g8, b8 := int(r>>8), int(g>>8), int(bl>>8)
			if g8 > 100 && g8 < 200 && r8 < 115 && b8 < 135 && g8-r8 > 35 && g8-b8 > 25 {
				run++
				if run >= 12 {
					return true
				}
			} else {
				run = 0
			}
		}
	}
	return false
}

// cfWidgetRect 取 Turnstile 组件在视口里的位置（CSS 像素）。
type cfWidgetBox struct {
	x, y, w, h float64
	dpr        float64
}

func (b *cursorBrowser) cfWidgetRect(ctx context.Context) (cfWidgetBox, bool) {
	v, err := b.evalJS(ctx, `(function(){
	  var els = document.querySelectorAll('iframe[src*="challenges.cloudflare.com"], .cf-turnstile, iframe[title*="challenge"], iframe[title*="Widget"]');
	  var best = null;
	  for (var i=0;i<els.length;i++){
	    var r = els[i].getBoundingClientRect();
	    if (r.width < 40 || r.height < 15) continue;
	    if (!best || r.width*r.height > best.w*best.h) best = {x:r.x, y:r.y, w:r.width, h:r.height};
	  }
	  if (!best) return null;
	  return {x:best.x, y:best.y, w:best.w, h:best.h, dpr: window.devicePixelRatio || 1};
	})()`, false)
	if err != nil {
		return cfWidgetBox{}, false
	}
	m, ok := v.(map[string]any)
	if !ok {
		return cfWidgetBox{}, false
	}
	box := cfWidgetBox{}
	box.x, _ = m["x"].(float64)
	box.y, _ = m["y"].(float64)
	box.w, _ = m["w"].(float64)
	box.h, _ = m["h"].(float64)
	box.dpr, _ = m["dpr"].(float64)
	if box.w <= 0 || box.h <= 0 {
		return cfWidgetBox{}, false
	}
	return box, true
}

// iframeClick 在 iframe 会话里按 (fx,fy) 真实点一下（iframe 内部坐标）。
func (b *cursorBrowser) iframeClick(ctx context.Context, session string, fx, fy float64) {
	if session == "" {
		return
	}
	_, _ = b.browserSend(ctx, "Input.dispatchMouseEvent", map[string]any{
		"type": "mousePressed", "x": fx, "y": fy, "button": "left", "buttons": 1, "clickCount": 1,
	}, session)
	time.Sleep(90 * time.Millisecond)
	_, _ = b.browserSend(ctx, "Input.dispatchMouseEvent", map[string]any{
		"type": "mouseReleased", "x": fx, "y": fy, "button": "left", "buttons": 0, "clickCount": 1,
	}, session)
}

// iframeClickCheckbox 在 Turnstile 的 iframe 里精确定位勾选框并点它。
//
// 之前是按固定坐标 (28,33) 盲点，widget 尺寸一变就点空。
// 这里先在 iframe 自己的文档里找 checkbox（input / role=checkbox），
// 拿到它的矩形中心再点；找不到就退回盲点坐标。
//
// Cursor 登录页用的是 Cloudflare 测试 sitekey，这种 widget 点一下就放行，
// 所以「点得准」比「点得巧」重要。
func (b *cursorBrowser) iframeClickCheckbox(ctx context.Context, session string) bool {
	if session == "" {
		return false
	}
	res, err := b.browserSend(ctx, "Runtime.evaluate", map[string]any{
		"expression": `(function(){
  try {
    var cands = document.querySelectorAll('input[type=checkbox], [role=checkbox], label, .cb-lb');
    for (var i = 0; i < cands.length; i++) {
      var el = cands[i];
      var r = el.getBoundingClientRect();
      if (r.width > 0 && r.height > 0 && r.width < 120 && r.height < 120) {
        return JSON.stringify({x: r.x + r.width/2, y: r.y + r.height/2, w: r.width, h: r.height});
      }
    }
    // 退一步：找 30~40px 的方块（Turnstile 的勾选框就是这个尺寸）
    var all = document.querySelectorAll('div,span');
    for (var j = 0; j < all.length; j++) {
      var rr = all[j].getBoundingClientRect();
      if (rr.width >= 24 && rr.width <= 44 && rr.height >= 24 && rr.height <= 44) {
        return JSON.stringify({x: rr.x + rr.width/2, y: rr.y + rr.height/2, w: rr.width, h: rr.height});
      }
    }
    return '';
  } catch (e) { return ''; }
})()`,
		"returnByValue": true,
	}, session)
	if err != nil {
		return false
	}
	result, _ := res["result"].(map[string]any)
	if result == nil {
		return false
	}
	inner, _ := result["result"].(map[string]any)
	if inner == nil {
		return false
	}
	val, _ := inner["value"].(string)
	if val == "" {
		return false
	}
	var box struct {
		X float64 `json:"x"`
		Y float64 `json:"y"`
	}
	if err := json.Unmarshal([]byte(val), &box); err != nil {
		return false
	}
	if box.X <= 0 && box.Y <= 0 {
		return false
	}
	_ = os.WriteFile(filepath.Join(os.TempDir(), "cf-iframe-click-debug.json"),
		[]byte(fmt.Sprintf(`{"x":%.1f,"y":%.1f}`, box.X, box.Y)), 0o644)
	b.iframeClick(ctx, session, box.X, box.Y)
	return true
}

// cfDumpFrameInfo 仅调试用：把 Turnstile iframe 内部的现场写盘。
//
// 看的是三件事：
//   - iframe 里的可见文字（是不是一直停在 Checking your Browser）
//   - iframe 里能不能拿到 WebGL 上下文（拿不到 = 挑战脚本没法做指纹计算）
//   - iframe 里有没有渲染出勾选框元素
func (b *cursorBrowser) cfDumpFrameInfo(ctx context.Context) {
	sess := b.attachFrameTarget(ctx, "challenges.cloudflare.com")
	if sess == "" {
		_ = os.WriteFile(filepath.Join(os.TempDir(), "cf-frame-debug.json"),
			[]byte(`{"err":"没有找到 challenges.cloudflare.com 的 iframe target"}`), 0o644)
		return
	}
	res, err := b.browserSend(ctx, "Runtime.evaluate", map[string]any{
		"expression": `(function(){
  try {
    var c = document.createElement('canvas');
    var gl = null;
    try { gl = c.getContext('webgl') || c.getContext('experimental-webgl'); } catch (e) {}
    var dbg = null, renderer = '';
    if (gl) {
      try {
        var ext = gl.getExtension('WEBGL_debug_renderer_info');
        renderer = ext ? gl.getParameter(ext.UNMASKED_RENDERER_WEBGL) : gl.getParameter(gl.RENDERER);
      } catch (e) { renderer = 'ERR ' + e.message; }
    }
    var box = document.querySelectorAll('input[type=checkbox],[role=checkbox],label');
    var boxes = [];
    for (var i=0;i<box.length && i<5;i++){
      var r = box[i].getBoundingClientRect();
      boxes.push(Math.round(r.width)+'x'+Math.round(r.height));
    }
    return JSON.stringify({
      url: location.href,
      text: (document.body.innerText||'').slice(0,200),
      webgl: !!gl,
      renderer: String(renderer).slice(0,120),
      boxes: boxes,
      html: (document.body.innerHTML||'').slice(0,400)
    });
  } catch (e) { return JSON.stringify({err: e.message}); }
})()`,
		"returnByValue": true,
	}, sess)
	if err != nil {
		_ = os.WriteFile(filepath.Join(os.TempDir(), "cf-frame-debug.json"),
			[]byte(fmt.Sprintf(`{"err":%q}`, err.Error())), 0o644)
		return
	}
	result, _ := res["result"].(map[string]any)
	inner, _ := result["result"].(map[string]any)
	val, _ := inner["value"].(string)
	_ = os.WriteFile(filepath.Join(os.TempDir(), "cf-frame-debug.json"), []byte(val), 0o644)
}

// dumpCFPageShot 仅调试用：把当前页面整屏截图存到临时目录。
// 排查「人机验证」时最直观：能直接看到页面上到底有没有勾选框。
func (b *cursorBrowser) dumpCFPageShot(ctx context.Context) {
	out, err := b.sendWait(ctx, "Page.captureScreenshot", map[string]any{"format": "png"})
	if err != nil {
		return
	}
	data, _ := out["result"].(map[string]any)
	b64, _ := data["data"].(string)
	if b64 == "" {
		return
	}
	raw, derr := base64.StdEncoding.DecodeString(b64)
	if derr != nil {
		return
	}
	_ = os.WriteFile(filepath.Join(os.TempDir(), "cf-page.png"), raw, 0o644)
}

// cfRevealWidget 把页面上的 Turnstile 组件「强制显示」出来。
//
// Cursor 的密码页用的是**隐形** Turnstile：组件容器宽高为 0 / 被裁剪，
// 于是当 Cloudflare 判定需要交互验证时，它既画不出勾选框、
// 也等不到用户点击，挑战就永远停在 “Checking your Browser…”。
// （页面那句「在继续之前，我们需要确认您是真人」是常驻文案，
//
//	并不代表当前真的有个勾选框在等人点。）
//
// 这里把 iframe 改成固定在视口里的 300x65，并把祖先容器的
// overflow / height 放开，让组件能真正渲染出勾选框。
func (b *cursorBrowser) cfRevealWidget(ctx context.Context) bool {
	v, err := b.evalJS(ctx, `(function(){
  try {
    var fs = document.querySelectorAll('iframe[src*="challenges.cloudflare.com"]');
    if (!fs.length) return JSON.stringify({found:false});
    var f = fs[0];
    var r = f.getBoundingClientRect();
    var wasVisible = r.width > 30 && r.height > 20;
    // 放开祖先容器的裁剪
    var p = f.parentElement, depth = 0;
    while (p && depth < 6) {
      try {
        var st = getComputedStyle(p);
        if (st.overflow === 'hidden' || st.overflowY === 'hidden' || st.overflowX === 'hidden') {
          p.style.overflow = 'visible';
        }
        if (p.style && (p.style.height === '0px' || p.style.height === '0')) {
          p.style.height = 'auto';
        }
        if (p.getBoundingClientRect().height < 20) {
          p.style.height = 'auto';
          p.style.minHeight = '70px';
        }
      } catch (e) {}
      p = p.parentElement; depth++;
    }
    if (!wasVisible) {
      f.style.position = 'fixed';
      f.style.left = '120px';
      f.style.top = '160px';
      f.style.width = '300px';
      f.style.height = '65px';
      f.style.zIndex = '2147483647';
      f.style.display = 'block';
      f.style.visibility = 'visible';
      f.style.opacity = '1';
    }
    var r2 = f.getBoundingClientRect();
    return JSON.stringify({found:true, wasVisible:wasVisible, x:r2.x, y:r2.y, w:r2.width, h:r2.height});
  } catch (e) { return JSON.stringify({err:e.message}); }
})()`, false)
	if err != nil {
		return false
	}
	s, _ := v.(string)
	_ = os.WriteFile(filepath.Join(os.TempDir(), "cf-reveal-debug.json"), []byte(fmt.Sprint(s)), 0o644)
	return strings.Contains(fmt.Sprint(s), `"found":true`)
}

// cfWidgetPresent 判断页面 DOM 里到底有没有 Turnstile 组件。
//
// 这一条是「人机验证」误报的关键判据：
// Cursor 密码页常驻一句「在继续之前，我们需要确认您是真人。」，
// 那只是 WorkOS 的固定文案，页面上**并没有** Turnstile 组件。
// 之前只靠文本匹配，流程就永远卡在这句文案上，
// 提示还一直说「请手动完成人机验证」，看起来像程序坏了。
func (b *cursorBrowser) cfWidgetPresent(ctx context.Context) bool {
	v, err := b.evalJS(ctx, `(function(){
  try {
    // 真实挑战的判据（任一即可）：
    //   - challenges.cloudflare.com 的 iframe（包括 src 为空的：环境被判 bot 时 src 会留空）
    //   - .cf-turnstile / [data-sitekey] 容器
    //   - 已挂载的隐藏回包域 cf-turnstile-response（turnstile.render() 调用后一定生成，
    //     即使挑战被拒、iframe src 为空，它也在）
    // 注意不能只看 body 文案：Cursor 密码页常驻一句
    // “Before continuing, we need to be sure you are human.”，
    // 那句在没有真正组件时也在，只按文案匹配会永久卡死。
    var fs = document.querySelectorAll('iframe[src*="challenges.cloudflare.com"], .cf-turnstile, [data-sitekey]');
    if (fs.length > 0) return 'yes';
    // iframe 存在但 src 为空（挑战被服务器直接拒绝，没拉远端组件）：
    var ifr = document.querySelectorAll('iframe');
    for (var i = 0; i < ifr.length; i++) {
      var s = ifr[i].getAttribute('src') || '';
      if (s.indexOf('challenges.cloudflare.com') >= 0) return 'yes';
    }
    if (document.querySelector('input[name="cf-turnstile-response"], #cf-turnstile-wrapper, .cf-turnstile-response')) return 'yes';
    return 'no';
  } catch (e) { return 'no'; }
})()`, false)
	if err != nil {
		return false
	}
	s, _ := v.(string)
	return strings.TrimSpace(s) == "yes"
}

// cfShadowCheckbox 在所有 iframe target 里找 Turnstile 勾选框（shadow DOM）。
//
// 普通 querySelector 看不到 closed shadow root 里的 checkbox，
// 靠 iframe 尺寸猜坐标又经常点空。注入脚本会 hook attachShadow
// 并把勾选框相对视口的比例写进 window.__mmTS，这里把它读回来。
// 返回命中勾选框的 session、比例坐标和该 frame 的视口尺寸。
func (b *cursorBrowser) cfShadowCheckbox(ctx context.Context) (string, float64, float64, float64, float64, bool) {
	res, err := b.browserSend(ctx, "Target.getTargets", map[string]any{}, "")
	if err != nil {
		return "", 0, 0, 0, 0, false
	}
	result, _ := res["result"].(map[string]any)
	if result == nil {
		return "", 0, 0, 0, 0, false
	}
	list, _ := result["targetInfos"].([]any)
	for _, item := range list {
		tm, _ := item.(map[string]any)
		if tm == nil {
			continue
		}
		if ty, _ := tm["type"].(string); ty != "iframe" {
			continue
		}
		tid, _ := tm["targetId"].(string)
		if tid == "" {
			continue
		}
		sess := b.attachTargetID(ctx, tid)
		if sess == "" {
			continue
		}
		r, err := b.bc.send("Runtime.evaluate", map[string]any{
			"expression":    "window.__mmTSFind ? window.__mmTSFind() : (window.__mmTS || null)",
			"returnByValue": true,
		}, sess, 5*time.Second)
		if err != nil {
			continue
		}
		inner, _ := r["result"].(map[string]any)
		if inner == nil {
			continue
		}
		val, _ := inner["result"].(map[string]any)
		if val == nil {
			continue
		}
		m, ok := val["value"].(map[string]any)
		if !ok {
			continue
		}
		if found, _ := m["found"].(bool); !found {
			continue
		}
		xr, _ := m["xRatio"].(float64)
		yr, _ := m["yRatio"].(float64)
		iw, _ := m["iw"].(float64)
		ih, _ := m["ih"].(float64)
		if xr <= 0 || yr <= 0 || iw <= 0 || ih <= 0 {
			continue
		}
		return sess, xr, yr, iw, ih, true
	}
	return "", 0, 0, 0, 0, false
}

// cfShadowClick 点击 shadow DOM 里的 Turnstile 勾选框。
//
// 坐标在该 iframe 自己的视口里算，直接投递到它的 session，
// 免去「iframe targetId → 父文档 frameId → box model」的换算。
// 按下与抬起之间留 50–150ms，避免瞬间 down/up 被判定为合成事件。
func (b *cursorBrowser) cfShadowClick(ctx context.Context) bool {
	sess, xr, yr, iw, ih, ok := b.cfShadowCheckbox(ctx)
	if !ok {
		return false
	}
	cx := xr * iw
	cy := yr * ih
	_ = os.WriteFile(filepath.Join(os.TempDir(), "cf-shadow-hit.json"),
		[]byte(fmt.Sprintf(`{"session":%q,"x":%.1f,"y":%.1f,"iw":%.0f,"ih":%.0f}`, sess, cx, cy, iw, ih)), 0o644)
	send := func(typ string, extra map[string]any) {
		params := map[string]any{
			"type": typ, "x": cx, "y": cy, "button": "left", "clickCount": 1,
		}
		for k, v := range extra {
			params[k] = v
		}
		_, _ = b.bc.send("Input.dispatchMouseEvent", params, sess, 5*time.Second)
	}
	send("mouseMoved", map[string]any{"button": "none", "buttons": 0})
	send("mousePressed", map[string]any{"buttons": 1})
	select {
	case <-ctx.Done():
		return false
	case <-time.After(time.Duration(50+rand.Intn(101)) * time.Millisecond):
	}
	send("mouseReleased", map[string]any{"buttons": 0})
	return true
}

// cfClickWidgetAt 在页面坐标上点 Turnstile 组件的勾选框位置。
//
// 用于隐形组件被强制显示之后的点击：
// 勾选框在组件框左侧约 28px、垂直居中。
func (b *cursorBrowser) cfClickWidgetAt(ctx context.Context) bool {
	v, err := b.evalJS(ctx, `(function(){
  try {
    var fs = document.querySelectorAll('iframe[src*="challenges.cloudflare.com"]');
    if (!fs.length) return '';
    var r = fs[0].getBoundingClientRect();
    if (r.width < 30) return '';
    return JSON.stringify({x:r.x, y:r.y, w:r.width, h:r.height});
  } catch (e) { return ''; }
})()`, false)
	if err != nil {
		return false
	}
	s, _ := v.(string)
	if s == "" {
		return false
	}
	var box struct {
		X float64 `json:"x"`
		Y float64 `json:"y"`
		W float64 `json:"w"`
		H float64 `json:"h"`
	}
	if err := json.Unmarshal([]byte(s), &box); err != nil || box.W <= 0 {
		return false
	}
	cx := box.X + 28
	cy := box.Y + box.H/2
	_ = os.WriteFile(filepath.Join(os.TempDir(), "cf-widget-click-debug.json"),
		[]byte(fmt.Sprintf(`{"x":%.1f,"y":%.1f,"w":%.1f,"h":%.1f}`, box.X, box.Y, box.W, box.H)), 0o644)
	// 走真实鼠标轨迹：直接 down/up 太生硬，先移动过去再点。
	_, _ = b.sendWait(ctx, "Input.dispatchMouseEvent", map[string]any{
		"type": "mouseMoved", "x": cx, "y": cy, "button": "none", "clickCount": 0,
	})
	time.Sleep(120 * time.Millisecond)
	_, _ = b.sendWait(ctx, "Input.dispatchMouseEvent", map[string]any{
		"type": "mousePressed", "x": cx, "y": cy, "button": "left", "buttons": 1, "clickCount": 1,
	})
	time.Sleep(120 * time.Millisecond)
	_, _ = b.sendWait(ctx, "Input.dispatchMouseEvent", map[string]any{
		"type": "mouseReleased", "x": cx, "y": cy, "button": "left", "buttons": 0, "clickCount": 1,
	})
	return true
}

// send 发送一条 CDP 命令（不等待结果）。
func (b *cursorBrowser) send(method string, params map[string]any) {
	if b.conn == nil {
		return
	}
	b.msgID++
	if params == nil {
		params = map[string]any{}
	}
	raw, _ := json.Marshal(map[string]any{"id": b.msgID, "method": method, "params": params})
	_ = b.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	_ = b.conn.WriteMessage(websocket.TextMessage, raw)
}

func (b *cursorBrowser) evalJS(ctx context.Context, expr string, awaitPromise bool) (any, error) {
	if b.conn == nil {
		return nil, fmt.Errorf("浏览器连接未建立")
	}
	b.msgID++
	req := map[string]any{
		"id":     b.msgID,
		"method": "Runtime.evaluate",
		"params": map[string]any{
			"expression":    expr,
			"returnByValue": true,
			"awaitPromise":  awaitPromise,
		},
	}
	raw, _ := json.Marshal(req)
	_ = b.conn.SetWriteDeadline(time.Now().Add(30 * time.Second))
	if err := b.conn.WriteMessage(websocket.TextMessage, raw); err != nil {
		return nil, err
	}
	for {
		// CF 的注册页很重，渲染进程偶尔会卡一阵子，给足超时时间
		_ = b.conn.SetReadDeadline(time.Now().Add(120 * time.Second))
		_, data, err := b.conn.ReadMessage()
		if err != nil {
			return nil, err
		}
		var resp map[string]any
		if json.Unmarshal(data, &resp) != nil {
			continue
		}
		if meth, _ := resp["method"].(string); meth != "" {
			cursorCDPEvent(meth, data)
			continue
		}
		if id, _ := resp["id"].(float64); int(id) != b.msgID {
			continue
		}
		res, _ := resp["result"].(map[string]any)
		if res == nil {
			return nil, fmt.Errorf("CDP 返回异常: %s", string(data))
		}
		if ex, ok := res["exceptionDetails"]; ok {
			return nil, fmt.Errorf("页面脚本异常: %v", ex)
		}
		rv, _ := res["result"].(map[string]any)
		if rv == nil {
			return nil, nil
		}
		if val, ok := rv["value"]; ok {
			return val, nil
		}
		return nil, nil
	}
}

func (b *cursorBrowser) state(ctx context.Context) (*cursorPageState, error) {
	v, err := b.evalJS(ctx, "window.__mmState ? window.__mmState() : null", false)
	if err != nil {
		return nil, err
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("页面状态读取失败")
	}
	raw, _ := json.Marshal(m)
	var st cursorPageState
	_ = json.Unmarshal(raw, &st)
	return &st, nil
}

func (b *cursorBrowser) setInput(ctx context.Context, kind, value string) (bool, error) {
	v, err := b.evalJS(ctx, fmt.Sprintf("window.__mmSet(%q, %q)", kind, value), false)
	if err != nil {
		return false, err
	}
	ok, _ := v.(bool)
	return ok, nil
}

func (b *cursorBrowser) click(ctx context.Context, words ...string) (string, error) {
	list, _ := json.Marshal(words)
	v, err := b.evalJS(ctx, "window.__mmClick("+string(list)+")", false)
	if err != nil {
		return "", err
	}
	s, _ := v.(string)
	return s, nil
}

func (b *cursorBrowser) close() {
	if b.bc != nil {
		b.bc.close()
	}
	if b.conn != nil {
		_ = b.conn.Close()
	}
	if b.cmd != nil && b.cmd.Process != nil {
		killProcessTree(b.cmd.Process.Pid)
		_, _ = b.cmd.Process.Wait()
	}
	if b.cancel != nil {
		b.cancel()
	}
	if len(b.profileDir) > 0 && !b.keepProfile {
		_ = os.RemoveAll(b.profileDir)
	}
}

// cursorManualHuman 表示由用户手动完成人机验证（MINIMAX_CURSOR_MANUAL=1）。
// 程序不点击 Turnstile，只等待用户点完继续。
var cursorManualHuman = os.Getenv("MINIMAX_CURSOR_MANUAL") == "1"

// stealthJS 伪装基本指纹：去掉 webdriver 标记、补 plugins/languages/chrome 对象、改 permissions.query。
// 注入到每个文档前 + 当前文档都各走一遍，降低 CF Turnstile 的风控判定。
const stealthJS = `(function(){
  if (window.__cfStealth) { return; }
  window.__cfStealth = true;

  // ---- 让被改过的原生函数看起来还是原生 ----
  // Cloudflare 会检查 Function.prototype.toString 的输出：
  // 被代理过的 getParameter 一旦吐出 JS 源码就直接判定为自动化。
  var nativeToString = Function.prototype.toString;
  var nativeCodes = [];
  var markNative = function (fn, name) {
    try {
      Object.defineProperty(fn, '__stealthNativeName', { value: name, configurable: true });
      nativeCodes.push(fn);
    } catch (e) {}
    return fn;
  };
  Function.prototype.toString = function () {
    try {
      if (this === Function.prototype.toString) {
        return 'function toString() { [native code] }';
      }
      if (this && this.__stealthNativeName) {
        return 'function ' + this.__stealthNativeName + '() { [native code] }';
      }
    } catch (e) {}
    return nativeToString.call(this);
  };
  markNative(Function.prototype.toString, 'toString');

  try { Object.defineProperty(navigator, 'webdriver', { get: function(){ return false; }, configurable: true }); } catch (e) {}
  // 只在原生 plugins 不可用时才补一份。
  // 正常 Chrome 本来就有 PluginArray，硬塞普通数组反而会被 instanceof 判定识破。
  try {
    if (!navigator.plugins || !navigator.plugins.length) {
      var ps = [
        { name: 'PDF Viewer', filename: 'internal-pdf-viewer', description: 'PDF Viewer' },
        { name: 'Chrome PDF Plugin', filename: 'internal-pdf-viewer', description: 'PDF' },
        { name: 'Chromium PDF Viewer', filename: 'internal-pdf-viewer', description: 'PDF' },
        { name: 'Native Client', filename: 'npp32dpuc', description: '' }
      ];
      ps.length = 4;
      Object.defineProperty(navigator, 'plugins', { get: function(){ return ps; }, configurable: true });
    }
  } catch (e) {}
  try { if (!navigator.languages || !navigator.languages.length) {
    Object.defineProperty(navigator, 'languages', { get: function(){ return ['en-US', 'en']; }, configurable: true });
  } } catch (e) {}
  try { if (!window.chrome) { window.chrome = { app: {}, runtime: {}, csi: function(){ return {}; } }; } } catch (e) {}
  try {
    var origQuery = navigator.permissions && navigator.permissions.query;
    if (origQuery) {
      navigator.permissions.query = markNative(function (parameters) {
        if (parameters && parameters.name === 'notifications') {
          return Promise.resolve({ state: Notification.permission });
        }
        return origQuery.call(navigator.permissions, parameters);
      }, 'query');
    }
  } catch (e) {}

  // ---- GPU 指纹伪装 ----
  // 没有显卡的服务器（VPS + Xvfb）上 Chrome 只能用 SwiftShader 软渲染，
  // renderer 串是明确的 bot 特征；而且软渲染的能力参数（MAX_TEXTURE_SIZE
  // 只有 8192、没有 WebGPU 适配器）跟真实桌面 GPU 对不上，Cloudflare 一比就露馅。
  // 这里把渲染器、能力参数、扩展数一起改成常见桌面核显（Iris Xe）的样子。
  try {
    var FAKE_RENDERER = 'ANGLE (Intel, Mesa Intel(R) UHD Graphics 620 (CML GT2), OpenGL 4.6 (Core Profile) Mesa 25.2.8)';
    var FAKE_VENDOR = 'Google Inc. (Intel)';
    var UNMASKED_VENDOR_WEBGL = 0x9245;
    var UNMASKED_RENDERER_WEBGL = 0x9246;
    var VERSION = 0x1F02;
    var SHADING_LANGUAGE_VERSION = 0x8B8C;
    var FAKE_VERSION = 'WebGL 1.0 (OpenGL ES 2.0 Chromium)';
    var FAKE_GLSL = 'WebGL GLSL ES 1.0 (OpenGL ES GLSL ES 1.0 Chromium)';
    var P = {
      3379: 16384, 34024: 16384, 3386: [16384, 16384], 35655: 1024, 35657: 1024,
      35658: 30, 34921: 16, 35660: 32, 35661: 16, 32874: 2048, 36347: 2048,
      34923: 65535, 34922: 65535, 33901: [1, 7], 33902: [1, 1024], 32974: 4,
      35071: 8, 35373: 4, 35374: 4, 35375: 4, 35376: 4, 35377: 4,
      3386: [16384, 16384], 2978: [0, 0, 1920, 1080], 2979: [0, 0, 1920, 1080],
      7936: 'WebKit WebGL', 7937: 'WebKit WebGL'
    };
    var patchGL = function(proto){
      if (!proto || !proto.getParameter) return;
      var orig = proto.getParameter;
      var patched = function(p){
        try {
          if (p === UNMASKED_RENDERER_WEBGL) return FAKE_RENDERER;
          if (p === UNMASKED_VENDOR_WEBGL) return FAKE_VENDOR;
          if (p === VERSION) return FAKE_VERSION;
          if (p === SHADING_LANGUAGE_VERSION) return FAKE_GLSL;
          if (Object.prototype.hasOwnProperty.call(P, p)) {
            var v = P[p];
            return (v && v.slice) ? v.slice() : v;
          }
        } catch (e) {}
        return orig.apply(this, arguments);
      };
      try { proto.getParameter = markNative(patched, 'getParameter'); } catch (e) {}
    };
    patchGL(window.WebGLRenderingContext && window.WebGLRenderingContext.prototype);
    patchGL(window.WebGL2RenderingContext && window.WebGL2RenderingContext.prototype);
  } catch (e) {}

  // ---- WebGPU 适配器 ----
  // 真机上 navigator.gpu.requestAdapter() 一定有适配器，
  // 软渲染机器上返回 null，日志里就是 "No available adapters."，也是明显的机器特征。
  try {
    if (navigator.gpu && !navigator.gpu.__stealth) {
      var fakeInfo = {
        vendor: 'intel', architecture: 'gen-12lp', device: '0x9a60',
        description: 'Intel(R) Iris(R) Xe Graphics (0x9A60)'
      };
      var fakeAdapter = {
        features: new Set(), limits: {}, isFallbackAdapter: false,
        info: fakeInfo,
        requestAdapterInfo: function(){ return Promise.resolve(fakeInfo); },
        requestDevice: function(){ return Promise.resolve({ features: new Set(), limits: {}, queue: {}, destroy: function(){} }); }
      };
      try { Object.defineProperty(navigator.gpu, '__stealth', { value: true, configurable: true }); } catch (e) {}
      try {
        navigator.gpu.requestAdapter = markNative(function(){ return Promise.resolve(fakeAdapter); }, 'requestAdapter');
      } catch (e) {}
    }
  } catch (e) {}

  // ---- 鼠标屏幕坐标一致性 ----
  // Xvfb / headless 下 MouseEvent.screenX/screenY 经常是 0 或负数，
  // Turnstile 会拿它和 clientX 对照，对不上就是明显的自动化信号。
  // 这里改成「窗口原点 + 客户端坐标」的派生值，保证自洽（不是拍一个固定随机数）。
  try {
    var orgX = (typeof window.screenX === 'number' && window.screenX >= 0) ? window.screenX : 0;
    var orgY = (typeof window.screenY === 'number' && window.screenY >= 0) ? window.screenY : 0;
    if (MouseEvent && MouseEvent.prototype) {
      Object.defineProperty(MouseEvent.prototype, 'screenX', {
        configurable: true,
        get: function () {
          try { return Math.round(orgX + (this.clientX || 0)); } catch (e) { return orgX; }
        }
      });
      Object.defineProperty(MouseEvent.prototype, 'screenY', {
        configurable: true,
        get: function () {
          try { return Math.round(orgY + (this.clientY || 0)); } catch (e) { return orgY; }
        }
      });
    }
  } catch (e) {}

  // ---- 抓 Turnstile 勾选框（shadow DOM） ----
  // Turnstile 的 checkbox 在 closed/open shadow root 里，
  // 普通 querySelectorAll 看不到，之前只能靠 iframe 尺寸猜点击位置。
  // 这里 hook attachShadow + 兜底扫描，把勾选框相对视口的比例存进 window.__mmTS。
  try {
    var reportTS = function (root) {
      try {
        var cb = root.querySelector('input[type=checkbox]');
        if (!cb) { return false; }
        var r = cb.getBoundingClientRect();
        if (r.width <= 0 || r.height <= 0) { return false; }
        if (!window.innerWidth || !window.innerHeight) { return false; }
        window.__mmTS = {
          found: true,
          xRatio: (r.left + r.width / 2) / window.innerWidth,
          yRatio: (r.top + r.height / 2) / window.innerHeight,
          iw: window.innerWidth,
          ih: window.innerHeight
        };
        return true;
      } catch (e) { return false; }
    };
    if (Element && Element.prototype && Element.prototype.attachShadow &&
        !Element.prototype.attachShadow.__mmHooked) {
      var origAttachShadow = Element.prototype.attachShadow;
      var hookedAttachShadow = function (init) {
        var sr = origAttachShadow.call(this, init);
        try {
          if (sr && !reportTS(sr)) {
            var mo = new MutationObserver(function () {
              if (reportTS(sr)) { mo.disconnect(); }
            });
            mo.observe(sr, { childList: true, subtree: true });
          }
        } catch (e) {}
        return sr;
      };
      try { Object.defineProperty(hookedAttachShadow, '__mmHooked', { value: true }); } catch (e) {}
      Element.prototype.attachShadow = markNative(hookedAttachShadow, 'attachShadow');
    }
    // 兜底：hook 装上之前就创建好的 shadow root，直接扫一遍。
    window.__mmTSFind = function () {
      if (window.__mmTS && window.__mmTS.found) { return window.__mmTS; }
      try {
        var all = document.querySelectorAll('*');
        for (var i = 0; i < all.length; i++) {
          var sr = all[i].shadowRoot;
          if (sr && reportTS(sr)) { return window.__mmTS; }
        }
      } catch (e) {}
      return null;
    };
  } catch (e) {}
})();`

// launchCursorBrowser 启动一个带代理桥的 Chrome 并打开指定页面。
func launchCursorBrowser(ctx context.Context, chromePath, proxyBridge, profileRoot, startURL string) (*cursorBrowser, error) {
	return launchCursorBrowserEx(ctx, chromePath, proxyBridge, profileRoot, startURL, nil, false, "")
}

// launchCursorBrowserEx 扩展启动：extraArgs 追加 Chrome 启动参数；
// warmProfile=true 时复用固定 cf-warm-profile 目录，让 Turnstile 风控信任跨次累积。
//
// fixedProfile 不为空时用这个固定目录并且运行结束后保留（调试续跑用：
// 登录一次之后后续都还是登录态，不用重复注册 / 激活）。
// 之前这里是全局变量 cfExplicitProfileDir，结果 CF 续跑模式设置之后，
// 同进程里 Cursor 的浏览器也会拿到 CF 的 profile 目录，两个平台抢同一个
// Chrome 数据目录。改成参数传递后各平台互不影响。
func launchCursorBrowserEx(ctx context.Context, chromePath, proxyBridge, profileRoot, startURL string, extraArgs []string, warmProfile bool, fixedProfile string) (*cursorBrowser, error) {
	if strings.TrimSpace(chromePath) == "" {
		return nil, fmt.Errorf("Chrome 路径未配置")
	}
	port, err := freeLocalPort()
	if err != nil {
		return nil, err
	}
	var profileDir string
	keepProfile := warmProfile
	if fixedProfile != "" {
		// 指定了固定 profile：保留目录，登录态可以跨次复用（调试 CF 支付页时用）
		profileDir = fixedProfile
		keepProfile = true
	} else if warmProfile {
		profileDir = filepath.Join(profileRoot, "cf-warm-profile")
	} else {
		profileDir = filepath.Join(profileRoot, fmt.Sprintf("cursor-%d-%d", time.Now().UnixNano(), port))
	}
	if err := os.MkdirAll(profileDir, 0o755); err != nil {
		return nil, err
	}
	// 上一次调试如果被强杀，Chrome 进程可能还占着这个 profile 目录，
	// 新开的 Chrome 会直接 "Opening in existing browser session" 然后退出，
	// 表现就是「CDP 浏览器未就绪」。这里只清占用同一个 profile 的进程，
	// 不会碰到用户自己的 Chrome。
	killChromeUsingProfile(profileDir)
	bctx, cancel := context.WithCancel(ctx)
	args := []string{
		"--remote-debugging-port=" + strconv.Itoa(port),
		"--user-data-dir=" + profileDir,
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-background-networking",
		"--disable-background-timer-throttling",
		"--disable-backgrounding-occluded-windows",
		"--disable-renderer-backgrounding",
		"--disable-component-update",
		"--disable-domain-reliability",
		"--no-pings",
		// 不再带 AutomationControlled 开关：那个 flag 会让 Chrome 顶栏弹红色警告条，
		// Turnstile 风控会把它当作自动化信号（"You are using an unsupported command-line flag"）。
		"--disable-session-crashed-browsing",
		"--disable-breakpad",
		// 被 taskkill 后 Chrome 会弹 "Restore pages?" 气泡挡住页面，压制掉。
		"--hide-crash-restore-bubble",
		"--window-size=1440,900",
	}
	// 窗口摆在屏幕左上角，人机验证由用户自己点。
	args = append(args, "--window-position=40,40")
	if runtime.GOOS != "windows" {
		args = append(args, "--no-sandbox")
		// 无显卡的服务器（VPS + Xvfb）上 Chrome 默认拿不到 WebGL：
		// getContext('webgl') 返回 null。
		// Turnstile 的挑战强依赖 WebGL，WebGL 一没了它就直接报
		// “Unable to verify the user is human”，既不是“等点击”也没法重试。
		// Chrome 137 起软件 WebGL 默认关闭，必须显式开 SwiftShader。
		//
		// 但 SwiftShader 的 renderer 串（"ANGLE (Google, Vulkan ... SwiftShader Device)"）
		// 在 Cloudflare 的指纹库里是明确的 bot 特征，会被强制要求交互式验证。
		// 所以这里允许切到 mesa 的 llvmpipe（renderer 显示为 "Mesa/X.org"），
		// 或者是硬件 GPU。用 MINIMAX_CHROME_GL 覆盖：swiftshader / llvmpipe / angle / off。
		switch strings.ToLower(strings.TrimSpace(os.Getenv("MINIMAX_CHROME_GL"))) {
		case "off":
			// 明确关掉（只有确认这台机器有真 GPU 时才用）。
		case "llvmpipe":
			args = append(args, "--enable-unsafe-swiftshader",
				"--use-gl=angle", "--use-angle=gl-llvmpipe")
		case "vulkan":
			// 走 mesa 的 lavapipe（软件 Vulkan）。
			// renderer 会显示成 "ANGLE (Mesa, Vulkan 1.4.x (llvmpipe...))"，
			// 比 SwiftShader 那个 "ANGLE (Google, Vulkan ... SwiftShader Device)"
			// 少一层明显的 bot 特征。
			// 需要系统里装了 mesa 的 lavapipe ICD（Debian/Ubuntu: mesa-vulkan-drivers），
			// 并且环境变量 VK_ICD_FILENAMES 指向 lvp_icd.json。
			args = append(args, "--enable-unsafe-swiftshader",
				"--use-gl=angle", "--use-angle=vulkan",
				"--ignore-gpu-blocklist", "--disable-gpu-sandbox")
		case "angle":
			args = append(args, "--enable-unsafe-swiftshader", "--use-gl=angle")
		default:
			args = append(args, "--enable-unsafe-swiftshader")
		}
	}
	if strings.TrimSpace(proxyBridge) != "" {
		args = append(args, "--proxy-server="+proxyBridge)
		// 本机回环地址直连，不要走代理。
		// 自检页面 / 面板回调都是 127.0.0.1，被代理转发后连不上，
		// 表现是页面加载出来是空的。
		//
		// 注意：一旦显式给了 --proxy-bypass-list，Chrome 就**不再**用默认的隐式
		// 直连列表（localhost / 127.0.0.1 / [::1]），所以必须自己把它们写回去。
		// 而 "<-loopback>" 这个特殊 token 的含义是「从列表里**减掉**回环」，
		// 正好和这里想要的相反 —— 之前写成 "<-loopback>" 等于把回环流量丢给代理，
		// 结果本地自检页只加载出半截 HTML，Turnstile 脚本压根没执行。
		args = append(args, "--proxy-bypass-list=localhost;127.0.0.1;[::1]")
	} else if os.Getenv("MINIMAX_CHROME_SYSTEM_PROXY") != "1" {
		// 没有代理桥时必须让 Chrome 绕过 Windows 系统代理（WinINET 代理）。
		// 否则 Chrome 会静默走系统代理（比如本机的全局 VPN），而 Go 侧是直连，
		// 两边出口 IP 不一致：Turnstile 看到的 IP 和 Graph 取信 IP 对不上，
		// 会被判成自动化 / 代理滥用。想保留旧行为可以设 MINIMAX_CHROME_SYSTEM_PROXY=1。
		args = append(args, "--no-proxy-server")
	}
	args = append(args, startURL)
	if len(extraArgs) > 0 {
		args = append(args, extraArgs...)
	}

	cmd := exec.CommandContext(bctx, chromePath, args...)
	cmd.SysProcAttr = chromeSysProcAttr()
	// 无显卡时若走 lavapipe（MINIMAX_CHROME_GL=vulkan），必须把 ICD 路径
	// 塞进 Chrome 进程环境；只在 shell 里 export 不够，子进程不一定继承。
	if runtime.GOOS != "windows" {
		env := os.Environ()
		if strings.EqualFold(strings.TrimSpace(os.Getenv("MINIMAX_CHROME_GL")), "vulkan") {
			icd := strings.TrimSpace(os.Getenv("VK_ICD_FILENAMES"))
			if icd == "" {
				icd = "/usr/share/vulkan/icd.d/lvp_icd.json"
			}
			env = append(env, "VK_ICD_FILENAMES="+icd)
		}
		cmd.Env = env
	}
	// 抓一下 Chrome 自己的输出：启动失败时（比如 profile 被占用）只有它会说明原因
	var chromeOut bytes.Buffer
	cmd.Stdout = &chromeOut
	cmd.Stderr = &chromeOut
	if err := cmd.Start(); err != nil {
		cancel()
		if !warmProfile {
			_ = os.RemoveAll(profileDir)
		}
		return nil, fmt.Errorf("启动 Chrome 失败: %w", err)
	}
	// 把 Chrome 挂到 kill-on-close 作业对象：宿主进程无论怎么退出
	// （关窗口 / 被强杀 / 崩溃），Chrome 进程树都会跟着结束。
	assignToChromeKillJob(cmd.Process)
	b := &cursorBrowser{cmd: cmd, cancel: cancel, profileDir: profileDir, keepProfile: keepProfile}

	directHTTP := &http.Client{Transport: &http.Transport{Proxy: nil}, Timeout: 5 * time.Second}
	wsURL := ""
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			b.close()
			return nil, ctx.Err()
		}
		resp, err := directHTTP.Get(fmt.Sprintf("http://127.0.0.1:%d/json/list", port))
		if err == nil {
			raw, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			var targets []struct {
				Type                 string `json:"type"`
				URL                  string `json:"url"`
				ID                   string `json:"id"`
				WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
			}
			if json.Unmarshal(raw, &targets) == nil {
				for _, t := range targets {
					if t.Type == "page" && t.WebSocketDebuggerURL != "" {
						wsURL = t.WebSocketDebuggerURL
						break
					}
				}
			}
		}
		if wsURL != "" {
			break
		}
		time.Sleep(400 * time.Millisecond)
	}
	if wsURL == "" {
		time.Sleep(500 * time.Millisecond)
		b.close()
		tail := strings.TrimSpace(chromeOut.String())
		if len(tail) > 600 {
			tail = tail[len(tail)-600:]
		}
		if tail == "" {
			tail = "(Chrome 没有输出)"
		}
		return nil, fmt.Errorf("CDP 浏览器未就绪；Chrome 输出：%s", tail)
	}
	conn, _, err := websocket.DefaultDialer.DialContext(ctx, wsURL, nil)
	if err != nil {
		b.close()
		return nil, fmt.Errorf("连接 CDP 失败: %w", err)
	}
	b.conn = conn
	b.port = port
	if vresp, verr := directHTTP.Get(fmt.Sprintf("http://127.0.0.1:%d/json/version", port)); verr == nil {
		vraw, _ := io.ReadAll(vresp.Body)
		_ = vresp.Body.Close()
		var ver struct {
			WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
		}
		if json.Unmarshal(vraw, &ver) == nil && ver.WebSocketDebuggerURL != "" {
			if bconn, _, derr := websocket.DefaultDialer.DialContext(ctx, ver.WebSocketDebuggerURL, nil); derr == nil {
				b.bc = newBrowserConn(bconn)
			}
		}
	}
	// 先注入 stealth（当前文档 + 后续所有文档），再注页面脚本。
	b.send("Page.enable", nil)
	// MINIMAX_STEALTH=0 可完全关掉指纹伪装，用来对照实验：
	// 伪装本身有可能把 Cloudflare 的一致性校验搞崩，
	// 那样反而会把本来能过的账号判成机器人。
	if os.Getenv("MINIMAX_STEALTH") != "0" {
		// MINIMAX_NO_STEALTH=1 时跳过指纹伪装，用于排查 Turnstile 是否
		// 因为我们的注入反而被判成机器人（“无法验证用户为真人”）。
		if os.Getenv("MINIMAX_NO_STEALTH") != "1" {
			_, _ = b.sendWait(ctx, "Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": stealthJS})
			_, _ = b.evalJS(ctx, stealthJS, false)
		}
	}
	// 跨域 iframe（Turnstile 的 challenge 组件就在 challenges.cloudflare.com 里）
	// 是独立的 CDP target，主页面的 stealth 注入管不到它。
	// 这里把 GPU 伪装也注入到这些 iframe 里。
	b.startFrameInjector(ctx)

	if _, err := b.evalJS(ctx, cursorPageHelperJS, false); err != nil {
		b.close()
		return nil, fmt.Errorf("注入页面脚本失败: %w", err)
	}
	return b, nil
}

// CursorResult 是一次 Cursor 注册的结果。
type CursorResult struct {
	SignInID string
	User     string
	Email    string
}

// CursorFlow 负责一次 Cursor 注册 + 授权。
type CursorFlow struct {
	Panel      *PanelClient
	ChromePath string
	ProxyBidge string
	ProfileDir string
	// Password 新建 Cursor 账号时设置的密码，留空则用随机强密码。
	Password string
	// FetchLink 取回邮箱里的确认链接（Cursor 的“确认变更账号”邮件）。
	FetchLink func(ctx context.Context, notBefore time.Time) (string, error)
}
