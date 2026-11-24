package main

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

// TestTicketProbe 用一个现成的 reCAPTCHA ticket 直接打 MiniMax 发码接口，
// 用来验证「纯协议 ticket 是否被服务端接受」（1200063 = 人机验证未通过）。
//
// 用法：
//
//	MINIMAX_TICKET_FILE=<ticket文件> MINIMAX_PROBE_EMAIL=<邮箱> go test -run TestTicketProbe -v
func TestTicketProbe(t *testing.T) {
	ticketFile := strings.TrimSpace(os.Getenv("MINIMAX_TICKET_FILE"))
	if ticketFile == "" {
		t.Skip("未设置 MINIMAX_TICKET_FILE")
	}
	raw, err := os.ReadFile(ticketFile)
	if err != nil {
		t.Fatalf("读取 ticket 文件失败: %v", err)
	}
	ticket := strings.TrimSpace(string(raw))
	email := strings.TrimSpace(os.Getenv("MINIMAX_PROBE_EMAIL"))
	if email == "" {
		t.Skip("未设置 MINIMAX_PROBE_EMAIL")
	}

	salt := strings.TrimSpace(os.Getenv("MINIMAX_SIGNATURE_SALT"))
	if salt == "" {
		salt = "I*7Cf%WZ#S&%1RlZJ&C2"
	}
	yy := strings.TrimSpace(os.Getenv("MINIMAX_YY_SUFFIX"))
	if yy == "" {
		yy = "ooui"
	}

	t.Logf("ticket 长度=%d 前缀=%s", len(ticket), ticket[:min(16, len(ticket))])

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	mm := NewMiniMaxClient(nil, "", salt, yy)
	if err := mm.RegisterDevice(ctx); err != nil {
		t.Logf("register-device 失败(继续尝试发码): %v", err)
	} else {
		t.Logf("register-device OK deviceID=%s", mm.deviceID)
	}

	start := time.Now()
	err = mm.SendCode(ctx, email, ticket)
	t.Logf("send-code 耗时=%v 结果=%v", time.Since(start).Round(time.Millisecond), err)
	if err != nil {
		t.Logf("=> 发码被拒（1200063 表示该 ticket 未通过服务端人机校验）")
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
