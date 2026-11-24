package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

type Config struct {
	PanelBase               string   `json:"panelBase"`
	PanelKey                string   `json:"panelKey"`
	Panel2Base              string   `json:"panel2Base"`
	Panel2Key               string   `json:"panel2Key"`
	MailMode                string   `json:"mailMode"`
	MailDomain              string   `json:"mailDomain"`
	MailPrefix              string   `json:"mailPrefix"`
	ImapHost                string   `json:"imapHost"`
	ImapPort                int      `json:"imapPort"`
	ImapUser                string   `json:"imapUser"`
	ImapPassword            string   `json:"imapPassword"`
	HotmailRaw              string   `json:"hotmailRaw"`
	HotmailPool             string   `json:"hotmailPool"`
	HotmailPreflightWorkers int      `json:"hotmailPreflightWorkers"`
	ProxyURL                string   `json:"proxyUrl"`
	CursorProxy             string   `json:"cursorProxy,omitempty"`
	ProxyDirectHosts        []string `json:"proxyDirectHosts"`
	ProxyRegionRotate       string   `json:"proxyRegionRotate"`
	ProxySessTime           int      `json:"proxySessTime"`
	// ProxyStyle: auto / 711 / clipproxy —— 决定 sticky 会话参数的拼装方式。
	ProxyStyle string `json:"proxyStyle"`
	// ProxyState: Cliproxy 的州省参数（st-Louisiana 等），留空=不限。
	ProxyState string `json:"proxyState"`
	// ProxySticky: nil 或 true=sticky 会话；false=Rotating（每请求换 IP）。
	ProxySticky *bool `json:"proxySticky,omitempty"`
	// ProxyRotateSession: 忽略代理地址里写死的 session/sid，每次轮换都换新出口 IP。
	ProxyRotateSession bool `json:"proxyRotateSession,omitempty"`
	// ProxySubscriptionURL: 订阅地址（Clash YAML / base64 链接列表均可）。
	ProxySubscriptionURL string `json:"proxySubscriptionUrl"`
	// ProxyPoolFile: 节点池本地文件路径，留空=输出目录/proxy-pool.json。
	ProxyPoolFile string `json:"proxyPoolFile"`
	// ProxyPoolUse: 开启后用节点池的存活节点替代固定代理地址。
	ProxyPoolUse bool `json:"proxyPoolUse"`
	// ProxyPoolWorkers: 节点测活并发数。
	ProxyPoolWorkers int `json:"proxyPoolWorkers"`
	// ProxyPoolCheckURL: 测活用的出口 IP 回显地址。
	ProxyPoolCheckURL string `json:"proxyPoolCheckUrl"`
	// ProxyLocalPorts: 本地代理端口池（如 sing-box 的 18001-18165），每个端口一个出口 IP。
	ProxyLocalPorts   string `json:"proxyLocalPorts"`
	TicketMode        string `json:"ticketMode"` // "cdp" or "external"
	ExternalTicketURL string `json:"externalTicketUrl"`
	// TicketWarmProfile: 取票 Chrome 复用同一个 profile 目录。
	//
	// reCAPTCHA Enterprise / Akamai 会给「全新浏览器环境」打低分，
	// 每次新建 profile 就等于每次换新环境，票据到了服务端被判 1200063。
	// 参考实现（scripts/minimax-fast-batch.mjs）用的就是持久 profile。
	TicketWarmProfile bool `json:"ticketWarmProfile"`
	Count             int  `json:"count"`
	Workers           int  `json:"workers"`
	// PlatformMode: minimax / cursor / both —— 决定批量任务跑哪个平台。
	PlatformMode string `json:"platformMode"`
	// CursorCount: cursor 模式（或 both 模式）下目标绑定成功的 Cursor 账号数。
	CursorCount int `json:"cursorCount"`
	// CursorWorkers: Cursor 绑定的并发线程数，0 = 每个面板一个线程。
	// 同一面板并发多个线程会互相抢占 user_code，建议不超过面板数。
	CursorWorkers int `json:"cursorWorkers"`
	// CFCount: cloudflare 模式下目标注册成功的 Cloudflare 账号数。
	CFCount int `json:"cfCount"`
	// CFStudioBase / CFStudioKey: R2 Studio 入库地址与 r2s_ key（可选，留空不入库）。
	CFStudioBase string `json:"cfStudioBase,omitempty"`
	CFStudioKey  string `json:"cfStudioKey,omitempty"`
	// CFBindCard: Cloudflare 开通 R2 时是否顺便绑卡（尽力而为，失败不阻断）。
	CFBindCard bool `json:"cfBindCard,omitempty"`
	// CFCard*：绑卡用的卡信息（一次性填写，保存在本地配置里）。
	CFCardNumber        string `json:"cfCardNumber,omitempty"`
	CFCardExpiry        string `json:"cfCardExpiry,omitempty"`
	CFCardCVC           string `json:"cfCardCvc,omitempty"`
	CFCardName          string `json:"cfCardName,omitempty"`
	CFCardAddress1      string `json:"cfCardAddress1,omitempty"`
	CFCardCity          string `json:"cfCardCity,omitempty"`
	CFCardState         string `json:"cfCardState,omitempty"`
	CFCardZip           string `json:"cfCardZip,omitempty"`
	CaptchaDirect       bool   `json:"captchaDirect"`
	MailViaProxy        bool   `json:"mailViaProxy"`
	SigninAfterRegister bool   `json:"signinAfterRegister"`
	TimezoneID          string `json:"timezoneId"`
	ChromePath          string `json:"chromePath"`
	OutputDir           string `json:"outputDir"`
	SignatureSalt       string `json:"signatureSalt"`
	YySuffix            string `json:"yySuffix"`
	RecaptchaSiteKey    string `json:"recaptchaSiteKey"`
	// FixedPassword 留空=随机强密码；填了则所有账号强制用该固定密码（用于排查 1200058 强度/残留问题）。
	FixedPassword string `json:"fixedPassword"`
}

