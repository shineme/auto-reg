package main

import (
	"os"
	"testing"
)

// CF 卡号被风控后要能靠环境变量临时换卡，不用改 config.json。
func TestCFCardEnvOverride(t *testing.T) {
	t.Setenv("MINIMAX_CF_CARD", "4111111111111111")
	t.Setenv("MINIMAX_CF_EXP", "12/30")
	t.Setenv("MINIMAX_CF_CVC", "123")
	t.Setenv("MINIMAX_CF_NAME", "Test User")
	t.Setenv("MINIMAX_CF_ADDR", "1 Test St")
	t.Setenv("MINIMAX_CF_CITY", "Rochester")
	t.Setenv("MINIMAX_CF_STATE", "NY")
	t.Setenv("MINIMAX_CF_ZIP", "14622")

	cfg := loadCLIConfig()
	if cfg.CFCardNumber != "4111111111111111" {
		t.Fatalf("卡号没被环境变量覆盖: %q", cfg.CFCardNumber)
	}
	if cfg.CFCardExpiry != "12/30" || cfg.CFCardCVC != "123" {
		t.Fatalf("有效期/CVC 没被覆盖: %q %q", cfg.CFCardExpiry, cfg.CFCardCVC)
	}
	if cfg.CFCardName != "Test User" || cfg.CFCardAddress1 != "1 Test St" ||
		cfg.CFCardCity != "Rochester" || cfg.CFCardState != "NY" || cfg.CFCardZip != "14622" {
		t.Fatalf("账单地址没被覆盖: %+v", cfg)
	}

	// 环境变量为空时必须保持配置文件里的值，不能被清空。
	os.Unsetenv("MINIMAX_CF_CARD")
	cfg2 := loadCLIConfig()
	if cfg2.CFCardNumber == "4111111111111111" {
		t.Fatal("环境变量清掉后卡号还留着旧值")
	}
}
