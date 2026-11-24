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
	"sort"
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
	tStart := time.Now()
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
	// 排障用：关掉站点隔离，让 reCAPTCHA 的 anchor iframe 不再是独立进程（OOPIF）。
	// 这样 iframe 内部发出的 /clr 请求会落在同一个 CDP 会话里，
	// 我们才能抓到它的 protobuf 请求体，和纯协议（VM）版本做逐字段对比。
	if strings.TrimSpace(os.Getenv("MINIMAX_CHROME_NO_ISOLATION")) != "" {
		for i, a := range args {
			if a == "--disable-features=Translate" {
				args[i] = "--disable-features=Translate,IsolateOrigins,site-per-process"
			}
		}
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
		// Client-Hints 的版本号必须和 UA 里的版本一致，
		// 否则会出现「UA 说 131、sec-ch-ua 说 157」这种自相矛盾。
		version := chromeFullVersionFromUA(overrideUA)
		if version == "" {
			version = chromeFullVersionFromUA(realUA)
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
	// BotGuard 采集追踪（排障用）：
	// 在页面和所有 iframe 脚本执行前挂钩 navigator / screen / canvas /
	// WebGL / AudioContext 的 getter，把「引擎到底读了哪些属性、
	// 读到的值是什么」记录到 window.__bgTrace。
	// 用来定位纯协议（VM）版本和真实浏览器之间的指纹差异。
	if traceJS := strings.TrimSpace(os.Getenv("MINIMAX_BG_TRACE_JS")); traceJS != "" {
		if raw, rerr := os.ReadFile(traceJS); rerr == nil {
			if _, err := cdp.call(ctx, "Page.addScriptToEvaluateOnNewDocument", map[string]any{
				"source": string(raw),
			}, sessionID); err != nil {
				fmt.Printf("[trace] 注入追踪器失败: %v\n", err)
			} else {
				fmt.Printf("[trace] 已注入追踪器: %s\n", traceJS)
			}
		} else {
			fmt.Printf("[trace] 读不到追踪器文件 %s: %v\n", traceJS, rerr)
		}
	}
	if _, err := cdp.call(ctx, "Page.navigate", map[string]any{
		"url": prewarmURL,
	}, sessionID); err != nil {
		return nil, fmt.Errorf("打开 reCAPTCHA 预热页失败: %w", err)
	}
	tNav := time.Now()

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
	injectedAt := time.Time{}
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
			href := fmt.Sprint(m["href"])
			// 出口 IP 被墙 / 站点不可达时，Chrome 会落到 chrome-error://。
			// 以前这里会一直空转到 120 秒超时，一个坏出口白白浪费两分钟。
			// 现在立刻失败，交给上层换出口重试。
			if strings.HasPrefix(href, "chrome-error://") {
				return nil, fmt.Errorf("页面加载失败（出口 IP 不可达/被墙）")
			}
			if !gr && !injected && rs != "" && rs != "loading" {
				if _, ierr := cdp.call(ctx, "Runtime.evaluate", map[string]any{
					"expression":    injectExpr,
					"returnByValue": true,
				}, sessionID); ierr == nil {
					injected = true
					injectedAt = time.Now()
				}
			}
			if gr && strings.Contains(fmt.Sprint(m["href"]), "account.minimax.io") {
				ready = true
				break
			}
			// 已经注入 enterprise.js 很久了还是没出现 grecaptcha，
			// 说明 Google 的脚本根本拉不下来（出口被限），再等也没意义。
			if injected && !injectedAt.IsZero() && time.Since(injectedAt) > 35*time.Second {
				return nil, fmt.Errorf("enterprise.js 未加载成功（出口 IP 可能被 Google 限流）")
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
	if !ready {
		return nil, fmt.Errorf("reCAPTCHA Enterprise did not become ready (state=%v)", lastState)
	}
	tReady := time.Now()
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
	tExec := time.Now()
	if strings.TrimSpace(os.Getenv("MINIMAX_DEBUG_NET")) != "" {
		fmt.Printf("[timing] chrome启动+连接=%v 导航返回=%v 等grecaptcha=%v execute=%v\n",
			tNav.Sub(tStart), tNav.Sub(tStart), tReady.Sub(tNav), tExec.Sub(tReady))
	}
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

	// BotGuard 采集清单导出（排障用）。
	// window.__bgTrace 只在主页面 realm 里，anchor iframe 是独立 realm，
	// 所以两份都要取（iframe 的通过 frames 遍历）。
	if strings.TrimSpace(os.Getenv("MINIMAX_BG_TRACE_JS")) != "" {
		if tr, terr := cdp.call(ctx, "Runtime.evaluate", map[string]any{
			"expression": `(function(){
				var all = [];
				try { all = all.concat(window.__bgTrace || []); } catch(e) {}
				try {
					var fr = window.frames;
					for (var i = 0; i < fr.length; i++) {
						try {
							var t = fr[i].__bgTrace || [];
							all.push('--- frame[' + i + '] ' + (fr[i].location && fr[i].location.href || '').slice(0,90) + ' ---');
							all = all.concat(t);
						} catch(e) {}
					}
				} catch(e) {}
				// 音频波形单独导出（太长，不能塞进 __bgTrace 的字符串截断里）。
				try { all.push('__bgAudio=' + JSON.stringify(window.__bgAudio || [])); } catch(e) {}
				try { all.push('__bgAudioFull=' + JSON.stringify(window.__bgAudioFull || {})); } catch(e) {}
				try {
					var fr2 = window.frames;
					for (var j = 0; j < fr2.length; j++) {
						try {
							var af = fr2[j].__bgAudioFull;
							if (af && Object.keys(af).length) {
								all.push('__bgAudioFrame' + j + '=' + JSON.stringify(af));
							}
						} catch(e) {}
					}
				} catch(e) {}
				return JSON.stringify(all);
			})()`,
			"returnByValue": true,
		}, sessionID); terr == nil {
			if raw, ok := tr["result"].(map[string]any); ok {
				if v, ok := raw["value"].(string); ok && v != "" {
					var lines []string
					if json.Unmarshal([]byte(v), &lines) == nil {
						outPath := strings.TrimSpace(os.Getenv("MINIMAX_BG_TRACE_OUT"))
						if outPath == "" {
							outPath = filepath.Join(c.ProfileRoot, "bg-trace.json")
						}
						if raw2, merr := json.MarshalIndent(lines, "", " "); merr == nil {
							_ = os.WriteFile(outPath, raw2, 0o644)
							fmt.Printf("[trace] 已导出 %d 条采集记录 -> %s\n", len(lines), outPath)
						}
					}
				}
			}
		} else {
			fmt.Printf("[trace] 读取 __bgTrace 失败: %v\n", terr)
		}
	}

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
	// 排障用：把浏览器实际请求过的 Google 端点打出来，
	// 用来和纯协议版本对齐（/clr 还是 /enterprise/clr、字段顺序等）。
	if strings.TrimSpace(os.Getenv("MINIMAX_DEBUG_NET")) != "" {
		for _, ev := range cdp.snapshotEvents() {
			if ev.Method != "Network.requestWillBeSent" {
				continue
			}
			req, _ := ev.Params["request"].(map[string]any)
			if req == nil {
				continue
			}
			u, _ := req["url"].(string)
			method, _ := req["method"].(string)
			typ, _ := ev.Params["type"].(string)
			if u == "" {
				continue
			}
			// ★ /clr 是哪个 realm 发的？（页面 vs anchor iframe vs worker）
			//   initiator 里带 type=script / frameId，能定位发出方。
			//   真实浏览器的 /clr f3(release) = worker 的引擎版本（DqDoLJq），
			//   说明 /clr 实际是 worker realm 发的。
			if strings.Contains(u, "/clr") {
				// 打印 /clr 的完整请求头（纯协议版要逐字节复刻）
				if hs, ok := req["headers"].(map[string]any); ok {
					keys := make([]string, 0, len(hs))
					for k := range hs {
						keys = append(keys, k)
					}
					sort.Strings(keys)
					for _, k := range keys {
						fmt.Printf("[clr-hdr] %s: %v\n", k, hs[k])
					}
				}
				if ini, ok := ev.Params["initiator"].(map[string]any); ok {
					it, _ := ini["type"].(string)
					iu, _ := ini["url"].(string)
					stack := ""
					if st, ok := ini["stack"].(map[string]any); ok {
						if cfl, ok := st["callFrames"].([]any); ok && len(cfl) > 0 {
							if cf0, ok := cfl[0].(map[string]any); ok {
								cfu, _ := cf0["url"].(string)
								cfn, _ := cf0["functionName"].(string)
								stack = cfu + "::" + cfn
							}
						}
					}
					fmt.Printf("[clr-origin] type=%s initiatorUrl=%s stack=%s frameId=%v\n", it, iu, stack, ev.Params["frameId"])
				}
			}
			if strings.Contains(u, "google.com") || strings.Contains(u, "gstatic.com") {
				fmt.Printf("[net] %s %s (%s)\n", method, u, typ)
			}
			// 把 reCAPTCHA 真正出票那次请求（/clr 或 /reload）的请求体落盘，
		// 用来和纯协议版本逐字节对比。
		// ★ /anchor 也要放行：anchor iframe 才是 BotGuard 真正干活的 realm，
		//   探针要进那个 target 里取 window.botguard / recaptcha-token。
		if !strings.Contains(u, "/clr") && !strings.Contains(u, "/reload") && !strings.Contains(u, "/anchor") {
				continue
			}
			reqID, _ := ev.Params["requestId"].(string)
			body := ""
			// ★ 必须用 Network.getRequestPostData 取完整 body：
			//   requestWillBeSent 里的 postData 会被 Chrome 截断
			//   （真实浏览器的 /clr body 有 247KB+，事件里只剩 2KB），
			//   而 BotGuard 的富化载荷就在这 247KB 里，必须完整落盘才能对比。
			if reqID != "" {
				if gp, gerr := cdp.call(ctx, "Network.getRequestPostData", map[string]any{"requestId": reqID}, sessionID); gerr == nil {
					if b, ok := gp["postData"].(string); ok && b != "" {
						body = b
					}
				}
			}
			if body == "" {
				if pd, ok := req["postData"].(string); ok {
					body = pd
				}
			}
			dumpDir := strings.TrimSpace(os.Getenv("MINIMAX_FP_DUMP"))
			if dumpDir == "" {
				dumpDir = filepath.Join(c.ProfileRoot, "ticket-dump")
			}
			if err := os.MkdirAll(dumpDir, 0o755); err == nil {
				fname := fmt.Sprintf("clr-body-%d.bin", time.Now().UnixNano())
				_ = os.WriteFile(filepath.Join(dumpDir, fname), []byte(body), 0o644)
				fmt.Printf("[net] %s %s body=%dB -> %s\n", method, u, len(body), fname)
			}
			// 同时把 anchor iframe 页面里的隐藏域 recaptcha-token 落盘，
			// 用来核对「/clr 的 f2 是不是就是隐藏域里的那个值」。
			// 注意：token 在 anchor iframe（独立 target）里，
			// 必须用 Target.getTargets 找到它自己的 sessionId 才能取到。
			if strings.Contains(u, "/anchor") {
				func() {
					dd := strings.TrimSpace(os.Getenv("MINIMAX_FP_DUMP"))
					if dd == "" {
						dd = filepath.Join(c.ProfileRoot, "ticket-dump")
					}
					tg, terr := cdp.call(ctx, "Target.getTargets", map[string]any{})
					if terr != nil {
						fmt.Printf("[anchor-probe] getTargets 失败: %v\n", terr)
						return
					}
					list, _ := tg["targetInfos"].([]any)
				// ★ 列出所有 target（含 worker），并逐个找 recaptcha-token 隐藏域。
				//   真实浏览器每次 anchor 请求会返回两个不同长度的 token
				//   （实测 1934B 和 1913B）—— 分别属于 anchor iframe 和 worker realm。
				//   纯协议版必须复现这两个 realm 的分工。
				for _, it0 := range list {
					im0, _ := it0.(map[string]any)
					tu0, _ := im0["url"].(string)
					tt0, _ := im0["type"].(string)
					ts0, _ := im0["targetId"].(string)
					if tt0 == "worker" || tt0 == "shared_worker" || tt0 == "service_worker" || tt0 == "iframe" {
						fmt.Printf("[target2] type=%s id=%s url=%s\n", tt0, ts0, tu0[:min(150, len(tu0))])
					}
					if tu0 == "" || tu0 == "about:blank" {
						continue
					}
					fmt.Printf("[target] type=%s id=%s url=%s\n", tt0, ts0, tu0[:min(120, len(tu0))])
				}
					for _, it := range list {
						im, _ := it.(map[string]any)
						tu, _ := im["url"].(string)
						ts, _ := im["targetId"].(string)
					// ★ worker target：真实浏览器的 /clr 就是 worker realm 发的，
					//   而且 worker 里会跑 BotGuard 的信号采集（含真实浏览器有、
					//   jsdom VM 缺的那条 id=20）。
					//   这里 attach 进去把 worker 的关键状态导出来做对照。
					ity, _ := im["type"].(string)
					if ity == "worker" || ity == "shared_worker" {
						att, aerr := cdp.call(ctx, "Target.attachToTarget", map[string]any{"targetId": ts, "flatten": true}, sessionID)
						if aerr == nil {
							asid, _ := att["sessionId"].(string)
							// 先在 worker realm 里 hook 信号上报入口，
							// 这样才能看到真实浏览器采集了哪些 id、每次的调用栈。
							hookJS := `(function(){
  if (globalThis.__mmW1Hooked) return 'already';
  globalThis.__mmW1Hooked = true;
  globalThis.__mmW1 = [];
  // 引擎把 J4 挂在闭包里，但会通过 self/globalThis 暴露一部分。
  // 直接扫 self 上所有属性，找带 w1 的对象并 hook。
  function hookObj(o, path){
    if (!o || (typeof o!=='object' && typeof o!=='function')) return;
    try{
      if (typeof o.w1 === 'function' && !o.__mmHooked){
        var orig = o.w1;
        o.__mmHooked = true;
        o.w1 = function(p,R){
          try{ globalThis.__mmW1.push({id:R, t:Math.round((performance.now?performance.now():0)*100)/100, stack:(new Error()).stack.split('\n').slice(1,6).join(' | ').slice(0,500)}); }catch(e){}
          return orig.apply(this, arguments);
        };
      }
    }catch(e){}
  }
  hookObj(globalThis, 'self');
  try{ hookObj(globalThis.botguard, 'botguard'); }catch(e){}
  var iv = setInterval(function(){
    try{
      var keys = Object.getOwnPropertyNames(globalThis);
      for (var i=0;i<keys.length;i++){ try{ hookObj(globalThis[keys[i]], keys[i]); }catch(e){} }
    }catch(e){}
  }, 10);
  setTimeout(function(){ clearInterval(iv); }, 25000);
  return 'hooked';
})()`
							if _, herr := cdp.call(ctx, "Runtime.evaluate", map[string]any{"expression": hookJS}, asid); herr != nil {
								fmt.Printf("[worker-probe] hook 失败: %v\n", herr)
							}
							r2, e2 := cdp.call(ctx, "Runtime.evaluate", map[string]any{
								"expression": `(function(){
  var out = {url: (typeof location!=='undefined'?location.href:'-'), keys: Object.getOwnPropertyNames(self).slice(0,80)};
  try { out.perf = (typeof performance!=='undefined'&&performance.now)?Math.round(performance.now()):-1; } catch(e){}
  try { out.nav = {ua: navigator.userAgent, lang: navigator.language, hc: navigator.hardwareConcurrency, dm: navigator.deviceMemory, plat: navigator.platform, webdriver: navigator.webdriver, plugins: navigator.plugins?navigator.plugins.length:-1, mime: navigator.mimeTypes?navigator.mimeTypes.length:-1}; } catch(e){}
  try { out.doc = (typeof document!=='undefined') ? {ready: document.readyState, hidden: document.hidden, vis: document.visibilityState} : 'NO-DOCUMENT'; } catch(e){ out.doc='ERR '+String(e); }
  try { out.mmW1 = (globalThis.__mmW1||[]).length; } catch(e){}
  try { out.bg = typeof globalThis.botguard; } catch(e){}
  try { out.perfLog = (globalThis.__mmPerfLog||[]).length; } catch(e){}
  return JSON.stringify(out);
})()`,
							}, asid)
							if e2 == nil {
								if rv, ok := r2["result"].(map[string]any); ok {
									if val, ok2 := rv["value"].(string); ok2 && val != "" {
										fmt.Printf("[worker-probe] %s %s\n", ts[:8], val[:min(1400, len(val))])
									}
								}
							} else {
								fmt.Printf("[worker-probe] eval 失败: %v\n", e2)
							}
						}
						continue
					}
						if !strings.Contains(tu, "/recaptcha/enterprise/anchor") {
							continue
						}
						att, aerr := cdp.call(ctx, "Target.attachToTarget", map[string]any{"targetId": ts, "flatten": true}, sessionID)
						if aerr != nil {
						fmt.Printf("[anchor-probe] attach 失败: %v\n", aerr)
							continue
						}
						asid, _ := att["sessionId"].(string)
						r2, e2 := cdp.call(ctx, "Runtime.evaluate", map[string]any{
							"expression": "(function(){var e=document.getElementById('recaptcha-token');return e&&e.value?e.value:'';})()",
						}, asid)
						if e2 != nil {
						fmt.Printf("[anchor-probe] 读 token 失败: %v\n", e2)
							continue
						}
						if v, ok := r2["result"].(map[string]any); ok {
							if val, ok2 := v["value"].(string); ok2 && val != "" {
								_ = os.MkdirAll(dd, 0o755)
								_ = os.WriteFile(filepath.Join(dd, fmt.Sprintf("anchor-token-%d.txt", time.Now().UnixNano())), []byte(val), 0o644)
						fmt.Printf("[net] anchor token len=%d saved\n", len(val))
					}
					// ★ anchor realm 探针（排障用）：
					//   BotGuard 的测量管线依赖 window.botguard，
					//   纯协议（jsdom）版本里它缺失 → 整条测量链断掉，
					//   /clr 的 f5 少一条 id=20 信号、时间轴也明显偏短。
					//   这里把真实浏览器 anchor iframe 里的关键状态导出来对照。
					if probeJS := strings.TrimSpace(os.Getenv("MINIMAX_ANCHOR_PROBE")); probeJS != "" {
						pr, perr := cdp.call(ctx, "Runtime.evaluate", map[string]any{
							"expression": probeJS,
						}, asid)
						if perr != nil {
							fmt.Printf("[anchor-probe] 失败: %v\n", perr)
						} else {
							_ = os.MkdirAll(dd, 0o755)
							out := ""
							if rv, ok := pr["result"].(map[string]any); ok {
								out, _ = rv["value"].(string)
							}
							_ = os.WriteFile(filepath.Join(dd, fmt.Sprintf("anchor-probe-%d.txt", time.Now().UnixNano())), []byte(out), 0o644)
							fmt.Printf("[anchor-probe] saved %dB\n", len(out))
						}
					}
				}
					}
				}()
			}
		}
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
	res := &TicketResult{
		Ticket:     ticket,
		Cookies:    cookies,
		UUID:       uuid,
		DeviceID:   deviceID,
		ExitIP:     exitIP,
		Fingerprint: fp,
	}
	// 排障用：把这次出票的「票据 + 完整 cookie 罐 + 请求头 + 指纹」落盘，
	// 方便和纯协议（VM 出票）版本做对照实验：
	//   到底是票不行，还是会话（cookie / 请求头）不行。
	if dir := strings.TrimSpace(os.Getenv("MINIMAX_FP_DUMP")); dir != "" {
		if err := os.MkdirAll(dir, 0o755); err == nil {
			name := fmt.Sprintf("ticket-%d-%d.json", time.Now().UnixNano(), port)
			if raw, merr := json.MarshalIndent(res, "", "  "); merr == nil {
				_ = os.WriteFile(filepath.Join(dir, name), raw, 0o644)
			}
		}
	}
	return res, nil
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
