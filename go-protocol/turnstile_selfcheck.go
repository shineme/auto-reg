package main

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// TurnstileSelfCheck 在当前浏览器环境里直接跑一遍 Cloudflare Turnstile。
//
// 用途：Cursor 登录页一直卡在「需要确认你是真人」，但看不出到底是
//
//   - 代理出口的问题（连不上 challenges.cloudflare.com）
//   - GPU 指纹的问题（软渲染被判 bot）
//   - 还是网页自身的业务逻辑问题。
//
// 这个自检把 Turnstile 单独拎出来跑一遍，一眼就能定位。
func TurnstileSelfCheck(ctx context.Context, chromePath, proxyBridge string) error {
	// 用本地 http 服务而不是 data: URL：
	// data: 页面的 origin 是 opaque，外链脚本和 CSP 行为跟真实网页不一样。
	page, stop, err := startTurnstileTestServer()
	if err != nil {
		return err
	}
	defer stop()

	// 自检用独立 profile 目录，避免和用户正在用的 Chrome 抢数据目录。
	profileRoot := filepath.Join(os.TempDir(), "turnstile-selfcheck")
	_ = os.MkdirAll(profileRoot, 0o755)
	browser, err := launchCursorBrowser(ctx, chromePath, proxyBridge, profileRoot, "about:blank")
	if err != nil {
		return fmt.Errorf("启动 Chrome 失败: %w", err)
	}
	defer browser.close()
	// 显式导航过去。直接用命令行 URL 打开时，CDP 首个 page target
	// 有可能不是那个页面，读到的 document 会是空的。
	if _, err := browser.sendWait(ctx, "Page.navigate", map[string]any{"url": page}); err != nil {
		return fmt.Errorf("打开自检页失败: %w", err)
	}
	time.Sleep(2 * time.Second)

	deadline := time.Now().Add(60 * time.Second)
	fellBack := false
	sceneAt := time.Now()
	sceneDumped := false
	for time.Now().Before(deadline) {
		v, err := browser.evalJS(ctx, `(function(){
  var w = document.querySelector('#w');
  var f = document.querySelector('iframe');
  return JSON.stringify({
    href: location.href,
    htmlLen: document.documentElement ? document.documentElement.outerHTML.length : -1,
    ts: typeof window.turnstile,
    err: window.__tsErr || '',
    done: window.__tsDone,
    tokenLen: (window.__tsToken||'').length,
    widgetLen: w ? w.innerHTML.length : -1,
    iframeSrc: f ? (f.getAttribute('src')||'EMPTY') : 'NOIFRAME',
    bodyLen: document.body ? document.body.innerHTML.length : -1
  });
})()`, false)
		if err == nil {
			if s, ok := v.(string); ok {
				switch {
				case strings.Contains(s, `"done":true`):
					fmt.Println("TURNSTILE_OK 组件已放行")
					return nil
				case strings.Contains(s, `"err":"`) && !strings.Contains(s, `"err":"",`):
					fmt.Println("TURNSTILE_FAIL render 报错: " + s)
					dumpTurnstileResources(browser, ctx)
					return fmt.Errorf("Turnstile render 失败")
				}
				// 页面没真正加载出来（html 被截断 / 拿到的是别的 target）：
				// 换 data: URL 再试一次。data: 的 origin 是 opaque，
				// 但只是用来验证「Turnstile 能不能出 token」，够用。
				if !fellBack && strings.Contains(s, `"ts":"undefined"`) {
					fellBack = true
					fmt.Println("自检页没加载出来，换 data: URL 重试")
					if _, err := browser.sendWait(ctx, "Page.navigate", map[string]any{
						"url": "data:text/html;base64," + base64.StdEncoding.EncodeToString([]byte(tsTestHTML)),
					}); err != nil {
						return fmt.Errorf("data URL 导航失败: %w", err)
					}
				}
			}
		}
		// 等 12 秒组件还没起来就先打一次现场，
		// 不用一直干等到 60 秒超时才知道是渲染被拒还是脚本没执行。
		if !sceneDumped && time.Since(sceneAt) > 12*time.Second {
			sceneDumped = true
			dumpTurnstileScene(browser, ctx)
		}
		time.Sleep(2 * time.Second)
	}
	fmt.Println("TURNSTILE_TIMEOUT 60 秒内没有放行")
	dumpTurnstileResources(browser, ctx)
	v, _ := browser.evalJS(ctx, `(function(){
  var w = document.querySelector('#w');
  var f = document.querySelector('iframe');
  return JSON.stringify({
	href: location.href,
    ts: typeof window.turnstile, err: window.__tsErr||'',
    widgetLen: w ? w.innerHTML.length : -1,
    iframeSrc: f ? (f.getAttribute('src')||'EMPTY') : 'NOIFRAME'
  });
})()`, false)
	fmt.Println("最终状态:", v)
	return fmt.Errorf("Turnstile 自检未通过")
}

