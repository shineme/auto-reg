package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/proxy"
)

// exitIPOf 查询当前代理出口的公网 IP，查不到返回空串（只用于日志展示）。
func exitIPOf(p *ProxyDialer) string {
	if p == nil || !p.Enabled() {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.ipify.org?format=json", nil)
	if err != nil {
		return ""
	}
	resp, err := p.HTTPClient(10 * time.Second).Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 512))
	if err != nil {
		return ""
	}
	var out struct {
		IP string `json:"ip"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return ""
	}
	return out.IP
}

// ProxyStyle 区分不同代理商的用户名参数体系。
type ProxyStyle int

const (
	// StyleAuto 按主机名自动识别（cliproxy.io / 711proxy.com / trustsource.live）
	StyleAuto ProxyStyle = iota
	// Style711 使用 711 参数：session-<随机> 与 sessTime-<分钟>
	Style711
	// StyleClipProxy 使用 Cliproxy 参数：sid-<随机> 与 t-<分钟>，并支持 st-<州省>
	StyleClipProxy
)

type ProxyDialer struct {
	rawURL  string
	parsed  *url.URL
	socks   proxy.Dialer
	mu      sync.Mutex
	session string
	// 节点池模式：每个节点一个出口 IP，RotateSession 时轮换到下一个节点。
	nodes   []proxyNodeSpec
	nodeIdx int
	// 代理商参数：区域轮换、sticky 会话时长（分钟）、州省、风格、是否 sticky
	regions  []string
	sessTime int
	state    string
	style    ProxyStyle
	sticky   bool
	// rotateSession=true 时忽略用户名里写死的会话标识，每次轮换都换新 IP。
	rotateSession bool
	regionIdx     int
	// directHosts：这些域名不走代理（微软登录 / Graph 等不涉风控的接口）。
	directHosts []string
}

// proxyNodeSpec 描述节点池里的一个直连节点。
type proxyNodeSpec struct {
	Scheme string // http / https / socks5
	Host   string // host:port
	User   string
	Pass   string
	SNI    string
	Name   string
}

var (
	// regionRe 匹配 region-XX（国家码）/ region-Rand（商家随机国家）。
	regionRe = regexp.MustCompile(`(?i)-region-[A-Za-z]{2,12}`)
	// Cliproxy 的会话标识参数：sid-<值>；711 的等价参数是 session-<值>
	sidRe     = regexp.MustCompile(`(?i)(-sid-[^-]+)`)
	sessionRe = regexp.MustCompile(`(?i)(-session-[^-]+)`)
	// Cliproxy 的 IP 持续时间参数：t-<分钟>
	clipTRe = regexp.MustCompile(`(?i)(-t-\d+)`)
	// 711 的 IP 持续时间参数：sessTime-<分钟>
	sessTimeRe = regexp.MustCompile(`(?i)(-sessTime-\d+)`)
	// Cliproxy 州省参数：st-<州省>
	stateRe = regexp.MustCompile(`(?i)(-st-[^-]+)`)
)

// detectProxyStyle 依据主机名猜测代理商的参数体系。
func detectProxyStyle(host string) ProxyStyle {
	h := strings.ToLower(host)
	switch {
	case strings.Contains(h, "cliproxy"), strings.Contains(h, "zooproxy"):
		return StyleClipProxy
	case strings.Contains(h, "711proxy"), strings.Contains(h, "trustsource"):
		return Style711
	default:
		return StyleAuto
	}
}

// SetOptions 配置代理商参数：
// regions 非空时每次轮换区域（如 ["JP","US"]）；sessTime 控制 sticky 时长；
// style 指定参数体系（0=自动识别）；state 为 Cliproxy 的 st-<州省>；
// sticky=false 时不追加会话参数，即 Rotating 模式（每请求换 IP）。
func (p *ProxyDialer) SetOptions(regions []string, sessTime int, style ProxyStyle, state string, sticky bool) {
	p.SetOptionsEx(regions, sessTime, style, state, sticky, false)
}

// SetOptionsEx 在 SetOptions 基础上增加 rotateSession：
// 为 true 时忽略用户名里写死的 session/sid，每次轮换都生成新会话（新出口 IP）。
func (p *ProxyDialer) SetOptionsEx(regions []string, sessTime int, style ProxyStyle, state string, sticky bool, rotateSession bool) {
	if p == nil {
		return
	}
	// 注意顺序：这里会改写已有的会话标识。
	//
	// NewProxyDialer 里已经调过一次 RotateSession，而那时 sticky 还是默认值 false，
	// 于是 session 被固化成「不带 session/sid 的裸用户名」——代理商就按
	// 「每连接换一个 IP」处理。后面再怎么开 sticky 都已经晚了，
	// 代理桥每个请求换一次出口 IP，Turnstile 一看 IP 跳变直接判死。
	//
	// 所以这里必须按新的 sticky/rotateSession 重新生成一次会话。
	needRefresh := sticky != p.sticky || rotateSession != p.rotateSession
	p.regions = regions
	if sessTime < 5 {
		sessTime = 0
	}
	if sessTime > 180 {
		sessTime = 180
	}
	p.sessTime = sessTime
	p.style = style
	p.state = strings.TrimSpace(state)
	p.sticky = sticky
	p.rotateSession = rotateSession
	if needRefresh {
		p.session = ""
		p.RotateSession()
	}
}

// SetDirectHosts 设置「这些域名不走代理」的直连名单。
//
// 微软登录 / Graph 接口是这里的关键场景：
// 住宅代理转发到 login.microsoftonline.com 时，实测约 25% 的请求
// 会返回明文 HTTP 而不是隧道，Go 的 TLS 客户端直接报
// "server gave HTTP response to HTTPS client"，取码整轮失败。
// 微软接口本身不需要换 IP（不涉及风控），直接走本机出口最稳。
func (p *ProxyDialer) SetDirectHosts(hosts []string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.directHosts = nil
	for _, h := range hosts {
		h = strings.ToLower(strings.TrimSpace(h))
		if h != "" {
			p.directHosts = append(p.directHosts, h)
		}
	}
}

// isDirectHost 判断目标主机是否在直连名单里。
func (p *ProxyDialer) isDirectHost(host string) bool {
	if p == nil {
		return false
	}
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "" {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, dh := range p.directHosts {
		if strings.EqualFold(dh, h) {
			return true
		}
	}
	return false
}

// SetPoolNodes 切换到节点池模式：每次 RotateSession 轮换到下一个节点出口。
// offset 用于让不同线程从不同节点起步，避免并发线程撞同一个出口。
func (p *ProxyDialer) SetPoolNodes(nodes []proxyNodeSpec, offset int) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.nodes = nodes
	if offset != 0 && len(nodes) > 0 {
		p.nodeIdx = ((offset % len(nodes)) + len(nodes)) % len(nodes)
	} else {
		p.nodeIdx = 0
	}
}

// PoolSize 返回当前节点池大小。
func (p *ProxyDialer) PoolSize() int {
	if p == nil {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.nodes)
}

// CurrentNodeName 返回当前使用的节点名称（便于日志定位出口）。
func (p *ProxyDialer) CurrentNodeName() string {
	if p == nil {
		return ""
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.nodes) == 0 {
		return ""
	}
	return p.nodes[p.nodeIdx%len(p.nodes)].Name
}

// CloneNewSession copies the dialer and gives it a brand-new egress session.
//
// The reference implementation (scripts/minimax-fast-batch.mjs's
// createStickyProxyBridge) starts a separate sticky proxy bridge per account,
// so each account has its own exit IP and its own cookie jar.
// The Go version used to share one dialer and one bridge across all accounts,
// which let Akamai cookies leak between accounts and got every request
// rejected with 1200063.
func (p *ProxyDialer) CloneNewSession() (*ProxyDialer, error) {
	if p == nil {
		return nil, fmt.Errorf("proxy not configured")
	}
	p.mu.Lock()
	raw := p.rawURL
	regions := append([]string(nil), p.regions...)
	sessTime := p.sessTime
	style := p.style
	state := p.state
	sticky := p.sticky
	rotateSession := p.rotateSession
	direct := append([]string(nil), p.directHosts...)
	p.mu.Unlock()

	nd, err := NewProxyDialer(raw)
	if err != nil {
		return nil, err
	}
	nd.SetOptionsEx(regions, sessTime, style, state, sticky, rotateSession)
	nd.SetDirectHosts(direct)
	// Rotate once more so the new dialer lands on a different exit IP.
	nd.RotateSession()
	return nd, nil
}

// SessionKey returns the stable identifier of the current egress session.
func (p *ProxyDialer) SessionKey() string {
	if p == nil {
		return ""
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.nodes) > 0 {
		return p.nodes[p.nodeIdx%len(p.nodes)].Name
	}
	return p.session
}

// SessionHash returns a short hash of the current egress session, used for profile dirs.
func (p *ProxyDialer) SessionHash() string {
	key := p.SessionKey()
	if key == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:4])
}

// rotateRegion 在用户名上替换或追加 711 的 region 参数。
func rotateRegion(base string, region string) string {
	if region == "" {
		return base
	}
	if m := regionRe.FindString(base); m != "" {
		return regionRe.ReplaceAllString(base, "-region-"+region)
	}
	return base + "-region-" + region
}

// atoiSafe 解析数字，失败返回 0。
func atoiSafe(s string) int {
	n := 0
	for _, r := range strings.TrimSpace(s) {
		if r < '0' || r > '9' {
			return 0
		}
		n = n*10 + int(r-'0')
	}
	return n
}

func NewProxyDialer(raw string) (*ProxyDialer, error) {
	norm, err := NormalizeProxyURL(raw)
	if err != nil {
		return nil, err
	}
	if norm == "" {
		return &ProxyDialer{}, nil
	}
	u, err := url.Parse(norm)
	if err != nil {
		return nil, err
	}
	pd := &ProxyDialer{rawURL: norm, parsed: u}
	pd.RotateSession()
	return pd, nil
}

func (p *ProxyDialer) Enabled() bool {
	if p == nil {
		return false
	}
	if p.parsed != nil {
		return true
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.nodes) > 0
}

func (p *ProxyDialer) RotateSession() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	// 节点池模式：直接轮换到下一个节点，每个节点一个出口 IP。
	if len(p.nodes) > 0 {
		p.nodeIdx = (p.nodeIdx + 1) % len(p.nodes)
		p.session = ""
		return
	}
	if p.parsed == nil || p.parsed.User == nil {
		return
	}
	base := strings.TrimSpace(p.parsed.User.Username())
	if base == "" {
		return
	}

	style := p.style
	if style == StyleAuto {
		style = detectProxyStyle(p.parsed.Hostname())
	}

	// 用户名里已经写死了会话标识（711: -session-/-sessid-，Cliproxy: -sid-）：
	// 尊重用户设置，不自动轮换。
	lower := strings.ToLower(base)
	hasFixedSession := strings.Contains(lower, "-session-") || strings.Contains(lower, "_session-") ||
		strings.Contains(lower, "-sessid-") || sidRe.MatchString(base)
	if hasFixedSession && !p.rotateSession {
		p.session = base
		return
	}
	if hasFixedSession {
		// 强制换会话：把写死的 sid / session 去掉，下面重新生成。
		base = sidRe.ReplaceAllString(base, "")
		base = sessionRe.ReplaceAllString(base, "")
		// 原来写死的时长参数先摘出来（没配 sessTime 时沿用它）。
		if m := clipTRe.FindString(base); m != "" && p.sessTime <= 0 {
			p.sessTime = atoiSafe(strings.TrimPrefix(m, "-t-"))
		}
		if m := sessTimeRe.FindString(base); m != "" && p.sessTime <= 0 {
			p.sessTime = atoiSafe(strings.TrimPrefix(m, "-sessTime-"))
		}
		base = clipTRe.ReplaceAllString(base, "")
		base = sessTimeRe.ReplaceAllString(base, "")
		base = strings.TrimSuffix(strings.TrimSpace(base), "-")
	}

	// 区域轮换（711 与 Cliproxy 参数名一致，都是 region-XX）
	if len(p.regions) > 0 {
		p.regionIdx = (p.regionIdx + 1) % len(p.regions)
		base = rotateRegion(base, p.regions[p.regionIdx])
	}

	// Rotating 模式：不带会话参数，每个请求换 IP
	if !p.sticky {
		p.session = base
		return
	}

	suffix := fmt.Sprintf("%d%d", time.Now().UnixNano(), time.Now().Unix()%997)
	switch style {
	case StyleClipProxy:
		// Cliproxy: sid-<唯一标识>，改 sid 即换 IP；t-<分钟> 为 IP 持续时间
		if p.state != "" {
			base = applyState(base, p.state)
		}
		sid := randomAlnum(8)
		session := base + "-sid-" + sid
		if p.sessTime > 0 {
			session += fmt.Sprintf("-t-%d", p.sessTime)
		}
		p.session = session
	default:
		// 711: session-<随机>，sessTime-<分钟>
		session := base + "-session-" + suffix
		if p.sessTime > 0 {
			session += fmt.Sprintf("-sessTime-%d", p.sessTime)
		}
		p.session = session
	}
}

// applyState 设置/替换 Cliproxy 的 st-<州省> 参数。
func applyState(base, state string) string {
	state = strings.TrimSpace(state)
	if state == "" {
		return base
	}
	if stateRe.MatchString(base) {
		return stateRe.ReplaceAllString(base, "-st-"+state)
	}
	return base + "-st-" + state
}

func (p *ProxyDialer) stickyUser() string {
	if p == nil || p.parsed == nil || p.parsed.User == nil {
		return ""
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.session == "" {
		// 关键：用户名里没写死会话标识时，必须自己生成一个 sticky 会话。
		//
		// 之前这里直接回原始用户名，而 711 / Cliproxy 的原始用户名
		// 常常不带 session / sid 参数 —— 代理商就按「每连接换一个 IP」处理。
		// 表现是代理桥每请求换一次出口 IP，而 Cloudflare 的 Turnstile
		// 要求挑战页、api.js、iframe 全部来自同一个 IP，
		// 一旦发现 IP 跳变就直接判 “Unable to verify the user is human”。
		base := p.parsed.User.Username()
		if base == "" {
			return ""
		}
		if !p.sticky {
			return base
		}
		style := p.style
		if style == StyleAuto {
			style = detectProxyStyle(p.parsed.Hostname())
		}
		switch style {
		case StyleClipProxy:
			sid := randomAlnum(8)
			s := base + "-sid-" + sid
			if p.sessTime > 0 {
				s += fmt.Sprintf("-t-%d", p.sessTime)
			}
			p.session = s
			return s
		default:
			s := base + "-session-" + randomAlnum(10)
			if p.sessTime > 0 {
				s += fmt.Sprintf("-sessTime-%d", p.sessTime)
			}
			p.session = s
			return s
		}
	}
	return p.session
}

// proxyTarget 描述当前拨号目标（节点池模式取当前节点，否则取基础地址 + 会话用户）。
type proxyTarget struct {
	scheme string
	host   string
	user   string
	pass   string
	sni    string
}

func (p *ProxyDialer) currentTarget() proxyTarget {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.nodes) > 0 {
		n := p.nodes[p.nodeIdx%len(p.nodes)]
		return proxyTarget{scheme: n.Scheme, host: n.Host, user: n.User, pass: n.Pass, sni: n.SNI}
	}
	t := proxyTarget{scheme: "http"}
	if p.parsed != nil {
		t.scheme = strings.ToLower(p.parsed.Scheme)
		t.host = p.parsed.Host
		if p.parsed.User != nil {
			t.user = p.parsed.User.Username()
			t.pass, _ = p.parsed.User.Password()
		}
	}
	// 会话标识：优先用已生成的 sticky 会话。
	//
	// 没有会话标识、但配置了 sticky 时，自己生成一个。
	// 少了这一步，代理商会按「每连接换 IP」处理，
	// 而 Turnstile 要求整个挑战流程用同一个出口 IP，IP 一跳就判死。
	if p.session != "" {
		t.user = p.session
	} else if p.sticky && t.user != "" {
		base := t.user
		style := p.style
		if style == StyleAuto {
			style = detectProxyStyle(p.parsed.Hostname())
		}
		switch style {
		case StyleClipProxy:
			t.user = base + "-sid-" + randomAlnum(8)
			if p.sessTime > 0 {
				t.user += fmt.Sprintf("-t-%d", p.sessTime)
			}
		default:
			t.user = base + "-session-" + randomAlnum(10)
			if p.sessTime > 0 {
				t.user += fmt.Sprintf("-sessTime-%d", p.sessTime)
			}
		}
		p.session = t.user
	}
	return t
}

func (p *ProxyDialer) auth() *proxy.Auth {
	t := p.currentTarget()
	if t.user == "" {
		return nil
	}
	return &proxy.Auth{User: t.user, Password: t.pass}
}

// socks5Dial 走 SOCKS5 代理建立连接，域名交给代理端解析。
//
// 关键点：ATYP 用 0x03（DOMAINNAME），把 host:port 原样传过去，
// 不在本地做 DNS 解析。本地解析会踩两个坑：
//  1. 只有 AAAA 记录的域名（Turnstile 的 brunhild.challenges.cloudflare.com 就是）
//     会被解析成 IPv6，没有 IPv6 路由的机器直接连不上；
//  2. 本地 DNS 被污染/劫持时，拿到的是错误 IP。
//
// 交给代理端解析（代理在海外，用它自己的 DNS）两个问题都绕开了。
func socks5Dial(ctx context.Context, proxyAddr, user, pass, target string) (net.Conn, error) {
	host, portStr, err := net.SplitHostPort(target)
	if err != nil {
		return nil, fmt.Errorf("目标地址不合法 %q: %w", target, err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return nil, fmt.Errorf("目标端口不合法 %q: %w", portStr, err)
	}

	d := &net.Dialer{Timeout: 15 * time.Second}
	conn, err := d.DialContext(ctx, "tcp", proxyAddr)
	if err != nil {
		return nil, fmt.Errorf("连 SOCKS5 代理失败: %w", err)
	}
	// 握手 + 请求的读写要用 deadline，别让它无限挂着。
	deadline := time.Now().Add(20 * time.Second)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	_ = conn.SetDeadline(deadline)

	if err := socks5Handshake(conn, user, pass); err != nil {
		_ = conn.Close()
		return nil, err
	}
	// CONNECT 请求：ATYP=0x03（域名），由代理端解析。
	req := []byte{0x05, 0x01, 0x00}
	if ip := net.ParseIP(host); ip != nil {
		if v4 := ip.To4(); v4 != nil {
			req = append(req, 0x01)
			req = append(req, v4...)
		} else {
			req = append(req, 0x04)
			req = append(req, ip.To16()...)
		}
	} else {
		if len(host) > 255 {
			_ = conn.Close()
			return nil, fmt.Errorf("域名过长: %q", host)
		}
		req = append(req, 0x03, byte(len(host)))
		req = append(req, []byte(host)...)
	}
	req = append(req, byte(port>>8), byte(port))
	if _, err := conn.Write(req); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("发 SOCKS5 CONNECT 失败: %w", err)
	}

	// 读响应：VER REP RSV ATYP BND.ADDR BND.PORT
	head := make([]byte, 4)
	if _, err := io.ReadFull(conn, head); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("读 SOCKS5 响应头失败: %w", err)
	}
	if head[0] != 0x05 {
		_ = conn.Close()
		return nil, fmt.Errorf("SOCKS5 响应版本不对: %d", head[0])
	}
	if head[1] != 0x00 {
		_ = conn.Close()
		return nil, fmt.Errorf("SOCKS5 连接被拒: %s", socks5Reason(head[1]))
	}
	// 跳过绑定的地址
	switch head[3] {
	case 0x01:
		if _, err := io.ReadFull(conn, make([]byte, 4)); err != nil {
			_ = conn.Close()
			return nil, err
		}
	case 0x04:
		if _, err := io.ReadFull(conn, make([]byte, 16)); err != nil {
			_ = conn.Close()
			return nil, err
		}
	case 0x03:
		l := make([]byte, 1)
		if _, err := io.ReadFull(conn, l); err != nil {
			_ = conn.Close()
			return nil, err
		}
		if _, err := io.ReadFull(conn, make([]byte, int(l[0]))); err != nil {
			_ = conn.Close()
			return nil, err
		}
	}
	if _, err := io.ReadFull(conn, make([]byte, 2)); err != nil {
		_ = conn.Close()
		return nil, err
	}
	// 连接建立成功，deadline 交还给调用方按需设置。
	_ = conn.SetDeadline(time.Time{})
	return conn, nil
}

// socks5Handshake 做 SOCKS5 鉴权协商（支持无认证 / 用户名密码）。
func socks5Handshake(conn net.Conn, user, pass string) error {
	methods := []byte{0x00}
	if user != "" {
		methods = append(methods, 0x02)
	}
	greeting := append([]byte{0x05, byte(len(methods))}, methods...)
	if _, err := conn.Write(greeting); err != nil {
		return fmt.Errorf("发 SOCKS5 问候失败: %w", err)
	}
	reply := make([]byte, 2)
	if _, err := io.ReadFull(conn, reply); err != nil {
		return fmt.Errorf("读 SOCKS5 问候响应失败: %w", err)
	}
	if reply[0] != 0x05 {
		return fmt.Errorf("SOCKS5 版本不对: %d", reply[0])
	}
	switch reply[1] {
	case 0x00:
		return nil
	case 0x02:
		if user == "" {
			return fmt.Errorf("SOCKS5 代理要账号密码，但没配")
		}
		if len(user) > 255 || len(pass) > 255 {
			return fmt.Errorf("SOCKS5 账号或密码过长")
		}
		authMsg := []byte{0x01, byte(len(user))}
		authMsg = append(authMsg, []byte(user)...)
		authMsg = append(authMsg, byte(len(pass)))
		authMsg = append(authMsg, []byte(pass)...)
		if _, err := conn.Write(authMsg); err != nil {
			return fmt.Errorf("发 SOCKS5 鉴权失败: %w", err)
		}
		ar := make([]byte, 2)
		if _, err := io.ReadFull(conn, ar); err != nil {
			return fmt.Errorf("读 SOCKS5 鉴权响应失败: %w", err)
		}
		if ar[1] != 0x00 {
			return fmt.Errorf("SOCKS5 账号密码被拒")
		}
		return nil
	default:
		return fmt.Errorf("SOCKS5 代理不支持的鉴权方式: %d", reply[1])
	}
}

func socks5Reason(code byte) string {
	switch code {
	case 0x01:
		return "通用失败"
	case 0x02:
		return "规则不允许"
	case 0x03:
		return "网络不可达"
	case 0x04:
		return "主机不可达"
	case 0x05:
		return "连接被拒"
	case 0x06:
		return "TTL 超时"
	case 0x07:
		return "不支持的命令"
	case 0x08:
		return "不支持的地址类型"
	default:
		return fmt.Sprintf("未知错误 %d", code)
	}
}

func (p *ProxyDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	if p == nil {
		return (&net.Dialer{Timeout: 15 * time.Second}).DialContext(ctx, network, addr)
	}
	// 直连名单里的域名（微软登录 / Graph 等）不走代理：
	// 住宅代理转发过去会有相当比例的请求返回明文 HTTP，
	// TLS 客户端直接失败，而且这些接口本来就不涉及风控。
	if host, _, err := net.SplitHostPort(addr); err == nil && p.isDirectHost(host) {
		return (&net.Dialer{Timeout: 15 * time.Second}).DialContext(ctx, network, addr)
	}
	t := p.currentTarget()
	if t.host == "" {
		return (&net.Dialer{Timeout: 15 * time.Second}).DialContext(ctx, network, addr)
	}
	if strings.HasPrefix(t.scheme, "socks5") {
		var lastErr error
		for attempt := 0; attempt < 3; attempt++ {
			// 域名原样交给代理端解析（ATYP=3）。
			// 之前用 x/net/proxy 的 SOCKS5，它是本地先解析再把 IP 交给代理：
			// 像 brunhild.challenges.cloudflare.com 这种只有 AAAA 记录的域名
			// （Turnstile 的 challenge 域名就是）会被解析成 IPv6，
			// 服务器上没有 IPv6 路由 → 连接直接失败 →
			// 人机验证脚本加载不了，页面就一直停在“请手动完成人机验证”。
			c, err := socks5Dial(ctx, t.host, t.user, t.pass, addr)
			if err == nil {
				return c, nil
			}
			lastErr = err
			time.Sleep(250 * time.Millisecond)
		}
		return nil, lastErr
	}
	// HTTP/HTTPS CONNECT tunnel
	var conn net.Conn
	var err error
	if strings.EqualFold(t.scheme, "https") {
		sni := t.sni
		if sni == "" {
			sni = hostOnly(t.host)
		}
		conn, err = tls.DialWithDialer(&net.Dialer{Timeout: 15 * time.Second}, "tcp", t.host,
			&tls.Config{InsecureSkipVerify: true, ServerName: sni})
	} else {
		conn, err = (&net.Dialer{Timeout: 15 * time.Second}).DialContext(ctx, "tcp", t.host)
	}
	if err != nil {
		return nil, err
	}
	req := fmt.Sprintf("CONNECT %s HTTP/1.1\r\nHost: %s\r\n", addr, addr)
	if t.user != "" {
		cred := base64.StdEncoding.EncodeToString([]byte(t.user + ":" + t.pass))
		req += "Proxy-Authorization: Basic " + cred + "\r\n"
	}
	req += "\r\n"
	if _, err := conn.Write([]byte(req)); err != nil {
		_ = conn.Close()
		return nil, err
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		_ = conn.Close()
		return nil, fmt.Errorf("HTTP CONNECT 代理返回 %d", resp.StatusCode)
	}
	return conn, nil
}

// hostOnly 从 host:port 中取出主机名。
func hostOnly(hostport string) string {
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		return h
	}
	return hostport
}

func (p *ProxyDialer) HTTPClient(timeout time.Duration) *http.Client {
	tr := &http.Transport{
		DialContext:           p.DialContext,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: timeout,
		// 只要设置了 DialContext，Go 默认会把 HTTP/2 关掉，
		// 协议请求就变成 HTTP/1.1 —— 而真实浏览器（也就是出票的那个 Chrome）
		// 走的是 HTTP/2。协议版本本身就是一个指纹特征，这里对齐。
		ForceAttemptHTTP2: true,
	}
	return &http.Client{Transport: tr, Timeout: timeout}
}

// HTTPClientViaBridge forces all HTTPS requests through a local unauthenticated HTTP CONNECT bridge.
// Chrome and protocol traffic then share the exact same sticky upstream session.
func (p *ProxyDialer) HTTPClientViaBridge(bridgeURL string, timeout time.Duration) *http.Client {
	if strings.TrimSpace(bridgeURL) == "" {
		return p.HTTPClient(timeout)
	}
	proxyURL, err := url.Parse(bridgeURL)
	if err != nil {
		return p.HTTPClient(timeout)
	}
	tr := &http.Transport{
		Proxy:                 http.ProxyURL(proxyURL),
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: timeout,
		ForceAttemptHTTP2:     true,
	}
	return &http.Client{Transport: tr, Timeout: timeout}
}

// LocalHTTPBridge exposes a local unauthenticated HTTP proxy for Chrome CDP when upstream proxy requires auth/socks5.
type LocalHTTPBridge struct {
	listener net.Listener
	dialer   *ProxyDialer
	mu       sync.Mutex
	closed   bool
	// addr 是这个桥对外的本地地址（http://127.0.0.1:port）。
	addr string
}

// bridgeURLOf 返回桥的本地地址；桥为空时返回空串。
func bridgeURLOf(b *LocalHTTPBridge) string {
	if b == nil {
		return ""
	}
	return b.addr
}

func StartLocalHTTPBridge(upstreamRaw string) (*LocalHTTPBridge, string, error) {
	pd, err := NewProxyDialer(upstreamRaw)
	if err != nil {
		return nil, "", err
	}
	if !pd.Enabled() {
		return nil, "", nil
	}
	return StartLocalHTTPBridgeWithDialer(pd)
}

func StartLocalHTTPBridgeWithDialer(pd *ProxyDialer) (*LocalHTTPBridge, string, error) {
	if pd == nil || !pd.Enabled() {
		return nil, "", nil
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, "", err
	}
	addr := "http://" + ln.Addr().String()
	b := &LocalHTTPBridge{listener: ln, dialer: pd, addr: addr}
	go b.serve()
	return b, addr, nil
}

func (b *LocalHTTPBridge) Close() error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	b.closed = true
	b.mu.Unlock()
	return b.listener.Close()
}

func (b *LocalHTTPBridge) serve() {
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodConnect {
				targetConn, err := b.dialer.DialContext(r.Context(), "tcp", r.Host)
				if err != nil {
					http.Error(w, err.Error(), http.StatusBadGateway)
					return
				}
				hj, ok := w.(http.Hijacker)
				if !ok {
					_ = targetConn.Close()
					http.Error(w, "hijack unsupported", http.StatusInternalServerError)
					return
				}
				clientConn, _, err := hj.Hijack()
				if err != nil {
					_ = targetConn.Close()
					return
				}
				_, _ = clientConn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
				go func() {
					_, _ = io.Copy(targetConn, clientConn)
					_ = targetConn.Close()
				}()
				go func() {
					_, _ = io.Copy(clientConn, targetConn)
					_ = clientConn.Close()
				}()
				return
			}
			outReq := r.Clone(r.Context())
			outReq.RequestURI = ""
			client := b.dialer.HTTPClient(25 * time.Second)
			resp, err := client.Do(outReq)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
			defer resp.Body.Close()
			for k, vv := range resp.Header {
				for _, v := range vv {
					w.Header().Add(k, v)
				}
			}
			w.WriteHeader(resp.StatusCode)
			_, _ = io.Copy(w, resp.Body)
		}),
	}
	_ = srv.Serve(b.listener)
}