func DefaultConfig() Config {
	workspace := detectWorkspace()
	return Config{
		PanelBase:               "https://web.open-traffic.com",
		MailMode:                "hotmail",
		MailDomain:              "iffjewelry.com",
		MailPrefix:              "mm",
		ImapHost:                "imap.yeah.net",
		ImapPort:                993,
		ImapUser:                "clover52@yeah.net",
		HotmailPool:             filepath.Join(workspace, "artifacts", "go-protocol", "hotmail-pool.json"),
		HotmailPreflightWorkers: 8,
		ProxyURL:                "",
		// 面板自身走直连：住宅代理节点访问 panel 域名经常被对端网关判 502，
		// 而面板只需要「能连上」，不需要和注册流量同出口。
		ProxyDirectHosts:        []string{"localhost", "127.0.0.1", "::1", "web.open-traffic.com", "token.shortxmax.com"},
		TicketMode:              "cdp",
		ExternalTicketURL:       "",
		TicketWarmProfile:       true,
		Count:                   200,
		Workers:                 1,
		CaptchaDirect:           false,
		SigninAfterRegister:     true,
		TimezoneID:              "Asia/Shanghai",
		ChromePath:              `C:\Program Files\Google\Chrome\Application\chrome.exe`,
		OutputDir:               filepath.Join(workspace, "artifacts", "go-protocol"),
		SignatureSalt:           os.Getenv("MINIMAX_SIGNATURE_SALT"),
		YySuffix:                os.Getenv("MINIMAX_YY_SUFFIX"),
		RecaptchaSiteKey:        os.Getenv("MINIMAX_RECAPTCHA_SITE_KEY"),
	}
}

func detectWorkspace() string {
	cwd, err := os.Getwd()
	if err != nil {
		return "."
	}
	for candidate := cwd; ; candidate = filepath.Dir(candidate) {
		if _, err := os.Stat(filepath.Join(candidate, "PROTOCOL.md")); err == nil {
			return candidate
		}
		parent := filepath.Dir(candidate)
		if parent == candidate {
			return cwd
		}
	}
}

func configPath() (string, error) {
	root, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(root, "minimax-go-protocol", "config.json"), nil
}

func LoadConfig() (Config, error) {
	cfg := DefaultConfig()
	path, err := configPath()
	if err != nil {
		return cfg, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		cfg.applyDefaults()
		return cfg, nil
	}
	if err != nil {
		return cfg, err
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return cfg, err
	}
	cfg.applyDefaults()
	return cfg, nil
}

