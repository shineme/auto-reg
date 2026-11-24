//go:build cli

package main

import (
	"flag"
	"log"
	"os"
)

// cliMain 是纯命令行入口（不含 Wails GUI），用于 VPS 上跑批量/测试。
func main() {
	testOne := flag.Bool("test-one", false, "run 1 account test")
	dumpTicket := flag.Bool("dump-ticket", false, "only acquire one recaptcha ticket and dump it (no panel, no pool)")
	batch := flag.Bool("batch", false, "run batch in CLI mode")
	count := flag.Int("count", 0, "batch target success count")
	workers := flag.Int("workers", 0, "batch parallel workers")
	importPath := flag.String("import", "", "import hotmail accounts from a text file into the pool")
	preflight := flag.Bool("preflight", false, "check every account in the pool and exit")
	checkinAll := flag.Bool("checkin-all", false, "claim the daily check-in for every saved account and exit")
	mailScan := flag.Bool("mail-scan", false, "bulk-fetch inboxes")
	mailScanWorkers := flag.Int("mail-scan-workers", 0, "parallel workers for mail-scan")
	mailScanLimit := flag.Int("mail-scan-limit", 0, "only scan the first N pool accounts")
	supervised := flag.Bool("supervised", false, "supervised batch")
	testCursor := flag.Bool("test-cursor", false, "run one Cursor registration test")
	cursorBatch := flag.Bool("cursor-batch", false, "run Cursor binding in batch from the hotmail pool")
	cursorCount := flag.Int("cursor-count", 1, "how many Cursor accounts to bind")
	cursorPanel := flag.String("cursor-panel", "", "panel base url for cursor test")
	cursorKey := flag.String("cursor-key", "", "panel key for cursor test")
	cursorEmail := flag.String("cursor-email", "", "use a specific hotmail account for the cursor test")
	cursorProxy := flag.String("cursor-proxy", "", "proxy used by the Cursor browser (empty = use config proxy)")
	platform := flag.String("platform", "", "run platform: minimax | cursor | both")
	cursorTargetCount := flag.Int("cursor-target", 0, "cursor target count when -platform=cursor")
	testCF := flag.Bool("test-cf", false, "run one Cloudflare registration test (hotmail pool + R2)")
	cfBatch := flag.Bool("cf-batch", false, "run Cloudflare registration in batch from the hotmail pool")
	cfCount := flag.Int("cf-count", 1, "how many Cloudflare accounts to register")
	cfProxy := flag.String("cf-proxy", "", "proxy used by the CF browser (empty = use config proxy)")
	cfResume := flag.String("cf-resume", "", "resume an already registered CF account (email) and only redo the R2/payment step")
	cfFill := flag.Bool("cf-fill", false, "finish R2 for already registered CF accounts that are missing bucket/credentials")
	cfFillCount := flag.Int("cf-fill-count", 0, "how many accounts to finish (0 = all)")
	cfFillEmail := flag.String("cf-fill-email", "", "only finish this one account (email)")
	cfStudio := flag.Bool("cf-studio", false, "push all saved CF R2 accounts to the R2 Studio API")
	cfStudioBase := flag.String("cf-studio-base", "", "R2 Studio base url (override config)")
	cfStudioKey := flag.String("cf-studio-key", "", "R2 Studio api key (override config)")
	cfToken := flag.String("cf-token", "", "create a CF API token with an extra permission (e.g. Account Analytics Read) for a saved account")
	cfTokenPerm := flag.String("cf-token-perm", "Account Analytics Read", "permission name for -cf-token")
	cfR2 := flag.Bool("cf-r2", true, "enable R2 + bucket + S3 token after signup")
	outputDir := flag.String("output-dir", "", "override output dir (where cloudflare/results lives)")
	tsCheck := flag.Bool("turnstile-check", false, "run a standalone Cloudflare Turnstile self-check")
	flag.Parse()
	if *outputDir != "" {
		os.Setenv("MINIMAX_OUTPUT_DIR", *outputDir)
	}
	if *cursorProxy != "" {
		cursorBrowserProxy = *cursorProxy
	}
	if *cfProxy != "" {
		cfBrowserProxyOverride = *cfProxy
	}
	if *platform != "" {
		cliPlatform = *platform
	}
	if *cursorTargetCount > 0 {
		cliCursorCount = *cursorTargetCount
	}

	switch {
	case *cfToken != "":
		cfg := loadCLIConfig()
		cfg.applyDefaults()
		base, key := cfg.CFStudioBase, cfg.CFStudioKey
		if *cfStudioBase != "" {
			base = *cfStudioBase
		}
		if *cfStudioKey != "" {
			key = *cfStudioKey
		}
		runCLICFAnalyticsToken(*cfToken, *cfTokenPerm, base, key)
	case *cfStudio:
		cfg := loadCLIConfig()
		cfg.applyDefaults()
		base, key := cfg.CFStudioBase, cfg.CFStudioKey
		if *cfStudioBase != "" {
			base = *cfStudioBase
		}
		if *cfStudioKey != "" {
			key = *cfStudioKey
		}
		cfStudioImportBatch(cfg, base, key)
	case *cfResume != "":
		runCLICFResume(*cfResume)
	case *cfFill:
		runCLICFFill(*cfFillCount, *cfFillEmail)
	case *cursorBatch:
		runCLICursorBatch(*cursorPanel, *cursorKey, *cursorCount)
	case *testCursor:
		runCLITestCursor(*cursorPanel, *cursorKey, *cursorEmail)
	case *cfBatch:
		runCLICFBatch(*cfCount, *cfR2)
	case *testCF:
		runCLITestCF(*cfR2)
	case *importPath != "":
		runCLIImport(*importPath)
	case *preflight:
		runCLIPreflight(*workers)
	case *checkinAll:
		runCLICheckinAll()
	case *mailScan:
		runCLIMailScanFull(*mailScanWorkers, *mailScanLimit)
	case *supervised:
		if cliPlatform == "cursor" {
			runCLICursorBatch("", "", cliCursorCount)
			return
		}
		runCLISupervised(*count, *workers)
	case *batch:
		if cliPlatform == "cursor" {
			runCLICursorBatch("", "", cliCursorCount)
			return
		}
		runCLIBatch(*count, *workers)
	case *testOne:
		runCLITestOne()
	case *dumpTicket:
		runCLIDumpTicket()
	case *tsCheck:
		runCLITurnstileCheck(*cursorProxy)
	default:
		log.Fatal("没有指定要跑的动作，试试 -batch / -supervised / -test-cursor / -turnstile-check")
	}
}
