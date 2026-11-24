package main

import "strings"

// isRecoverableNetworkError 判断错误是否属于「换个出口就能好」的网络类问题。
// 代理节点不响应、TLS 被 reset、连接超时都算，换 IP 重试有意义。
func isRecoverableNetworkError(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	marks := []string{
		"timeout",
		"timed out",
		"i/o timeout",
		"connection reset",
		"connection refused",
		"connection closed",
		"eof",
		"broken pipe",
		"reset by peer",
		"proxy",
		"tunnel",
		"tls handshake",
		"no such host",
		"context deadline exceeded",
	}
	for _, m := range marks {
		if strings.Contains(s, m) {
			return true
		}
	}
	return false
}

// isUserCodeExpiredErr 判断错误是否是「面板签发的 user_code 已过期」。
//
// MiniMax 侧的表现是：
//   create-password login 失败: 1000021 Login failed, please try again later
//   (... "invalid scoped login_redirect: biz error: code=2013,
//    msg=user_code not found or expired")
//
// 这类失败不代表邮箱坏了，只是码的 TTL 到了（取票 + 收信经常拖过头），
// 换一枚新码就能继续，不该把邮箱判死。
func isUserCodeExpiredErr(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	marks := []string{
		"user_code not found or expired",
		"code=2013",
		"invalid scoped login_redirect",
}
	for _, m := range marks {
		if strings.Contains(s, m) {
			return true
		}
	}
	return false
}

// isTicketTransientErr 判断取票失败是否属于「换一次出口就能好」的偶发问题。
//
// - "did not become ready"：Chrome 起来了但页面没加载出来
//   （常见于出口节点抖动，或同一时刻开了太多 Chrome 被系统限流）
// - "returned no ticket"：reCAPTCHA 脚本没跑完
//
// 这两类都不代表邮箱或账号有问题，重试即可。
func isTicketTransientErr(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	marks := []string{
		"did not become ready",
		"returned no ticket",
		"无效票据",
		"no ticket",
	}
	for _, m := range marks {
		if strings.Contains(s, m) {
			return true
		}
	}
	return false
}