func SaveConfig(cfg Config) error {
	cfg.applyDefaults()
	path, err := configPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}

func (cfg *Config) applyDefaults() {
	d := DefaultConfig()
	if strings.TrimSpace(cfg.PanelBase) == "" {
		cfg.PanelBase = d.PanelBase
	}
	cfg.MailMode = strings.ToLower(strings.TrimSpace(cfg.MailMode))
	if cfg.MailMode != "hotmail" && cfg.MailMode != "hotmail-graph" {
		cfg.MailMode = "imap"
	} else {
		cfg.MailMode = "hotmail"
	}
	if strings.TrimSpace(cfg.MailDomain) == "" {
		cfg.MailDomain = d.MailDomain
	}
	if strings.TrimSpace(cfg.MailPrefix) == "" {
		cfg.MailPrefix = d.MailPrefix
	}
	if strings.TrimSpace(cfg.ImapHost) == "" {
		cfg.ImapHost = d.ImapHost
	}
	if cfg.ImapPort <= 0 {
		cfg.ImapPort = d.ImapPort
	}
	if strings.TrimSpace(cfg.OutputDir) == "" {
		cfg.OutputDir = d.OutputDir
	}
	// 环境变量优先：命令行跑单个动作时不用改配置文件就能指到别的产物目录。
	if v := strings.TrimSpace(os.Getenv("MINIMAX_OUTPUT_DIR")); v != "" {
		cfg.OutputDir = v
	}
	// MINIMAX_PROXY_URL 显式覆盖代理地址；设成空串表示强制直连（走本机真实 IP）。
	// 用来在同一台机器上做「真实 IP vs 代理 IP」对照验证，不用来回改配置文件。
	if v, ok := os.LookupEnv("MINIMAX_PROXY_URL"); ok {
		cfg.ProxyURL = strings.TrimSpace(v)
		if cfg.ProxyURL == "" {
			cfg.ProxyPoolUse = false
		}
	}
	if strings.TrimSpace(cfg.HotmailPool) == "" {
		cfg.HotmailPool = filepath.Join(cfg.OutputDir, "hotmail-pool.json")
	}
	// MINIMAX_HOTMAIL_POOL 覆盖号池文件。
	// 调试 / 并行实验时用独立号池，避免和正在跑的批量互相覆盖号池文件。
	if v := strings.TrimSpace(os.Getenv("MINIMAX_HOTMAIL_POOL")); v != "" {
		cfg.HotmailPool = v
	}
	if cfg.HotmailPreflightWorkers <= 0 {
		cfg.HotmailPreflightWorkers = d.HotmailPreflightWorkers
	}
	if cfg.HotmailPreflightWorkers > 32 {
		cfg.HotmailPreflightWorkers = 32
	}
	if cfg.Count <= 0 {
		cfg.Count = d.Count
	}
	if cfg.Workers <= 0 {
		cfg.Workers = d.Workers
	}
	if cfg.Workers > 16 {
		cfg.Workers = 16
	}
	if strings.TrimSpace(cfg.ChromePath) == "" {
		cfg.ChromePath = d.ChromePath
	}
	if strings.TrimSpace(cfg.TimezoneID) == "" {
		cfg.TimezoneID = d.TimezoneID
	}
	if strings.TrimSpace(cfg.FixedPassword) == "" {
		cfg.FixedPassword = os.Getenv("MINIMAX_FIXED_PASSWORD")
	}
	cfg.TicketMode = strings.ToLower(strings.TrimSpace(cfg.TicketMode))
	if cfg.TicketMode != "external" {
		cfg.TicketMode = "cdp"
	}
	if strings.TrimSpace(cfg.SignatureSalt) == "" {
		cfg.SignatureSalt = os.Getenv("MINIMAX_SIGNATURE_SALT")
	}
	if strings.TrimSpace(cfg.YySuffix) == "" {
		cfg.YySuffix = os.Getenv("MINIMAX_YY_SUFFIX")
	}
	if strings.TrimSpace(cfg.RecaptchaSiteKey) == "" {
		cfg.RecaptchaSiteKey = os.Getenv("MINIMAX_RECAPTCHA_SITE_KEY")
	}
	cfg.ProxyPoolFile = strings.TrimSpace(cfg.ProxyPoolFile)
	cfg.ProxySubscriptionURL = normalizeSubscriptionURLs(cfg.ProxySubscriptionURL)
	cfg.PlatformMode = normalizePlatformMode(cfg.PlatformMode)
	if cfg.CursorCount <= 0 {
		cfg.CursorCount = 10
	}
	if cfg.CFCount <= 0 {
		cfg.CFCount = 1
	}

	if cfg.ProxyPoolWorkers <= 0 {
		cfg.ProxyPoolWorkers = 16
	}
	if cfg.ProxyPoolWorkers > 64 {
		cfg.ProxyPoolWorkers = 64
	}
	if strings.TrimSpace(cfg.ProxyPoolCheckURL) == "" {
		cfg.ProxyPoolCheckURL = "https://api.ipify.org?format=json"
	}
	if cfg.ProxyDirectHosts == nil {
		cfg.ProxyDirectHosts = d.ProxyDirectHosts
	}
	// 微软登录 / Graph 永远直连。
	//
	// 这两个接口不涉及风控（用 refresh_token 换 access_token），
	// 但住宅代理转发过去会有相当比例的请求返回明文 HTTP 而不是隧道，
	// Go 的 TLS 客户端直接报 "server gave HTTP response to HTTPS client"，
	// 取码整轮失败。强制直连最稳。
	cfg.ProxyDirectHosts = appendUniqueHost(cfg.ProxyDirectHosts,
		"login.microsoftonline.com", "graph.microsoft.com")
}

