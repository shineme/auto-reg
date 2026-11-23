package main

import (
	"context"
	"fmt"
	"net/http"
	"time"
)

// turnstileProbeURL 是 Cloudflare Turnstile 的脚本入口。
//
// 为什么必须单独探测：
// Cursor / Cloudflare 的登录页要加载这个脚本才能拉起人机验证组件，
// 脚本拉不到（超时、节点被墙、隧道建不起来）时页面会一直停在
// “Before continuing, we need to be sure you are human.”，
// 而且 iframe 的 src 是空的，看起来像“风控”，其实是网络层就把组件干掉了。
// 实测号池里约四成节点连这个地址都拿不到。
const turnstileProbeURL = "https://challenges.cloudflare.com/turnstile/v0/api.js"

// probeTurnstileViaNode 判断节点能不能取到 Turnstile 脚本。
func probeTurnstileViaNode(ctx context.Context, node ProxyNodeInfo, mode string) error {
	client, err := nodeHTTPClient(node, mode)
	if err != nil {
		return err
	}
	req, rerr := http.NewRequestWithContext(ctx, http.MethodGet, turnstileProbeURL, nil)
	if rerr != nil {
		return rerr
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 "+
		"(KHTML, like Gecko) Chrome/140.0.0.0 Safari/537.36")
	resp, derr := client.Do(req)
	if derr != nil {
		return derr
	}
	_ = resp.Body.Close()
	// 2xx/3xx 都算通：api.js 正常会 302 到带版本号的实际脚本。
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 400:
		return nil
	case resp.StatusCode == 403 || resp.StatusCode == 429:
		return nil
	}
	return fmt.Errorf("turnstile 探测返回异常状态 %d", resp.StatusCode)
}

// turnstileProbeTimeout 单个节点的 Turnstile 探测超时。
func turnstileProbeTimeout() time.Duration {
	return 15 * time.Second
}
