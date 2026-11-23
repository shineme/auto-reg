package main

import (
	"context"
	"os"
	"strings"
	"time"
)

// startFrameInjector 启动「跨域 iframe 注入器」。
//
// 为什么需要它：Turnstile 的挑战组件在 challenges.cloudflare.com 的
// 跨域 iframe（OOPIF）里跑，是独立的 CDP target。主页面注入的 stealth
// 脚本对它完全无效，于是 CF 那边读到的还是服务器真实的软渲染指纹
// （SwiftShader），直接判定为机器人并要求人工点击。
//
// 做法：浏览器级 Target.setAutoAttach + waitForDebuggerOnStart，
// 新 target 在执行任何脚本之前先被暂停，我们注入完 stealth 再放行，
// 这样挑战脚本读到的就是伪装后的指纹。
func (b *cursorBrowser) startFrameInjector(ctx context.Context) {
	if b.bc == nil {
		return
	}
	// 浏览器级：把所有页面 target 自动挂到浏览器会话上（不暂停）。
	_, _ = b.bc.send("Target.setAutoAttach", map[string]any{
		"autoAttach":             true,
		"waitForDebuggerOnStart": false,
		"flatten":                true,
	}, "", 10*time.Second)
	if os.Getenv("MINIMAX_FRAME_INJECT") == "0" {
		return
	}
	go b.frameInjectorLoop(ctx)
}

// frameInjectorLoop 处理自动附加事件，并周期性兜底扫描 iframe target。
func (b *cursorBrowser) frameInjectorLoop(ctx context.Context) {
	injected := map[string]bool{}
	paged := map[string]bool{}
	ticker := time.NewTicker(1500 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-b.bc.closed:
			return
		case msg := <-b.bc.evt:
			method, _ := msg["method"].(string)
			if method != "Target.attachedToTarget" {
				continue
			}
			p, _ := msg["params"].(map[string]any)
			if p == nil {
				continue
			}
			sess, _ := p["sessionId"].(string)
			ti, _ := p["targetInfo"].(map[string]any)
			ttype, _ := ti["type"].(string)
			tid, _ := ti["targetId"].(string)
			waiting, _ := p["waitingForDebugger"].(bool)
			if ttype == "page" {
				// 页面 target：给它的子 frame（Turnstile 的跨域 iframe）
				// 打开自动附加。iframe 是页面的子 target，
				// 只在浏览器级设置 auto-attach 是管不到它的。
				b.bc.send("Target.setAutoAttach", map[string]any{
					"autoAttach":             true,
					"waitForDebuggerOnStart": false,
					"flatten":                true,
				}, sess, 5*time.Second)
				if tid != "" {
					paged[tid] = true
				}
			} else if ttype == "iframe" || ttype == "webview" {
				b.injectIntoSession(sess)
				if tid != "" {
					injected[tid] = true
				}
			}
			if waiting {
				_, _ = b.bc.send("Runtime.runIfWaitingForDebugger", map[string]any{}, sess, 5*time.Second)
			}
		case <-ticker.C:
			b.pollPages(ctx, paged)
			b.pollFrameTargets(ctx, injected)
		}
	}
}

// injectIntoSession 把 stealth 脚本注入指定 session，并让它的子 frame 也自动附加。
func (b *cursorBrowser) injectIntoSession(sess string) {
	if sess == "" {
		return
	}
	if os.Getenv("MINIMAX_STEALTH") == "0" {
		return
	}
	// 子 frame 也自动附加（嵌套 iframe）。
	_, _ = b.bc.send("Target.setAutoAttach", map[string]any{
		"autoAttach":             true,
		"waitForDebuggerOnStart": false,
		"flatten":                true,
	}, sess, 5*time.Second)
	_, _ = b.bc.send("Page.enable", map[string]any{}, sess, 5*time.Second)
	// 下一个文档加载时自动执行（挑战脚本执行前就生效）。
	_, _ = b.bc.send("Page.addScriptToEvaluateOnNewDocument", map[string]any{
		"source": stealthJS,
	}, sess, 5*time.Second)
	// 当前文档也已经加载完的话，补一次立即执行。
	_, _ = b.bc.send("Runtime.evaluate", map[string]any{
		"expression": stealthJS,
	}, sess, 5*time.Second)
}

// pollFrameTargets 兜底：自动附加没覆盖到的 iframe（比如在 autoAttach
// 设置之前就已经存在的），手动 attach 后注入一次。
// pollPages 给已经打开的页面补挂「子 frame 自动附加」。
//
// 浏览器级 auto-attach 只对设置之后新建的 target 生效，
// 启动时那个页面已经存在了，所以要主动 attach 一次。
func (b *cursorBrowser) pollPages(ctx context.Context, paged map[string]bool) {
	res, err := b.bc.send("Target.getTargets", map[string]any{}, "", 8*time.Second)
	if err != nil {
		return
	}
	result, _ := res["result"].(map[string]any)
	if result == nil {
		return
	}
	list, _ := result["targetInfos"].([]any)
	for _, item := range list {
		tm, _ := item.(map[string]any)
		if tm == nil {
			continue
		}
		ttype, _ := tm["type"].(string)
		if ttype != "page" {
			continue
		}
		tid, _ := tm["targetId"].(string)
		if tid == "" || paged[tid] {
			continue
		}
		sess := b.attachTargetID(ctx, tid)
		if sess == "" {
			continue
		}
		paged[tid] = true
		_, _ = b.bc.send("Target.setAutoAttach", map[string]any{
			"autoAttach":             true,
			"waitForDebuggerOnStart": false,
			"flatten":                true,
		}, sess, 5*time.Second)
	}
}

// pollFrameTargets 兜底：自动附加没覆盖到的 iframe（比如在 autoAttach
// 设置之前就已经存在的），手动 attach 后注入一次。
func (b *cursorBrowser) pollFrameTargets(ctx context.Context, injected map[string]bool) {
	res, err := b.bc.send("Target.getTargets", map[string]any{}, "", 8*time.Second)
	if err != nil {
		return
	}
	result, _ := res["result"].(map[string]any)
	if result == nil {
		return
	}
	list, _ := result["targetInfos"].([]any)
	for _, item := range list {
		tm, _ := item.(map[string]any)
		if tm == nil {
			continue
		}
		ttype, _ := tm["type"].(string)
		if ttype != "iframe" {
			continue
		}
		tid, _ := tm["targetId"].(string)
		if tid == "" || injected[tid] {
			continue
		}
		u, _ := tm["url"].(string)
		if !strings.Contains(u, "challenges.cloudflare.com") {
			continue
		}
		sess := b.attachTargetID(ctx, tid)
		if sess == "" {
			continue
		}
		injected[tid] = true
		b.injectIntoSession(sess)
	}
}
