package main

import (
	"encoding/json"
	"net/url"
	"strconv"
	"strings"
)

// BrowserFingerprint 描述"出票的那个真实 Chrome"的环境。
//
// 为什么必须有它：
//  reCAPTCHA / Akamai 都会把浏览器指纹编进出票载荷（BotGuard payload）。
//  协议侧再发请求时，如果 UA、Client-Hints、sec-fetch-*、屏幕尺寸、
//  时区、硬件核数跟出票浏览器对不上，服务端一比对就是"机器人"。
//  所以这里把出票浏览器的真实特征整体搬到协议请求上，
//  让两边看起来就是同一个浏览器、同一台机器、同一根出口。
type BrowserFingerprint struct {
	UserAgent      string   `json:"userAgent,omitempty"`
	AcceptLanguage string   `json:"acceptLanguage,omitempty"`
	Languages      []string `json:"languages,omitempty"`
	Platform       string   `json:"platform,omitempty"`
	UADataPlatform string   `json:"uaDataPlatform,omitempty"`
	UAMobile       bool     `json:"uaMobile,omitempty"`
	ScreenWidth    int      `json:"screenWidth,omitempty"`
	ScreenHeight   int      `json:"screenHeight,omitempty"`
	AvailWidth     int      `json:"availWidth,omitempty"`
	AvailHeight    int      `json:"availHeight,omitempty"`
	ColorDepth     int      `json:"colorDepth,omitempty"`
	PixelDepth     int      `json:"pixelDepth,omitempty"`
	DeviceRatio    float64  `json:"devicePixelRatio,omitempty"`
	InnerWidth     int      `json:"innerWidth,omitempty"`
	InnerHeight    int      `json:"innerHeight,omitempty"`
	CPUCores       int      `json:"hardwareConcurrency,omitempty"`
	DeviceMemory   float64  `json:"deviceMemory,omitempty"`
	MaxTouchPoints int      `json:"maxTouchPoints,omitempty"`
	Timezone       string   `json:"timezone,omitempty"`
	// TimezoneOffset 是 JS getTimezoneOffset() 的语义（Asia/Shanghai = -480）。
	TimezoneOffset int    `json:"timezoneOffset,omitempty"`
	WebGLRenderer  string `json:"webglRenderer,omitempty"`
	WebGLVendor    string `json:"webglVendor,omitempty"`
	// SiteSH / SiteSW 是 MiniMax 登录页自己发出来的 Init 配置里的屏幕尺寸，
	// 也就是站点采信的那一组值，比我们自己猜 screen.* 更可信。
	SiteSH       float64 `json:"siteSh,omitempty"`
	SiteSW       float64 `json:"siteSw,omitempty"`
	SiteDPM      float64 `json:"siteDpm,omitempty"`
	SiteDPCC     string  `json:"siteDpcc,omitempty"`
	SiteDPRC     string  `json:"siteDprc,omitempty"`
	SiteVersion  string  `json:"siteVersion,omitempty"`
	SiteIntegrat string  `json:"siteIntegration,omitempty"`
	// Referer 是浏览器真实发请求时带的 Referer（unified-login 页 URL）。
	Referer string `json:"referer,omitempty"`
	// Headers 是从 CDP 网络事件里抓到的真实请求头（已过滤）。
	Headers map[string]string `json:"headers,omitempty"`
	// SampleURL / SampleQuery 是浏览器自己发往 MiniMax 接口的那条请求，
	// 里面带着站点真正在用的 device_platform / version_code / screen_* /
	// device_id / uuid 等参数——整套搬过来，协议请求就和浏览器完全同构。
	SampleURL   string            `json:"sampleUrl,omitempty"`
	SampleQuery map[string]string `json:"sampleQuery,omitempty"`
	// SampleUUID 是那条请求里带的 uuid。
	// 用同一个 uuid 去 register-device，服务端会返回同一个 device_id，
	// 于是"票据 / 设备 / 参数 / UA"全部来自同一台机器。
	SampleUUID string `json:"sampleUuid,omitempty"`
	// LocalStorage 里 mmx_account_* 的键（用于排查设备号是否一致）。
	StorageKeys map[string]string `json:"storageKeys,omitempty"`
}