// appendUniqueHost 往直连名单里补域名（已存在则跳过）。
func appendUniqueHost(hosts []string, extra ...string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(hosts)+len(extra))
	for _, h := range hosts {
		h = strings.ToLower(strings.TrimSpace(h))
		if h == "" || seen[h] {
			continue
		}
		seen[h] = true
		out = append(out, h)
	}
	for _, h := range extra {
		h = strings.ToLower(strings.TrimSpace(h))
		if h == "" || seen[h] {
			continue
		}
		seen[h] = true
		out = append(out, h)
	}
	return out
}

// normalizeSubscriptionURLs 允许同时填多个订阅地址（换行/逗号/分号分隔），统一存成多行文本。
func normalizeSubscriptionURLs(raw string) string {
	return strings.Join(splitSubscriptionURLs(raw), "\n")
}

// normalizePlatformMode 归一化运行平台模式：minimax / cursor / both。
func normalizePlatformMode(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "cursor":
		return "cursor"
	case "cloudflare", "cf", "r2":
		return "cloudflare"
	case "both":
		return "both"
	default:
		return "minimax"
	}
}

// RunMiniMax 是否需要跑 MiniMax 注册任务。
func (cfg Config) RunMiniMax() bool {
	m := normalizePlatformMode(cfg.PlatformMode)
	return m == "minimax" || m == "both"
}

// RunCursor 是否需要跑 Cursor 绑定任务。
func (cfg Config) RunCursor() bool {
	m := normalizePlatformMode(cfg.PlatformMode)
	return m == "cursor" || m == "both"
}

// RunCloudflare 是否需要跑 Cloudflare 注册任务。
func (cfg Config) RunCloudflare() bool {
	m := normalizePlatformMode(cfg.PlatformMode)
	return m == "cloudflare"
}

// PlatformModeLabel 返回运行平台的中文标签。
func (cfg Config) PlatformModeLabel() string {
	switch normalizePlatformMode(cfg.PlatformMode) {
	case "cursor":
		return "仅 Cursor"
	case "cloudflare":
		return "仅 Cloudflare + R2"
	case "both":
		return "MiniMax + Cursor"
	default:
		return "仅 MiniMax"
	}
}

// splitSubscriptionURLs 拆分多个订阅地址并去重（保序）。
func splitSubscriptionURLs(raw string) []string {
	parts := strings.FieldsFunc(raw, func(r rune) bool {
		switch r {
		case '\n', '\r', ',', ';', '\t', ' ':
			return true
		}
		return false
	})
	seen := map[string]bool{}
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		u := strings.TrimSpace(p)
		if u == "" || seen[u] {
			continue
		}
		seen[u] = true
		out = append(out, u)
	}
	return out
}

