package main

import (
	"errors"
	"testing"
)

// TestIsUserCodeExpiredErr 覆盖 1000021 / code=2013 这一类
// 「面板 user_code 过期」的识别。
func TestIsUserCodeExpiredErr(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "nil",
			err:  nil,
			want: false,
		},
		{
			name: "user_code expired",
			err: errors.New(`create-password login 失败: 1000021 Login failed, please try again later ({"data":null,"statusInfo":{"code":1000021,"httpCode":0,"message":"Login failed, please try again later","serviceTime":1795485218,"requestID":"ee03deb3","debugInfo":"invalid scoped login_redirect: biz error: code=2013, msg=user_code not found or expired","serverAlert":0}})`),
			want: true,
		},
		{
			name: "code 2013 only",
			err:  errors.New("biz error: code=2013, msg=user_code not found or expired"),
			want: true,
		},
		{
			name: "password rejected is not expiry",
			err:  errors.New(`create-password login 失败: 1200058 Password set but incorrect`),
			want: false,
		},
		{
			name: "human verify rejected is not expiry",
			err:  errors.New("send-code: 1200063 Verification failed, please try again."),
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isUserCodeExpiredErr(tc.err); got != tc.want {
				t.Fatalf("isUserCodeExpiredErr() = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestIsRecoverableNetworkError 确认建密阶段的网络瞬断被识别为可重试。
func TestIsRecoverableNetworkError(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"eof", errors.New(`Post "https://account.minimax.io/oauth2/login?...": EOF`), true},
		{"unexpected eof", errors.New("unexpected EOF"), true},
		{"timeout", errors.New("i/o timeout"), true},
		{"reset", errors.New("connection reset by peer"), true},
		{"biz error is not network", errors.New("1200058 Password set but incorrect"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isRecoverableNetworkError(tc.err); got != tc.want {
				t.Fatalf("isRecoverableNetworkError() = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestIsTicketTransientErr 确认取票阶段的偶发失败被识别为可重试。
func TestIsTicketTransientErr(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{
			name: "page not ready",
			err:  errors.New("reCAPTCHA Enterprise did not become ready (state=map[grecaptcha:false href:chrome-error://chromewebdata/ ready:complete])"),
			want: true,
		},
		{"no ticket", errors.New("reCAPTCHA Enterprise returned no ticket"), true},
		{"short ticket", errors.New("票据异常（长度 658，判定为无效票据）"), true},
		{"real failure", errors.New("Chrome 路径未配置"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isTicketTransientErr(tc.err); got != tc.want {
				t.Fatalf("isTicketTransientErr() = %v, want %v", got, tc.want)
			}
		})
	}
}