// copyAllowedHeaders 决定哪些真实浏览器请求头可以搬进协议请求。
//
// 必须排除：
//   cookie             —— 会话 cookie 由我们自己维护
//   content-length/host —— 由 HTTP 库自己算
//   accept-encoding    —— Go 只解 gzip，浏览器那种 "gzip, br, zstd" 会解不开
//   content-type       —— 每个接口 body 结构不一样，要按接口自己设
//   origin/referer     —— 按目标接口自己设
//   connection         —— 由 HTTP 库维护
var copyAllowedHeaders = map[string]bool{
	"user-agent":                  true,
	"accept":                      true,
	"accept-language":             true,
	"sec-ch-ua":                   true,
	"sec-ch-ua-mobile":            true,
	"sec-ch-ua-platform":          true,
	"sec-ch-ua-arch":              true,
	"sec-ch-ua-bitness":           true,
	"sec-ch-ua-full-version":      true,
	"sec-ch-ua-full-version-list": true,
	"sec-ch-ua-model":             true,
	"sec-ch-ua-platform-version":  true,
	"sec-ch-ua-wow64":             true,
	"sec-fetch-dest":              true,
	"sec-fetch-mode":              true,
	"sec-fetch-site":              true,
	"sec-fetch-user":              true,
	"priority":                    true,
	"dnt":                         true,
}

// filterBrowserHeaders 把 CDP 抓到的原始头过滤成"可以安全复用"的子集。
func filterBrowserHeaders(raw map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range raw {
		lk := strings.ToLower(strings.TrimSpace(k))
		if lk == "" || v == "" {
			continue
		}
		if copyAllowedHeaders[lk] {
			out[lk] = v
		}
	}
	return out
}

// browserHeadersFromEvents 从 CDP 网络事件里挑一条最像"页面自己发 API 请求"
// 的记录，把它的请求头抠出来当模板。
//
// 优先 XHR/Fetch + POST + 命中 MiniMax 接口路径，
// 因为我们的协议请求本质上就是一次同源 XHR。
func browserHeadersFromEvents(events []cdpEvent) (map[string]string, string, string) {
	type reqInfo struct {
		url    string
		method string
		typ    string
		head   map[string]string
	}
	reqs := map[string]*reqInfo{}
	extra := map[string]map[string]string{}
	for _, ev := range events {
		switch ev.Method {
		case "Network.requestWillBeSent":
			p := ev.Params
			rid, _ := p["requestId"].(string)
			req, _ := p["request"].(map[string]any)
			if req == nil {
				continue
			}
			u, _ := req["url"].(string)
			method, _ := req["method"].(string)
			hdrs, _ := req["headers"].(map[string]any)
			typ, _ := p["type"].(string)
			ri := &reqInfo{url: u, method: method, typ: typ, head: map[string]string{}}
			for k, v := range hdrs {
				if s, ok := v.(string); ok {
					ri.head[k] = s
				}
			}
			reqs[rid] = ri
		case "Network.requestWillBeSentExtraInfo":
			rid, _ := ev.Params["requestId"].(string)
			h, _ := ev.Params["headers"].(map[string]any)
			m := map[string]string{}
			for k, v := range h {
				if s, ok := v.(string); ok {
					m[k] = s
				}
			}
			extra[rid] = m
		}
	}

	best := map[string]string{}
	bestURL := ""
	bestType := ""
	bestScore := -1
	for rid, ri := range reqs {
		if !strings.Contains(ri.url, "minimax.io") {
			continue
		}
		merged := map[string]string{}
		for k, v := range ri.head {
			merged[k] = v
		}
		// ExtraInfo 里才有完整的 Client-Hints / sec-fetch-*。
		for k, v := range extra[rid] {
			merged[k] = v
		}
		score := 0
		switch ri.typ {
		case "XHR", "Fetch":
			score += 10
		case "Document":
			// 只有登录页本身的文档请求才当候选，
			// 其它静态资源（Script/Stylesheet/Image）不算。
			if !strings.Contains(ri.url, "account.minimax.io") {
				continue
			}
			score += 4
		default:
			continue
		}
		if ri.method == "POST" {
			score += 4
		}
		if strings.Contains(ri.url, "/v1/api/") || strings.Contains(ri.url, "/oauth2/") {
			score += 6
		}
		if score > bestScore {
			bestScore = score
			best = merged
			bestURL = ri.url
			bestType = ri.typ
		}
	}
	if len(best) == 0 {
		return nil, "", ""
	}
	// 回退到的是"文档导航"的请求头（dest=document / accept=text/html）。
	// 我们协议侧发的是同源 XHR，必须把这两项改回 XHR 的形态，
	// 否则一眼就是"脚本发的请求"。
	if bestType == "Document" || bestType == "" {
		best["sec-fetch-dest"] = "empty"
		best["sec-fetch-mode"] = "cors"
		best["sec-fetch-site"] = "same-origin"
		best["accept"] = "application/json, text/plain, */*"
		delete(best, "upgrade-insecure-requests")
	}
	referer := best["Referer"]
	if referer == "" {
		referer = best["referer"]
	}
	return filterBrowserHeaders(best), referer, bestURL
}

