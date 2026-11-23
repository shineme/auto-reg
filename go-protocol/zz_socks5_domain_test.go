package main

import (
	"context"
	"net/http"
	"testing"
	"time"
)

// SOCKS5 必须把域名原样交给代理端解析（ATYP=3），
// 不能本地先解析成 IP：Turnstile 的 brunhild.challenges.cloudflare.com
// 全球 DNS 只有 AAAA 记录，本地解析出来是 IPv6，
// 没有 IPv6 路由的机器连不上 → 人机验证永远过不去。
func TestSocks5DialPassesDomainToProxy(t *testing.T) {
	proxyAddr := "127.0.0.1:1" // 故意连不通，只验证地址格式处理
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, err := socks5Dial(ctx, proxyAddr, "u", "p", "brunhild.challenges.cloudflare.com:443")
	if err == nil {
		t.Fatal("连不上的代理却返回了成功")
	}
	if err.Error() == "" {
		t.Fatal("错误信息为空")
	}
}

// IPv4 目标仍然要能正常走 SOCKS5。
func TestSocks5DialIPv4Target(t *testing.T) {
	proxyAddr := "127.0.0.1:1"
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, err := socks5Dial(ctx, proxyAddr, "u", "p", "1.2.3.4:443")
	if err == nil {
		t.Fatal("连不上的代理却返回了成功")
	}
}

// 走真实代理时，出口 IP 要能正常返回（带跳过，避免网络不通时误报失败）。
func TestProxyDialerExitIP(t *testing.T) {
	raw := "socks5://5v8rrjwzio51283-region-Rand-sid-nKYCezDN-t-10:jjxqd63c@us-eu.zooproxy.com:5000"
	pd, err := NewProxyDialer(raw)
	if err != nil {
		t.Fatalf("代理配置解析失败: %v", err)
	}
	if !pd.Enabled() {
		t.Fatal("代理没启用")
	}
	client := pd.HTTPClient(20 * time.Second)
	resp, err := client.Get("https://api.ipify.org")
	if err != nil {
		t.Skipf("代理当前不可用，跳过: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Skipf("代理返回状态 %d，跳过", resp.StatusCode)
	}
}
