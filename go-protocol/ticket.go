package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

type TicketResult struct {
	Ticket   string            `json:"ticket"`
	Cookies  map[string]string `json:"cookies"`
	UUID     string            `json:"uuid,omitempty"`
	DeviceID string            `json:"deviceId,omitempty"`
	// ExitIP 是取票浏览器看到的出口 IP，用于排障对比。
	ExitIP string `json:"exitIp,omitempty"`
	// Fingerprint 是出票浏览器的真实环境指纹（UA / Client-Hints / 屏幕 / 硬件 / 时区）。
	// 协议请求必须复用它，否则服务端一眼就能看出"票据是浏览器的、请求是脚本发的"。
	Fingerprint BrowserFingerprint `json:"fingerprint,omitempty"`
}

type TicketProvider interface {
	// targetURL 是面板 /api/plugin-signin 返回的完整授权 URL。
	AcquireTicket(ctx context.Context, targetEmail string, userCode string, targetURL string) (*TicketResult, error)
}

type ExternalTicketProvider struct {
	Endpoint string
	HTTP     *http.Client
}

func (e *ExternalTicketProvider) AcquireTicket(ctx context.Context, targetEmail string, userCode string, targetURL string) (*TicketResult, error) {
	if strings.TrimSpace(e.Endpoint) == "" {
		return nil, errors.New("外部票据接口 URL 未配置")
	}
	payload, _ := json.Marshal(map[string]any{
		"action":     "send_code",
		"email":      targetEmail,
		"user_code":  userCode,
		"target_url": targetURL,
		"origin":     minimaxOrigin,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.Endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	client := e.HTTP
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("外部票据接口请求失败: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("外部票据接口 HTTP %d: %s", resp.StatusCode, string(raw))
	}
	var out TicketResult
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("外部票据接口返回 JSON 无效: %w", err)
	}
	if strings.TrimSpace(out.Ticket) == "" {
		return nil, fmt.Errorf("外部票据接口未返回 ticket: %s", string(raw))
	}
	if out.Cookies == nil {
		out.Cookies = map[string]string{}
	}
	return &out, nil
}

type PureGoCDPTicketProvider struct {
	ChromePath  string
	ProxyBridge string
	SiteKey     string
	ProfileRoot string
	// TimezoneID 是配置里指定的时区（比如 Asia/Shanghai）。
	// 必须让浏览器的时区和它一致：
	// 浏览器是 America/Chicago、协议侧是 Asia/Shanghai，
	// 这种自相矛盾本身就是异常信号。
	TimezoneID string
}

// chromeUserAgent 返回用于 CDP 覆盖的 UA。
//
// Linux 上的默认 UA 是 "Mozilla/5.0 (X11; Linux x86_64)"，
// 真实用户几乎不会出现 X11 UA，而 reCAPTCHA / Akamai 都在盯着它。
// 这里统一伪装成 Windows Chrome，让 UA / platform / WebGL 三者自洽。
func chromeUserAgent(chromePath string) string {
	if v := strings.TrimSpace(os.Getenv("MINIMAX_CHROME_UA")); v != "" {
		return v
	}
	ver := "131.0.0.0"
	if out, err := exec.Command(chromePath, "--version").Output(); err == nil {
		fields := strings.Fields(string(out))
		for _, f := range fields {
			if strings.HasPrefix(f, "Google Chrome ") {
				if v := strings.TrimPrefix(f, "Google Chrome "); v != "" {
					ver = v
				}
			}
		}
	}
	return fmt.Sprintf("Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/%s Safari/537.36", ver)
}

// timezoneID 返回给 CDP 用的时区，默认取系统设置。
func timezoneID() string {
	if v := strings.TrimSpace(os.Getenv("MINIMAX_TZ")); v != "" {
		return v
	}
	if name, _ := time.Now().Zone(); name != "" {
		return name
	}
	return "Asia/Shanghai"
}

// chromeVersionFromUA 从 UA 里解析 Chrome 主版本号（"157"）。
func chromeVersionFromUA(ua string) string {
	idx := strings.Index(ua, "Chrome/")
	if idx < 0 {
	return ""
	}
rest := ua[idx+len("Chrome/"):]
cut := len(rest)
	for i, c := range rest {
		if c < '0' || c > '9' {
			cut = i
			break
		}
	}
	if cut <= 0 {
		return ""
	}
	return rest[:cut]
}

// chromeFullVersionFromUA 从 UA 里解析完整版本（"157.0.8103.51"）。
func chromeFullVersionFromUA(ua string) string {
	idx := strings.Index(ua, "Chrome/")
	if idx < 0 {
		return ""
	}
	rest := ua[idx+len("Chrome/"):]
	cut := len(rest)
	for i, c := range rest {
		if c != '.' && (c < '0' || c > '9') {
			cut = i
			break
		}
	}
	return rest[:cut]
}

// userAgentMetadataFor 为被覆盖的 UA 补一份配套的 Client-Hints 元数据。
//
// 关键点：Chrome 在「UA 被覆盖但没有 metadata」时，
// 会把 sec-ch-ua / sec-ch-ua-platform 全部不发出去。
// 真实 Chrome 每个 HTTPS 请求都带这些头，
// 不带 = 明显的非浏览器特征。
func userAgentMetadataFor(version string) map[string]any {
	major := version
	if v := chromeVersionFromUA("Chrome/" + version); v != "" {
		major = v
	}
	if major == "" {
		major = "131"
	}
	full := version
	if full == "" {
		full = major + ".0.0.0"
	}
	brands := []map[string]string{
		{"brand": "Not_A Brand", "version": "8"},
		{"brand": "Chromium", "version": major},
		{"brand": "Google Chrome", "version": major},
	}
	fullList := []map[string]string{
		{"brand": "Not_A Brand", "version": "8.0.0.0"},
		{"brand": "Chromium", "version": full},
		{"brand": "Google Chrome", "version": full},
	}
	return map[string]any{
		"brands":          brands,
		"fullVersionList": fullList,
		"fullVersion":     full,
		"platform":        "Windows",
		"platformVersion": "10.0.0",
		"architecture":    "x86",
		"model":           "",
		"mobile":          false,
		"bitness":         "",
		"wow64":           false,
	}
}

func freeLocalPort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port, nil
}

