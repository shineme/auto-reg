package main

import (
	"context"
	"io"
	"net"
	"testing"
	"time"
)

// 关键验证：Turnstile 的 challenge 域名（只有 AAAA 记录）
// 走 SOCKS5 时能不能连上。本地没 IPv6 路由，
// 只有「域名交给代理端解析」这一条路能通。
func TestSocks5TurnstileChallengeDomain(t *testing.T) {
	raw := "socks5://5v8rrjwzio51283-region-Rand-sid-nKYCezDN-t-10:jjxqd63c@us-eu.zooproxy.com:5000"
	pd, err := NewProxyDialer(raw)
	if err != nil {
		t.Fatalf("代理配置解析失败: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	conn, err := pd.DialContext(ctx, "tcp", "brunhild.challenges.cloudflare.com:443")
	if err != nil {
		t.Fatalf("连 Turnstile challenge 域名失败: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
	req := "GET / HTTP/1.1\r\nHost: brunhild.challenges.cloudflare.com\r\nUser-Agent: curl/8\r\nConnection: close\r\n\r\n"
	if _, err := conn.Write([]byte(req)); err != nil {
		t.Fatalf("写请求失败: %v", err)
	}
	buf := make([]byte, 64)
	n, _ := conn.Read(buf)
	if n == 0 {
		t.Fatal("读不到响应")
	}
	t.Logf("响应: %s", string(buf[:n]))
	if net.ParseIP("2606:4700::6812:1092") == nil {
		t.Fatal("断言用到的 IP 无效")
	}
	_ = io.Discard
}