// parseSampleQuery 从浏览器那条请求 URL 里解出 query 参数。
func parseSampleQuery(rawURL string) (map[string]string, string) {
	out := map[string]string{}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return out, ""
	}
	for k, v := range parsed.Query() {
		if len(v) > 0 {
			out[k] = v[0]
		}
	}
	return out, out["uuid"]
}

// fingerprintJS 在页面里采集真实浏览器的环境特征。
//
// 顺带把登录页自己 postMessage 出来的 Init 配置（sh/sw/dpm/dpcc/dprc）也捞出来：
// 那是站点采信的屏幕参数，比我们自己读 screen.* 更权威。
const fingerprintJS = `(function () {
  var out = {};
  try {
    var nav = navigator;
    out.userAgent = nav.userAgent || "";
    out.language = nav.language || "";
    out.languages = [];
    try { out.languages = Array.prototype.slice.call(nav.languages || []); } catch (e) {}
    out.platform = nav.platform || "";
    out.hardwareConcurrency = nav.hardwareConcurrency || 0;
    out.deviceMemory = nav.deviceMemory || 0;
    out.maxTouchPoints = nav.maxTouchPoints || 0;
    var ua = nav.userAgentData || {};
    out.uaPlatform = ua.platform || "";
    out.uaMobile = ua.mobile === true;
    out.screenWidth = screen.width || 0;
    out.screenHeight = screen.height || 0;
    out.availWidth = screen.availWidth || 0;
    out.availHeight = screen.availHeight || 0;
    out.colorDepth = screen.colorDepth || 0;
    out.pixelDepth = screen.pixelDepth || 0;
    out.devicePixelRatio = window.devicePixelRatio || 1;
    out.innerWidth = window.innerWidth || 0;
    out.innerHeight = window.innerHeight || 0;
    out.timezone = "";
    try { out.timezone = Intl.DateTimeFormat().resolvedOptions().timeZone || ""; } catch (e) {}
    out.timezoneOffset = new Date().getTimezoneOffset();
    out.webglRenderer = "";
    out.webglVendor = "";
    try {
      var c = document.createElement("canvas");
      var gl = c.getContext("webgl") || c.getContext("experimental-webgl");
      if (gl) {
        var dbg = gl.getExtension("WEBGL_debug_renderer_info");
        if (dbg) {
          out.webglRenderer = gl.getParameter(dbg.UNMASKED_RENDERER_WEBGL) || "";
          out.webglVendor = gl.getParameter(dbg.UNMASKED_VENDOR_WEBGL) || "";
        }
      }
    } catch (e) {}
    out.storageKeys = {};
    try {
      for (var i = 0; i < localStorage.length; i++) {
        var k = localStorage.key(i);
        if (k && k.indexOf("mmx_account_") === 0) {
          out.storageKeys[k] = (localStorage.getItem(k) || "").slice(0, 2048);
        }
      }
    } catch (e) {}
    out.init = null;
    try {
      var msgs = window.__mmMessages || [];
      for (var i = 0; i < msgs.length; i++) {
        var m = msgs[i];
        if (m && m.type === "Init" && m.config) {
          out.init = {
            sh: m.config.sh, sw: m.config.sw, dpm: m.config.dpm,
            dpcc: m.config.dpcc, dprc: m.config.dprc,
            v: m.config.v, integration: m.config.integration
          };
        }
      }
    } catch (e) {}
    return JSON.stringify(out);
  } catch (e) {
    return JSON.stringify({ error: String(e) });
  }
})()`