func (c *PureGoCDPTicketProvider) AcquireTicket(ctx context.Context, _ string, userCode string, targetURL string) (*TicketResult, error) {
	if strings.TrimSpace(c.ChromePath) == "" {
		return nil, errors.New("Chrome 路径未配置")
	}
	if strings.TrimSpace(c.SiteKey) == "" {
		return nil, errors.New("MINIMAX_RECAPTCHA_SITE_KEY 未配置")
	}
	// 每个账号独立一个 Chrome 进程 + 全新 profile。
	//
	// 参考实现（scripts/minimax-fast-batch.mjs 的 startCdpBrowser）：
	// 先 fs.rm 删掉 profile 目录再起 Chrome，
	// 一个账号一个进程，账号之间环境完全隔离。
	// 之前 Go 版用常驻 Chrome + browser context，
	// 账号之间共享进程环境，反而更像自动化批量。
	port, err := freeLocalPort()
	if err != nil {
		return nil, err
	}
	profileDir := filepath.Join(c.ProfileRoot, fmt.Sprintf("cdp-%d-%d", time.Now().UnixNano(), port))
	if err := os.MkdirAll(profileDir, 0o755); err != nil {
		return nil, err
	}
	defer func() {
		_ = os.RemoveAll(profileDir)
	}()
	// 取票页面必须是 unified-login（站点自己的 reCAPTCHA 渲染页），
	// 并把 login_redirect 指到面板给的授权地址。
	//
	// 参考实现（scripts/minimax-fast-batch.mjs 的 prewarmUrl）：
	//   https://account.minimax.io/unified-login?login_redirect=<URL编码的 path+query>
	//
	// 直接打开 /oauth-authorize 或自己拼简化 URL 都拿不到站点渲染的
	// reCAPTCHA 组件，execute() 返回的票据上下文对不上。
	loginRedirect := ""
	if raw := strings.TrimSpace(targetURL); raw != "" {
		if parsed, perr := url.Parse(raw); perr == nil && parsed.Path != "" {
			loginRedirect = parsed.Path
			if parsed.RawQuery != "" {
				loginRedirect += "?" + parsed.RawQuery
			}
		}
	}
	if loginRedirect == "" {
		loginRedirect = "/oauth-authorize?user_code=" + url.QueryEscape(userCode)
	}
	prewarmURL := minimaxOrigin + "/unified-login?login_redirect=" + url.QueryEscape(loginRedirect)

	args := []string{
		"--remote-debugging-port=" + strconv.Itoa(port),
		"--user-data-dir=" + profileDir,
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-background-networking",
		"--disable-background-timer-throttling",
		"--disable-backgrounding-occluded-windows",
		"--disable-renderer-backgrounding",
		"--disable-features=Translate",
		"--disable-component-update",
		"--disable-domain-reliability",
		"--no-pings",
		"--window-position=-32000,-32000",
		"--window-size=1920,1080",
	}
	if runtime.GOOS != "windows" {
		// Linux 下 root 运行 Chrome 必须关闭沙箱
		args = append(args, "--no-sandbox")
		// 无显卡的服务器（VPS + Xvfb）上 Chrome 默认拿不到 WebGL：
		// getContext('webgl') 返回 null（实测 renderer=NONE）。
		// reCAPTCHA Enterprise 强依赖 WebGL，WebGL 缺失直接判非真人，
		// 表现就是发码时 1200063（Verification failed）。
		//
		// MINIMAX_CHROME_GL 可选：
		//   vulkan   —— mesa lavapipe（软件 Vulkan），renderer 显示为
		//               "ANGLE (Mesa, Vulkan ...)"，比 SwiftShader 少一层 bot 特征
		//   llvmpipe —— mesa llvmpipe（OpenGL）
		//   swiftshader —— Chrome 自带软件渲染（默认）
		//   off      —— 完全关掉（只有确认有真 GPU 时才用）
		switch strings.ToLower(strings.TrimSpace(os.Getenv("MINIMAX_CHROME_GL"))) {
		case "off":
			// 明确关掉。
		case "llvmpipe":
			args = append(args, "--enable-unsafe-swiftshader",
				"--use-gl=angle", "--use-angle=gl-llvmpipe")
		case "vulkan":
			args = append(args, "--enable-unsafe-swiftshader",
				"--use-gl=angle", "--use-angle=vulkan",
				"--ignore-gpu-blocklist", "--disable-gpu-sandbox")
		case "angle":
			args = append(args, "--enable-unsafe-swiftshader", "--use-gl=angle")
		default:
			args = append(args, "--enable-unsafe-swiftshader")
		}
	}
	if strings.TrimSpace(c.ProxyBridge) != "" {
		args = append(args, "--proxy-server="+c.ProxyBridge)
	}
	args = append(args, "about:blank")

	// 上一次没退干净的 Chrome 可能还占着这个 profile 目录，
	// 新开的会直接转发到旧实例然后自己退出（CDP 浏览器未就绪）。
	killChromeUsingProfile(profileDir)

	cmd := exec.CommandContext(ctx, c.ChromePath, args...)
	cmd.SysProcAttr = chromeSysProcAttr()
	// MINIMAX_CHROME_GL=vulkan 时要告诉 Chrome 去加载 mesa 的 lavapipe ICD，
	// 否则它找不到软件 Vulkan 驱动，WebGL 依旧是空的（renderer=NONE）。
	// 环境变量必须注入到 Chrome 子进程，shell 里 export 是不够的。
	if runtime.GOOS != "windows" {
		if strings.EqualFold(strings.TrimSpace(os.Getenv("MINIMAX_CHROME_GL")), "vulkan") {
			icd := strings.TrimSpace(os.Getenv("VK_ICD_FILENAMES"))
			if icd == "" {
				for _, cand := range []string{
					"/usr/share/vulkan/icd.d/lvp_icd.json",
					"/usr/share/vulkan/icd.d/lvp_icd.x86_64.json",
				} {
					if _, serr := os.Stat(cand); serr == nil {
						icd = cand
						break
					}
				}
			}
			if icd != "" {
				cmd.Env = append(os.Environ(), "VK_ICD_FILENAMES="+icd)
			}
		}
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("启动 Chrome 失败: %w", err)
	}
	defer func() {
		if cmd.Process != nil {
			killProcessTree(cmd.Process.Pid)
			_, _ = cmd.Process.Wait()
		}
	}()

	directHTTP := &http.Client{
		Transport: &http.Transport{Proxy: nil},
		Timeout:   5 * time.Second,
	}
	var browserWS string
	var targetID string
	deadline := time.Now().Add(25 * time.Second)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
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
						browserWS = t.WebSocketDebuggerURL
						targetID = t.ID
						break
					}
				}
			}
			if browserWS != "" && targetID != "" {
				break
			}
		}
		time.Sleep(400 * time.Millisecond)
	}
	if browserWS == "" {
		return nil, errors.New("CDP 浏览器未就绪")
	}

	conn, _, err := websocket.DefaultDialer.DialContext(ctx, browserWS, nil)
	if err != nil {
		return nil, fmt.Errorf("连接 CDP WebSocket 失败: %w", err)
	}
	defer conn.Close()

	cdp := &cdpSession{conn: conn}
	attachTarget, err := cdp.call(ctx, "Target.attachToTarget", map[string]any{
		"targetId": targetID,
		"flatten":  true,
	})
	if err != nil {
		return nil, fmt.Errorf("连接 CDP 页面会话失败: %w", err)
	}
	sessionID, _ := attachTarget["sessionId"].(string)
	if sessionID == "" {
		return nil, errors.New("CDP 未返回页面 sessionId")
	}
	for _, command := range []struct {
		method string
		params any
	}{
		{"Page.enable", nil},
		{"Runtime.enable", nil},
		{"Network.enable", nil},
		{"Network.setCacheDisabled", map[string]any{"cacheDisabled": true}},
		// 参考实现显式覆盖了视口尺寸。
		// reCAPTCHA 会把视口尺寸算进环境指纹，
		// 不覆盖的话默认窗口尺寸本身就是可疑特征。
		{"Emulation.setDeviceMetricsOverride", map[string]any{
			"width": 1920, "height": 1080, "deviceScaleFactor": 1, "mobile": false,
		}},
	} {
		if _, err := cdp.call(ctx, command.method, command.params, sessionID); err != nil {
			return nil, fmt.Errorf("启用 %s 失败: %w", command.method, err)
		}
	}

	// 先读一下浏览器真实的 UA，再决定要不要覆盖。
	//
	// 覆盖 UA 是个坑：Chrome 一旦发现 UA 被改写但没给配套的 userAgentMetadata，
	// 就不再发 sec-ch-ua / sec-ch-ua-platform 这些 Client-Hints。
	// 真实 Chrome 每个请求都带这些头，不带就是明显破绽。
	// 所以 Windows 上干脆不覆盖，用真 UA + 真 Client-Hints；
	// 只有 Linux（默认 X11 UA）才覆盖，而且必须同时给 metadata。
	realUA := ""