// tsTestHTML 是自检用的最小页面。
const tsTestHTML = `<!doctype html><html><head><meta charset=utf-8>` +
	`<script src="https://challenges.cloudflare.com/turnstile/v0/api.js?onload=onloadTS&render=explicit" async defer></script>` +
	`</head><body><h3>TS TEST</h3><div id="w"></div>` +
	`<script>` +
	`window.__tsDone=false;window.__tsErr='';window.__tsToken='';` +
	`function onloadTS(){try{window.turnstile.render('#w',{sitekey:'0x4AAAAAAAMNIvC45A4Wjjln',` +
	`callback:function(t){window.__tsToken=t;window.__tsDone=true;}});}catch(e){window.__tsErr=e.message;}}` +
	`</script></body></html>`

// tsSceneJS 读取渲染层与组件现场。
//
// Turnstile 组件不创建 iframe 时，这三项能直接区分
// 「GPU 指纹被拒」（WebGL 拿不到/被伪装成假 GPU）和「脚本没执行」（widget 空白）。
const tsSceneJS = `(function(){
  var out = {};
  try {
    var cv = document.createElement('canvas');
    var gl = cv.getContext('webgl2') || cv.getContext('webgl');
    if (!gl) { out.webgl = 'NULL'; }
    else {
      var dbg = gl.getExtension('WEBGL_debug_renderer_info');
      out.webgl = dbg ? String(gl.getParameter(dbg.UNMASKED_RENDERER_WEBGL)) : 'NO_DEBUG_EXT';
      out.maxTex = gl.getParameter(gl.MAX_TEXTURE_SIZE);
    }
  } catch (e) { out.webglErr = String(e && e.message); }
  try { var w = document.querySelector('#w'); out.widget = w ? w.innerHTML.slice(0,300) : 'NOWIDGET'; } catch (e) { out.widgetErr = String(e); }
  try { out.frames = document.querySelectorAll('iframe').length; } catch (e) {}
  try { out.sandbox = String(!!window.chrome); } catch (e) {}
  return JSON.stringify(out);
})()`

// dumpTurnstileScene 打印 WebGL renderer、canvas 与 widget 的 innerHTML。
func dumpTurnstileScene(browser *cursorBrowser, ctx context.Context) {
	if v, err := browser.evalJS(ctx, tsSceneJS, false); err == nil {
		fmt.Println("渲染现场: " + fmt.Sprint(v))
	}
}

// dumpTurnstileResources 打印所有 Turnstile 相关资源的加载状态。
// status=0 说明请求根本没成功（代理连不上 / 被拒）。
func dumpTurnstileResources(browser *cursorBrowser, ctx context.Context) {
	dumpTurnstileScene(browser, ctx)
	v, err := browser.evalJS(ctx, `(function(){
  var r = performance.getEntriesByType('resource').filter(function(x){return /challenges|turnstile/i.test(x.name);});
  return r.map(function(x){ return x.name + '  #' + x.responseStatus + '  ' + Math.round(x.duration) + 'ms'; }).join('\n') || '(没有相关资源)';
})()`, false)
	if err != nil {
		fmt.Println("资源加载: 读取失败:", err)
		return
	}
	fmt.Println("资源加载:\n" + fmt.Sprint(v))
}

// startTurnstileTestServer 起一个本地 http 服务，返回测试页地址和停止函数。
func startTurnstileTestServer() (string, func(), error) {
	html := tsTestHTML
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Length", strconv.Itoa(len(html)))
		w.Header().Set("Cache-Control", "no-store")
		_, _ = io.WriteString(w, html)
	})}
	go func() { _ = srv.Serve(ln) }()
	stop := func() { _ = srv.Close() }
	return "http://" + ln.Addr().String() + "/", stop, nil
}

// runCLITurnstileCheck 命令行入口：-turnstile-check
func runCLITurnstileCheck(proxyOverride string) {
	cfg := loadCLIConfig()
	cfg.applyDefaults()
	proxy := proxyOverride
	if proxy == "" {
		proxy = cfg.CursorProxy
	}
	if proxy == "" {
		proxy = cfg.ProxyURL
	}
	bridgeAddr := ""
	if proxy != "" {
		bd, err := NewProxyDialer(proxy)
		if err != nil {
			fmt.Println("代理配置错误:", err)
			return
		}
		bd.SetOptionsEx(splitRegions(cfg.ProxyRegionRotate), cfg.ProxySessTime,
			parseProxyStyle(cfg.ProxyStyle), cfg.ProxyState, cfg.StickyEnabled(), cfg.ProxyRotateSession)
		if bd.Enabled() {
			bridge, addr, err := StartLocalHTTPBridgeWithDialer(bd)
			if err == nil {
				defer bridge.Close()
				bridgeAddr = addr
			}
		}
	}
	fmt.Println("代理桥:", bridgeAddr)
	ctx := context.Background()
	if err := TurnstileSelfCheck(ctx, cfg.ChromePath, bridgeAddr); err != nil {
		fmt.Println("自检失败:", err)
		return
	}
	fmt.Println("自检通过")
}