func (cfg Config) Validate() error {
	if strings.TrimSpace(cfg.PanelBase) == "" {
		return errors.New("面板地址不能为空")
	}
	if _, err := url.Parse(cfg.PanelBase); err != nil {
		return fmt.Errorf("面板地址无效: %w", err)
	}
	if strings.TrimSpace(cfg.PanelKey) == "" {
		return errors.New("面板密钥不能为空")
	}
	if strings.TrimSpace(cfg.SignatureSalt) == "" {
		return errors.New("MINIMAX_SIGNATURE_SALT 不能为空")
	}
	if strings.TrimSpace(cfg.YySuffix) == "" {
		return errors.New("MINIMAX_YY_SUFFIX 不能为空")
	}
	if cfg.TicketMode == "cdp" && strings.TrimSpace(cfg.RecaptchaSiteKey) == "" {
		return errors.New("MINIMAX_RECAPTCHA_SITE_KEY 不能为空")
	}
	if cfg.TicketMode == "external" && strings.TrimSpace(cfg.ExternalTicketURL) == "" {
		return errors.New("外部票据接口 URL 不能为空")
	}
	if cfg.MailMode == "imap" {
		if strings.TrimSpace(cfg.MailDomain) == "" || strings.TrimSpace(cfg.ImapHost) == "" || strings.TrimSpace(cfg.ImapUser) == "" || strings.TrimSpace(cfg.ImapPassword) == "" {
			return errors.New("IMAP 模式下域名、主机、用户名、授权码均不能为空")
		}
	}
	if _, err := NormalizeProxyURL(cfg.ProxyURL); err != nil {
		return err
	}
	if cfg.Count < 1 || cfg.Count > 5000 {
		return errors.New("目标数量必须在 1 到 5000 之间")
	}
	return nil
}

// parseProxyStyle 把配置里的风格名解析为枚举。
func parseProxyStyle(name string) ProxyStyle {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "711":
		return Style711
	case "clipproxy":
		return StyleClipProxy
	case "zooproxy", "zoo":
		// zooproxy 用的是与 cliproxy 一样的 sid- / t- / region- 参数体系。
		return StyleClipProxy
	default:
		return StyleAuto
	}
}

// StickyEnabled 返回是否启用 sticky 会话（默认启用）。
func (cfg Config) StickyEnabled() bool {
	if cfg.ProxySticky == nil {
		return true
	}
	return *cfg.ProxySticky
}

// splitRegions 解析逗号分隔的区域列表（如 "JP,US,GB"）。
func splitRegions(raw string) []string {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.ToUpper(strings.TrimSpace(p))
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

var (
	escapedColon    = regexp.MustCompile(`\\:`)
	compactProxyURL = regexp.MustCompile(`(?i)^([a-z][a-z0-9+.-]*)://([^:/@?#]+):(.+):([^:/@?#]+):(\d+)([/?#].*)?$`)
)

func expandCompactProxyURL(value string) string {
	match := compactProxyURL.FindStringSubmatch(value)
	if match == nil {
		return value
	}
	userInfo := url.UserPassword(match[2], match[3]).String()
	return fmt.Sprintf("%s://%s@%s:%s%s", match[1], userInfo, match[4], match[5], match[6])
}

func NormalizeProxyURL(raw string) (string, error) {
	value := escapedColon.ReplaceAllString(strings.TrimSpace(raw), ":")
	value = expandCompactProxyURL(value)
	if value == "" {
		return "", nil
	}
	parsed, err := url.Parse(value)
	if err != nil {
		return "", fmt.Errorf("代理地址无效: %w", err)
	}
	switch strings.ToLower(parsed.Scheme) {
	case "http", "https", "socks5", "socks5h":
	default:
		return "", errors.New("代理仅支持 http、https、socks5、socks5h")
	}
	if parsed.Hostname() == "" || parsed.Port() == "" {
		return "", errors.New("代理地址必须包含主机和端口")
	}
	return parsed.String(), nil
}
