package main

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"strings"
	"time"
)

// cfHoldConsole 调试用的交互控制台：浏览器保持打开，
// 可以一边截图一边看现场，改完再继续下一步，不用重新注册账号。
//
// 用法（进程仍在跑时，往它的 stdin 敲指令）：
//
//	shot [名字]   截一张图存到快照目录
//	dump          打印支付表单结构
//	diag          打印提交诊断（报错 / 按钮状态 / 网络请求）
//	terms         重新勾选条款
//	click <文字>  真实鼠标点击匹配的按钮
//	js <表达式>   在主页面执行 JS 并打印结果
//	url           当前 URL
//	text [长度]   打印页面可见文本
//	quit          结束调试并关闭浏览器
func cfHoldConsole(ctx context.Context, b *cursorBrowser, f *CloudflareFlow) {
	fmt.Println("\n[cf-hold] 浏览器保持打开，可边看边改。输入 help 看指令，quit 退出。")
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for {
		fmt.Print("[cf-hold] > ")
		if !sc.Scan() {
			fmt.Println("\n[cf-hold] stdin 结束，退出调试。")
			return
		}
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		parts := strings.Fields(line)
		cmd := strings.ToLower(parts[0])
		arg := strings.TrimSpace(strings.TrimPrefix(line, parts[0]))
		switch cmd {
		case "help", "?":
			fmt.Println("shot [名字] | dump | diag | terms | click <文字> | js <表达式> | url | text [长度] | quit")
		case "shot", "s":
			tag := arg
			if tag == "" {
				tag = "hold"
			}
			f.cfSnapshot(ctx, b, tag)
			fmt.Println("[cf-hold] 已截图：", tag)
		case "dump":
			fmt.Println(cfPayDump(ctx, b))
		case "diag":
			fmt.Println(cfPaySubmitDiag(ctx, b))
		case "terms":
			n := cfRecheckTerms(ctx, b)
			fmt.Printf("[cf-hold] 重新勾选 %d 个条款\n", n)
		case "click", "c":
			if arg == "" {
				fmt.Println("[cf-hold] 用法：click <按钮文字>")
				continue
			}
			hit := cfClickRealButton(ctx, b, arg)
			fmt.Printf("[cf-hold] 点击 %q\n", hit)
		case "js":
			if arg == "" {
				fmt.Println("[cf-hold] 用法：js <表达式>")
				continue
			}
			v, err := b.evalJS(ctx, arg, true)
			fmt.Printf("[cf-hold] js -> %v (err=%v)\n", v, err)
		case "url":
			if st, err := b.cfState(ctx); err == nil {
				fmt.Println("[cf-hold] url =", st["url"])
			}
		case "text", "t":
			n := 1200
			if arg != "" {
				fmt.Sscanf(arg, "%d", &n)
			}
			v, err := b.evalJS(ctx, fmt.Sprintf(
				"(document.body&&(document.body.innerText||'')).slice(0,%d)", n), false)
			if err != nil {
				fmt.Println("[cf-hold] 取文本失败:", err)
				continue
			}
			s, _ := v.(string)
			fmt.Println(s)
		case "quit", "q", "exit":
			fmt.Println("[cf-hold] 退出调试。")
			return
		default:
			fmt.Println("[cf-hold] 未知指令：", cmd)
		}
	}
}

// cfHoldRequested 是否要求调试期间保持浏览器打开。
func cfHoldRequested() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("MINIMAX_CF_HOLD")))
	return v == "1" || v == "true" || v == "yes"
}

// cfHoldWait 在保持模式下稍微等一下，方便人工看一眼。
func cfHoldWait(msg string) {
	if !cfHoldRequested() {
		return
	}
	fmt.Printf("[cf-hold] %s（%s）\n", msg, time.Now().Format("15:04:05"))
}