// postMessageHookJS 必须在页面任何脚本之前注入，
// 否则登录页的 Init / EventData 消息就抓不到了。
const postMessageHookJS = `(function () {
  try {
    window.__mmMessages = [];
    var orig = window.postMessage.bind(window);
    window.postMessage = function (msg, target, transfer) {
      try {
        if (msg && typeof msg === "object") {
          window.__mmMessages.push(JSON.parse(JSON.stringify(msg)));
        }
      } catch (e) {}
      return orig(msg, target, transfer);
    };
  } catch (e) {}
})();`

// parseFingerprintJS 把 fingerprintJS 的返回值解析成结构体。
func parseFingerprintJS(raw string) BrowserFingerprint {
	fp := BrowserFingerprint{}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return fp
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return fp
	}
	str := func(k string) string {
		v, _ := m[k].(string)
		return v
	}
	num := func(k string) float64 {
		v, _ := m[k].(float64)
		return v
	}
	fp.UserAgent = str("userAgent")
	fp.AcceptLanguage = str("language")
	if langs, ok := m["languages"].([]any); ok {
		for _, l := range langs {
			if s, ok := l.(string); ok && s != "" {
				fp.Languages = append(fp.Languages, s)
			}
		}
	}
	fp.Platform = str("platform")
	fp.UADataPlatform = str("uaPlatform")
	fp.UAMobile, _ = m["uaMobile"].(bool)
	fp.ScreenWidth = int(num("screenWidth"))
	fp.ScreenHeight = int(num("screenHeight"))
	fp.AvailWidth = int(num("availWidth"))
	fp.AvailHeight = int(num("availHeight"))
	fp.ColorDepth = int(num("colorDepth"))
	fp.PixelDepth = int(num("pixelDepth"))
	fp.DeviceRatio = num("devicePixelRatio")
	fp.InnerWidth = int(num("innerWidth"))
	fp.InnerHeight = int(num("innerHeight"))
	fp.CPUCores = int(num("hardwareConcurrency"))
	fp.DeviceMemory = num("deviceMemory")
	fp.MaxTouchPoints = int(num("maxTouchPoints"))
	fp.Timezone = str("timezone")
	fp.TimezoneOffset = int(num("timezoneOffset"))
	fp.WebGLRenderer = str("webglRenderer")
	fp.WebGLVendor = str("webglVendor")
	if sk, ok := m["storageKeys"].(map[string]any); ok {
		fp.StorageKeys = map[string]string{}
		for k, v := range sk {
			if s, ok := v.(string); ok {
				fp.StorageKeys[k] = s
			}
		}
	}
	if init, ok := m["init"].(map[string]any); ok {
		if v, ok := init["sh"].(float64); ok {
			fp.SiteSH = v
		}
		if v, ok := init["sw"].(float64); ok {
			fp.SiteSW = v
		}
		if v, ok := init["dpm"].(float64); ok {
			fp.SiteDPM = v
		}
		fp.SiteDPCC, _ = init["dpcc"].(string)
		fp.SiteDPRC, _ = init["dprc"].(string)
		fp.SiteVersion, _ = init["v"].(string)
		fp.SiteIntegrat, _ = init["integration"].(string)
	}
	return fp
}