if uaResp, uerr := cdp.call(ctx, "Runtime.evaluate", map[string]any{
		"expression":    "navigator.userAgent",
		"returnByValue": true,
	}, sessionID); uerr == nil {
		if v := extractCDPValue(uaResp); v != nil {
			realUA = strings.TrimSpace(fmt.Sprint(v))
		}
	}
	overrideUA := ""
	if envUA := strings.TrimSpace(os.Getenv("MINIMAX_CHROME_UA")); envUA != "" {
		overrideUA = envUA
} else if runtime.GOOS != "windows" {
		// Linux 上的默认 UA 是 "Mozilla/5.0 (X11; Linux x86_64)"，
		// 真实用户几乎不会出现 X11 UA，而 reCAPTCHA / Akamai 都在盯着它。
		overrideUA = chromeUserAgent(c.ChromePath)
	}
	if overrideUA != "" {
		version := chromeFullVersionFromUA(realUA)
		if version == "" {
			version = chromeFullVersionFromUA(overrideUA)
		}
		if _, err := cdp.call(ctx, "Emulation.setUserAgentOverride", map[string]any{
			"userAgent":        overrideUA,
			"acceptLanguage":   "en-US,en;q=0.9",
			"platform":         "Win32",
			"userAgentMetadata": userAgentMetadataFor(version),
		}, sessionID); err != nil {
			return nil, fmt.Errorf("覆盖 User-Agent 失败: %w", err)
		}
	}

	// 时区要和配置里的 timezoneId 对齐，
	// 否则「时区是美西、面板配置是 Asia/Shanghai」这种矛盾本身就是异常信号。
	tz := strings.TrimSpace(c.TimezoneID)
	if tz == "" {
		tz = timezoneID()
	}
	if _, err := cdp.call(ctx, "Emulation.setTimezoneOverride", map[string]any{
		"timezoneId": tz,
	}, sessionID); err != nil {
		return nil, fmt.Errorf("设置时区失败: %w", err)
	}

	// 必须在页面脚本执行前挂钩 postMessage：
	// 登录页会把自己的 Init 配置（屏幕尺寸 sh/sw、像素比 dpm 等）
	// 发出来，那是站点采信的那一组环境参数，
	// 协议侧的 query 参数要和它一模一样。
	if _, err := cdp.call(ctx, "Page.addScriptToEvaluateOnNewDocument", map[string]any{
		"source": postMessageHookJS,
	}, sessionID); err != nil {
		return nil, fmt.Errorf("注入 postMessage 钩子失败: %w", err)
	}
	if _, err := cdp.call(ctx, "Page.navigate", map[string]any{
		"url": prewarmURL,
	}, sessionID); err != nil {
		return nil, fmt.Errorf("打开 reCAPTCHA 预热页失败: %w", err)
	}

	ready := false
	injected := false
	injectExpr := fmt.Sprintf(`(function () {
		if (window.grecaptcha && window.grecaptcha.enterprise) return true;
		if (document.querySelector('script[data-mmx-captcha="1"]')) return true;
		var s = document.createElement("script");
		s.src = "https://www.google.com/recaptcha/enterprise.js?render=%s";
		s.async = true;
		s.dataset.mmxCaptcha = "1";
		(document.head || document.documentElement).appendChild(s);
		return true;
	})()`, url.QueryEscape(c.SiteKey))
	var lastState any
	for i := 0; i < 240; i++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		val, err := cdp.call(ctx, "Runtime.evaluate", map[string]any{
			"expression":    `({href: location.href, ready: document.readyState, grecaptcha: Boolean(window.grecaptcha && window.grecaptcha.enterprise)})`,
			"returnByValue": true,
			"awaitPromise":  false,
			"userGesture":   true,
		}, sessionID)
		if err != nil {
			// If the socket times out while waiting, reconnect the browser session.
			_ = conn.Close()
			reconn, _, derr := websocket.DefaultDialer.DialContext(ctx, browserWS, nil)
			if derr != nil {
				return nil, fmt.Errorf("CDP 连接断开且重连失败: %w", derr)
			}
			conn = reconn
			cdp = &cdpSession{conn: reconn}
			lastState = map[string]any{"error": err.Error()}
			time.Sleep(500 * time.Millisecond)
			continue
		}
		lastState = extractCDPValue(val)
		if m, ok := lastState.(map[string]any); ok {
			gr, _ := m["grecaptcha"].(bool)
			rs, _ := m["ready"].(string)
			if !gr && !injected && rs != "" && rs != "loading" {
				if _, ierr := cdp.call(ctx, "Runtime.evaluate", map[string]any{
					"expression":    injectExpr,
					"returnByValue": true,
				}, sessionID); ierr == nil {
					injected = true
				}
			}
			if gr && strings.Contains(fmt.Sprint(m["href"]), "account.minimax.io") {
				ready = true
				break
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
	if !ready {
		return nil, fmt.Errorf("reCAPTCHA Enterprise did not become ready (state=%v)", lastState)
	}
	// Give Akamai sensor a short window to mint _abck/bm_sz before we execute captcha.
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(2 * time.Second):
	}

	jsExec := fmt.Sprintf(`(async () => {
		await Promise.race([
			new Promise((resolve) => window.grecaptcha.enterprise.ready(resolve)),
			new Promise((resolve) => setTimeout(resolve, 30000))
		]);
		const token = await window.grecaptcha.enterprise.execute(%q, { action: "send_code" });
		return {
			ticket: token || "",
			uuid: localStorage.getItem("mmx_account_UNIQUE_USER_ID") || "",
			deviceId: localStorage.getItem("mmx_account_USER_HARD_WARE_INFO") || ""
		};
	})()`, c.SiteKey)
	// execute 可能要跑很久（挑战重试 / 网络慢），给它单独的更长超时。
	execCtx, execCancel := context.WithTimeout(ctx, 150*time.Second)
	defer execCancel()
	execResp, execErr := cdp.call(execCtx, "Runtime.evaluate", map[string]any{
		"expression":    jsExec,
		"returnByValue": true,
		"awaitPromise":  true,
		"userGesture":   true,
	}, sessionID)
	if execErr != nil {
		_ = conn.Close()
		reconn, _, derr := websocket.DefaultDialer.DialContext(ctx, browserWS, nil)
		if derr != nil {
			return nil, fmt.Errorf("CDP 连接断开且重连失败: %w", derr)
		}
		conn = reconn
		cdp = &cdpSession{conn: reconn}
		return nil, fmt.Errorf("执行 grecaptcha.enterprise.execute 失败: %w", execErr)
	}
	execVal := extractCDPValue(execResp)
	execMap, _ := execVal.(map[string]any)
	ticket, _ := execMap["ticket"].(string)
	if strings.TrimSpace(ticket) == "" {
		return nil, errors.New("reCAPTCHA Enterprise returned no ticket")
	}

	cookieResp, err := cdp.call(ctx, "Network.getCookies", map[string]any{
		"urls": []string{minimaxOrigin + "/"},
	}, sessionID)
	if err != nil {
		return nil, fmt.Errorf("读取 CDP Cookies 失败: %w", err)
	}
	cookies := map[string]string{}
	if rawList, ok := cookieResp["cookies"].([]any); ok {
		for _, item := range rawList {
			if cm, ok := item.(map[string]any); ok {
				name, _ := cm["name"].(string)
				val, _ := cm["value"].(string)
				if name != "" {
					cookies[name] = val
				}
			}
		}
	}
	if cookies["_abck"] == "" {
		if allResp, aerr := cdp.call(ctx, "Network.getAllCookies", nil, sessionID); aerr == nil {
			if rawList, ok := allResp["cookies"].([]any); ok {
				for _, item := range rawList {
					if cm, ok := item.(map[string]any); ok {
						name, _ := cm["name"].(string)
						val, _ := cm["value"].(string)
						domain, _ := cm["domain"].(string)
						if name != "" && strings.Contains(domain, "minimax.io") {
							cookies[name] = val
						}
					}
				}
			}
		}
	}

	uuid, _ := execMap["uuid"].(string)
	deviceID, _ := execMap["deviceId"].(string)

	// ---- 采集出票浏览器的真实指纹 ----
	//
	// 这一步是"纯协议"能过的关键：
	// reCAPTCHA 出的票里带着这个浏览器的指纹信息，
	// 协议请求必须带着同一套指纹（UA / Client-Hints / sec-fetch / 屏幕 / 硬件 / 时区），
	// 服务端才会认为"票据和请求来自同一台机器"。
	fp := BrowserFingerprint{}
	if fpResp, ferr := cdp.call(ctx, "Runtime.evaluate", map[string]any{
		"expression":    fingerprintJS,
		"returnByValue": true,
		"awaitPromise":  false,
		"userGesture":   true,
	}, sessionID); ferr == nil {
		if v := extractCDPValue(fpResp); v != nil {
			if s, ok := v.(string); ok {
				fp = parseFingerprintJS(s)
			}
		}
	}
	// 真实请求头：优先取页面自己发 MiniMax API 请求时用的那套。
	hdrs, referer, sampleURL := browserHeadersFromEvents(cdp.snapshotEvents())
	if len(hdrs) > 0 {
		fp.Headers = hdrs
		if referer != "" {
			fp.Referer = referer
		}
	}
	if sampleURL != "" {
		fp.SampleURL = sampleURL
		fp.SampleQuery, fp.SampleUUID = parseSampleQuery(sampleURL)
	}
	// 兜底：页面没有发过同源 XHR 时，至少把 UA / 语言补齐。
	if fp.Headers == nil {
		fp.Headers = map[string]string{}
	}
	if fp.UserAgent != "" {
		fp.Headers["user-agent"] = fp.UserAgent
	}
	if fp.AcceptLanguage != "" {
		fp.Headers["accept-language"] = fp.AcceptLanguage
	}
	if _, ok := fp.Headers["sec-fetch-dest"]; !ok {
		// 我们发的是同源 XHR，按 Chrome 的规则填。
		fp.Headers["sec-fetch-dest"] = "empty"
		fp.Headers["sec-fetch-mode"] = "cors"
		fp.Headers["sec-fetch-site"] = "same-origin"
	}

	// 取一下浏览器侧的出口 IP，用来和发码请求的出口 IP 对比。
	exitIP := ""
	if ipResp, ierr := cdp.call(ctx, "Runtime.evaluate", map[string]any{
		"expression": `(async () => {
			try {
				const r = await fetch('https://api.ipify.org?format=json', {cache: 'no-store'});
				const j = await r.json();
				return j.ip || '';
			} catch (e) { return ''; }
		})()`,
		"returnByValue": true,
		"awaitPromise":  true,
	}, sessionID); ierr == nil {
		if v := extractCDPValue(ipResp); v != nil {
			exitIP = strings.TrimSpace(fmt.Sprint(v))
		}
	}
	return &TicketResult{
		Ticket:     ticket,
		Cookies:    cookies,
		UUID:       uuid,
		DeviceID:   deviceID,
		ExitIP:     exitIP,
		Fingerprint: fp,
	}, nil
}