// applyQuery 把指纹写进 MiniMax 接口的 query 参数。
//
// 这些参数就是 MiniMax 侧的"设备指纹"，
// 浏览器发的和协议发的必须一致（屏幕、内存、核数、语言、平台、时区）。
func (f BrowserFingerprint) applyQuery(q url.Values) {
	// 第一步：铺上浏览器自己那条请求的 query 参数。
	// 只搬"设备指纹类"参数，接口专属参数不搬；
	// 动态项（unix / uuid / device_id / user_id）我们自己控制，先跳过。
	for k, v := range f.SampleQuery {
		if !copyAllowedQueryParams[k] {
			continue
		}
		if v == "" {
			continue
		}
		q.Set(k, v)
	}
	// 屏幕尺寸以浏览器自己的 screen.* 为准：
	// 站点 Init 里的 sh/sw 命名（sh 到底是宽还是高）不确定，
	// 拿错了会把宽高写反，反而成了明显的指纹破绽。
	width := float64(f.ScreenWidth)
	height := float64(f.ScreenHeight)
	if width <= 0 && height <= 0 && (f.SiteSW > 0 || f.SiteSH > 0) {
		// 兜底：站点给的值按"宽 > 高"的横屏常识还原。
		a, b := f.SiteSW, f.SiteSH
		if b > a {
			a, b = b, a
		}
		width, height = a, b
	}
	if width > 0 {
		q.Set("screen_width", strconv.Itoa(int(width)))
	}
	if height > 0 {
		q.Set("screen_height", strconv.Itoa(int(height)))
	}
	if f.DeviceMemory > 0 {
		q.Set("device_memory", strconv.Itoa(int(f.DeviceMemory)))
	}
	if f.CPUCores > 0 {
		q.Set("cpu_core_num", strconv.Itoa(f.CPUCores))
	}
	lang := f.AcceptLanguage
	if lang == "" && len(f.Languages) > 0 {
		lang = f.Languages[0]
	}
	if lang != "" {
		q.Set("browser_language", lang)
	}
	if f.Platform != "" {
		q.Set("browser_platform", f.Platform)
	}
	if f.UADataPlatform != "" {
		// sec-ch-ua-platform 用 "Windows"，navigator.platform 用 "Win32"，
		// 两者含义不同，不能互相顶替。
		q.Set("os_name", f.UADataPlatform)
	}
	if f.TimezoneOffset != 0 {
		// 浏览器给的是 JS getTimezoneOffset()（分钟，西正东负），
		// 站点要的是"UTC 偏移秒数（东正西负）"，要换算。
		q.Set("timezone_offset", strconv.Itoa(-f.TimezoneOffset*60))
	}
}

// copyAllowedQueryParams 是允许从浏览器请求里搬过来的 query 参数白名单。
var copyAllowedQueryParams = map[string]bool{
	"device_platform": true,
	"biz_id":          true,
	"app_id":          true,
	"version_code":    true,
	"sys_language":    true,
	"lang":            true,
	"os_name":         true,
	"browser_name":    true,
	"device_memory":   true,
	"cpu_core_num":    true,
	"browser_language": true,
	"browser_platform": true,
	"screen_width":    true,
	"screen_height":   true,
	"client":          true,
	"timezone_offset": true,
}

// formatHeaderSubset 把请求头压成一行，方便在日志里核对。
func formatHeaderSubset(h map[string]string) string {
	keys := []string{"user-agent", "accept", "accept-language", "sec-ch-ua",
		"sec-ch-ua-mobile", "sec-ch-ua-platform", "sec-fetch-dest",
		"sec-fetch-mode", "sec-fetch-site", "priority"}
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		if v, ok := h[k]; ok && v != "" {
			parts = append(parts, k+"="+v)
		}
	}
	return strings.Join(parts, " ; ")
}

// summary 返回一行可读摘要，用于日志排查。
func (f BrowserFingerprint) summary() string {
	keys := make([]string, 0, len(f.StorageKeys))
	for k := range f.StorageKeys {
		keys = append(keys, k)
	}
	return strings.Join([]string{
		"UA=" + f.UserAgent,
		"lang=" + f.AcceptLanguage,
		"platform=" + f.Platform + "/" + f.UADataPlatform,
		"screen=" + strconv.Itoa(f.ScreenWidth) + "x" + strconv.Itoa(f.ScreenHeight),
		"site=" + strconv.FormatFloat(f.SiteSW, 'f', 0, 64) + "x" + strconv.FormatFloat(f.SiteSH, 'f', 0, 64),
		"dpr=" + strconv.FormatFloat(f.DeviceRatio, 'f', 2, 64),
		"cores=" + strconv.Itoa(f.CPUCores),
		"mem=" + strconv.FormatFloat(f.DeviceMemory, 'f', 0, 64),
		"tz=" + f.Timezone + " (" + strconv.Itoa(f.TimezoneOffset) + ")",
		"webgl=" + f.WebGLRenderer,
		"headers=" + strconv.Itoa(len(f.Headers)),
		"sample=" + f.SampleURL,
		"sampleUUID=" + f.SampleUUID,
		"ls=" + strings.Join(keys, ","),
	}, " | ")
}