type cdpSession struct {
	conn *websocket.Conn
	mu   sync.Mutex
	seq  int
	// events 收集 CDP 推送的事件（Network.requestWillBeSent 等）。
	// 取票结束后要从这里把浏览器真实请求头抠出来，复用到协议请求上。
	evMu   sync.Mutex
	events []cdpEvent
}

// cdpEvent 是一条 CDP 推送事件。
type cdpEvent struct {
	Method string
	Params map[string]any
}

type cdpSessionContext struct {
	session *cdpSession
	id      string
}

// appendEvent 记录一条事件（带上限，避免长时间 execute 撑爆内存）。
func (s *cdpSession) appendEvent(method string, params map[string]any) {
	s.evMu.Lock()
	defer s.evMu.Unlock()
	const maxEvents = 4000
	if len(s.events) >= maxEvents {
		s.events = s.events[len(s.events)-maxEvents/2:]
	}
	s.events = append(s.events, cdpEvent{Method: method, Params: params})
}

// snapshotEvents 返回已收集的事件副本。
func (s *cdpSession) snapshotEvents() []cdpEvent {
	s.evMu.Lock()
	defer s.evMu.Unlock()
	out := make([]cdpEvent, len(s.events))
	copy(out, s.events)
	return out
}

func (s *cdpSession) call(ctx context.Context, method string, params any, sessionID ...string) (map[string]any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	id := s.seq
	req := map[string]any{
		"id":     id,
		"method": method,
	}
	if params != nil {
		req["params"] = params
	}
	if len(sessionID) > 0 && strings.TrimSpace(sessionID[0]) != "" {
		req["sessionId"] = sessionID[0]
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = s.conn.SetWriteDeadline(dl)
		_ = s.conn.SetReadDeadline(dl)
	} else {
		// reCAPTCHA Enterprise 的 execute 在网络慢 / 挑战重试时
		// 可能跑到 60 秒以上（参考实现用 90 秒）。
		// 45 秒会直接判超时，然后整轮取票失败。
		timeout := 90 * time.Second
		if v := strings.TrimSpace(os.Getenv("MINIMAX_CDP_TIMEOUT_MS")); v != "" {
			if ms, err := strconv.Atoi(v); err == nil && ms >= 5000 && ms <= 300000 {
				timeout = time.Duration(ms) * time.Millisecond
			}
		}
		_ = s.conn.SetWriteDeadline(time.Now().Add(timeout))
		_ = s.conn.SetReadDeadline(time.Now().Add(timeout))
	}
	if err := s.conn.WriteJSON(req); err != nil {
		return nil, err
	}
	for {
		_, data, err := s.conn.ReadMessage()
		if err != nil {
			return nil, err
		}
		var msg struct {
			ID     int            `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
			Result map[string]any `json:"result"`
			Error  *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(data, &msg) != nil {
			continue
		}
		// ID 为空 = 服务端推送的事件，不是我们发出去的命令的回包。
		if msg.ID == 0 && msg.Method != "" {
			s.appendEvent(msg.Method, msg.Params)
			continue
		}
		if msg.ID != id {
			continue
		}
		if msg.Error != nil {
			return nil, errors.New(msg.Error.Message)
		}
		return msg.Result, nil
	}
}

func (s *cdpSession) eval(ctx context.Context, expr string, awaitPromise bool) (any, error) {
	res, err := s.call(ctx, "Runtime.evaluate", map[string]any{
		"expression":    expr,
		"returnByValue": true,
		"awaitPromise":  awaitPromise,
		"userGesture":   true,
	})
	if err != nil {
		return nil, err
	}
	if ex, ok := res["exceptionDetails"].(map[string]any); ok {
		return nil, fmt.Errorf("JS 异常: %v", ex)
	}
	r, _ := res["result"].(map[string]any)
	return r["value"], nil
}

func extractCDPValue(resp map[string]any) any {
	if resp == nil {
		return nil
	}
	if result, ok := resp["result"].(map[string]any); ok {
		return result["value"]
	}
	return nil
}
