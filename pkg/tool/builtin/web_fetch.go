package toolbuiltin

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/text/encoding/ianaindex"

	"github.com/lzq70112/agentsdk-go/pkg/sandbox"
	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

const (
	webFetchCacheTTL     = 15 * time.Minute
	webFetchMaxBodyBytes = 5 * 1024 * 1024 // 5 MiB
	webFetchTimeout      = 30 * time.Second
	webFetchMaxRedirects = 5
)

// WebFetchOptions 是 WebFetchTool 的可调参数（零值 = 官方默认语义）。
type WebFetchOptions struct {
	// MaxRedirects 是最大重定向次数，0 表示默认 5。
	MaxRedirects int
	// MaxBodyBytes 是响应正文上限，0 表示默认 5 MiB。
	MaxBodyBytes int64
}

// webFetchToolDesc 对齐 Claude Code WebFetch 语义：抓 URL 按 prompt 提取、
// HTTP 自动升级 HTTPS、15 分钟缓存。
var webFetchToolDesc = `
Fetches content from a specified URL and returns it as plain text/Markdown.

Usage notes:
- The URL must be a fully-formed valid URL
- HTTP URLs are automatically upgraded to HTTPS
- The prompt parameter optionally describes what information you want to extract from the page
- This tool is read-only and does not modify any files
- Results may be truncated if the content is very large
- Includes a 15-minute cache for repeated access to the same URL
`

var webFetchSchema = &tool.JSONSchema{
	Type: "object",
	Properties: map[string]interface{}{
		"url": map[string]interface{}{
			"type":        "string",
			"description": "The URL to fetch content from",
		},
		"prompt": map[string]interface{}{
			"type":        "string",
			"description": "A prompt describing what information to extract from the page",
		},
	},
	Required: []string{"url"},
}

// webFetchCacheEntry 是一条带过期时刻的抓取结果缓存。
type webFetchCacheEntry struct {
	content   string
	finalURL  string
	expiresAt time.Time
	// truncated 记录正文是否被上限裁剪（票 18 GA-S4-11）：缓存命中路径
	// 须同样透出截断标记，否则被截断页面二次读取静默显示为完整正文。
	truncated bool
}

// webFetchCache 是实例级缓存：同一 Runtime 的工具实例共享，跨实例隔离
// （避免测试与多 Runtime 串扰）。
type webFetchCache struct {
	mu      sync.Mutex
	entries map[string]webFetchCacheEntry
}

func (c *webFetchCache) get(rawURL string) (webFetchCacheEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[rawURL]
	if !ok || time.Now().After(e.expiresAt) {
		return webFetchCacheEntry{}, false
	}
	return e, true
}

func (c *webFetchCache) set(rawURL, finalURL, content string, truncated bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries[rawURL] = webFetchCacheEntry{
		content:   content,
		finalURL:  finalURL,
		expiresAt: time.Now().Add(webFetchCacheTTL),
		truncated: truncated,
	}
}

// WebFetchTool fetches a URL and returns its content as plain text.
// HTTP is upgraded to HTTPS; responses are cached for 15 minutes; the body is
// capped at 5 MiB. Domain-level access control is enforced by the runtime
// sandbox network policy (WebFetchToolHost), plus permissions.deny rules.
type WebFetchTool struct {
	client *http.Client
	cache  *webFetchCache
	// policy 为可选拦截网络策略（sandbox.NetworkPolicy）：Execute 时对目标
	// host 校验，nil 表示不限制（域名 deny 由 permissions.deny 兜底）。
	policy sandbox.NetworkPolicy
	opts   WebFetchOptions
}

// NewWebFetchTool builds a WebFetchTool with a default HTTP client.
func NewWebFetchTool() *WebFetchTool {
	return NewWebFetchToolWithOptions(WebFetchOptions{})
}

// NewWebFetchToolWithOptions builds a WebFetchTool with tunable redirect/body
// limits and optional SSRF intranet-redirect guard.
func NewWebFetchToolWithOptions(opts WebFetchOptions) *WebFetchTool {
	maxRedirects := opts.MaxRedirects
	if maxRedirects <= 0 {
		maxRedirects = webFetchMaxRedirects
	}
	w := &WebFetchTool{
		opts:  opts,
		cache: &webFetchCache{entries: map[string]webFetchCacheEntry{}},
	}
	w.client = &http.Client{
		Timeout: webFetchTimeout,
		// 票 08 / GB-205：transport 级 Dial Control——解析出的 IP 落内网
		// （loopback/私网/链路本地）而目标域名策略未放行该内网面时拒绝连接
		// （DNS rebinding 复核）。loopback 直抓豁免维持既有口径：host 字面
		// 量本身是 localhost/loopback IP 时放行（本地明文服务是默认白名单
		// 唯一放行面），仅拦截「公网域名解析进内网」的形态。
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				if err := checkWebFetchDialAddr(addr); err != nil {
					return nil, err
				}
				var d net.Dialer
				return d.DialContext(ctx, network, addr)
			},
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxRedirects {
				return fmt.Errorf("too many redirects (max %d)", maxRedirects)
			}
			// redirect 后 deny 再校验：每跳落地 host 重跑域名规则，
			// 不先放行再跟随——redirect 可把请求跳进 deny 域（票 08）。
			if err := w.validateHost(req.URL); err != nil {
				return err
			}
			if len(via) > 0 {
				// SSRF：与上一跳比，公网跳内网（loopback/私网/链路本地）
				// 一律阻断——堵住内网入口经公网中转进云元数据的绕过链。
				if err := checkWebFetchRedirectTarget(via[len(via)-1].URL, req.URL); err != nil {
					return err
				}
			}
			return nil
		},
	}
	return w
}

// validateHost 对请求落地 host 跑域名策略校验。
func (w *WebFetchTool) validateHost(u *url.URL) error {
	if w.policy != nil {
		if err := w.policy.Validate(u.Hostname()); err != nil {
			return fmt.Errorf("webfetch: domain denied (redirect to %s): %w", u.Hostname(), err)
		}
	}
	return nil
}

// checkWebFetchRedirectTarget 落实「公网 URL 不得重定向进内网」口径
// （票 08 选项 a）：from（上一跳）非内网而 to 是内网（loopback/私网/链路
// 本地）时阻断；内网之间的互跳（自托管本地服务场景）不受影响。恒开、
// 无开关——保守口径，内网直抓豁免不受影响。
// 入口 URL 自身的内网预检维持既有口径：loopback 直抓豁免是有意设计，
// 非 loopback 内网入口由调用方网络白名单（AllowlistProxy）兜底。
func checkWebFetchRedirectTarget(from, to *url.URL) error {
	if isWebFetchIntranetHost(from.Hostname()) || !isWebFetchIntranetHost(to.Hostname()) {
		return nil
	}
	return fmt.Errorf("webfetch: intranet redirect blocked: public URL redirects to intranet host %s", to.Hostname())
}

// isWebFetchIntranetHost 判断 host 是否内网：loopback（含 localhost 字面量）、
// 私网（RFC1918 / ULA）、链路本地地址。票 11 收严：纯数字/八进制/十六进制
// 等价形态（2130706433=127.0.0.1、0x7f.1、0177.0.0.1）先归一化再判内网，
// 不再因 ParseIP 失败走 fail-open；归一化失败且非合法域名形态的 host 按
// 内网处理（fail-closed），由 dial/redirect 层拒绝。
func isWebFetchIntranetHost(host string) bool {
	host = strings.ToLower(strings.Trim(host, "[]"))
	if host == "localhost" {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return isWebFetchIntranetIP(ip)
	}
	if ip, ok := normalizeWebFetchNumericHost(host); ok {
		return isWebFetchIntranetIP(ip)
	}
	// 既不是 IP/数字形态也不是合法域名：从严按内网处理（fail-closed）。
	return !isWebFetchValidHostname(host)
}

// isWebFetchIntranetIP 是内网判定本体：loopback、私网、链路本地、未指定地址。
func isWebFetchIntranetIP(ip net.IP) bool {
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsUnspecified()
}

// normalizeWebFetchNumericHost 把纯数字形态的 host 归一化为 IP（票 11）：
// 支持 inet_aton 语义——点分二/三/四段（段可为十进制、0x 十六进制、前导 0
// 八进制），以及整体 uint32/uint64 整数。非数字形态返回 ok=false。
func normalizeWebFetchNumericHost(host string) (net.IP, bool) {
	if host == "" {
		return nil, false
	}
	parts := strings.Split(host, ".")
	if len(parts) > 4 {
		return nil, false
	}
	vals := make([]uint64, 0, len(parts))
	for _, p := range parts {
		v, ok := parseWebFetchNumericPart(p)
		if !ok {
			return nil, false
		}
		vals = append(vals, v)
	}
	switch len(vals) {
	case 4:
		if vals[0] > 255 || vals[1] > 255 || vals[2] > 255 || vals[3] > 255 {
			return nil, false
		}
		return net.IPv4(byte(vals[0]), byte(vals[1]), byte(vals[2]), byte(vals[3])), true
	case 3: // a.b.c → a.(b<<8|c)
		if vals[0] > 255 || vals[1] > 255 || vals[2] > 65535 {
			return nil, false
		}
		return net.IPv4(byte(vals[0]), byte(vals[1]), byte(vals[2]>>8), byte(vals[2])), true
	case 2: // a.b → a.(b as 24-bit)
		if vals[0] > 255 || vals[1] > 16777215 {
			return nil, false
		}
		return net.IPv4(byte(vals[0]), byte(vals[1]>>16), byte(vals[1]>>8), byte(vals[1])), true
	default: // 整体一个数：uint32 → IPv4，uint64 → IPv4-mapped IPv6
		v := vals[0]
		if v <= 0xffffffff {
			return net.IPv4(byte(v>>24), byte(v>>16), byte(v>>8), byte(v)), true
		}
		if v <= 0xffffffffffffffff {
			ip := make(net.IP, net.IPv6len)
			for i := 0; i < 8; i++ {
				ip[i] = byte(v >> (8 * (7 - i)))
			}
			return ip, true
		}
		return nil, false
	}
}

// parseWebFetchNumericPart 解析一段数字：十进制 / 0x 十六进制 / 前导 0 八进制。
// 空段、非数字、或八进制里出现 8/9 视为非数字形态。
func parseWebFetchNumericPart(p string) (uint64, bool) {
	if p == "" {
		return 0, false
	}
	base := 10
	if strings.HasPrefix(p, "0x") || strings.HasPrefix(p, "0X") {
		base, p = 16, p[2:]
		if p == "" {
			return 0, false
		}
	} else if len(p) > 1 && p[0] == '0' {
		base, p = 8, p[1:]
	}
	var v uint64
	for i := 0; i < len(p); i++ {
		c := p[i]
		var d uint64
		switch {
		case c >= '0' && c <= '9':
			d = uint64(c - '0')
		case base == 16 && c >= 'a' && c <= 'f':
			d = uint64(c-'a') + 10
		case base == 16 && c >= 'A' && c <= 'F':
			d = uint64(c-'A') + 10
		default:
			return 0, false
		}
		if d >= uint64(base) {
			return 0, false
		}
		if v > (1<<64-1-d)/uint64(base) {
			return 0, false
		}
		v = v*uint64(base) + d
	}
	return v, true
}

// isWebFetchValidHostname 判断是否合法域名形态（RFC1123 标签口径，宽松允许
// 下划线标签）：标签为字母/数字/下划线/连字符且不以连字符开头结尾，总长
// ≤253，允许单个尾部点。非域名形态（空格、引号、控制符等）返回 false——
// 上层按 fail-closed 拒绝（票 11）。
func isWebFetchValidHostname(host string) bool {
	host = strings.TrimSuffix(host, ".")
	if host == "" || len(host) > 253 {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if label == "" || len(label) > 63 {
			return false
		}
		if strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			return false
		}
		for _, r := range label {
			if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
				return false
			}
		}
	}
	return true
}

// checkWebFetchDialAddr 票 08 / GB-205：Dial 前对「host:port」解析地址复核。
// 目标 host 字面量本身是 canonical 内网（IP 直连 / localhost）时放行——既有
// 口径（loopback 直抓豁免、内网由调用方白名单兜底）；仅拦截「非内网 host 字面
// 量解析到内网 IP」的 rebinding 形态。票 11 收严：非 canonical 数字等价形态
// （2130706433 等内网等价写法）与既非 IP 形态也非合法域名的 host 一律
// fail-closed 拒绝——预检不存在「解析不了就放行」的路径。
func checkWebFetchDialAddr(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil
	}
	host = strings.Trim(host, "[]")
	if strings.EqualFold(host, "localhost") {
		// localhost 字面量是 loopback 直抓豁免面（既有口径）。
		return nil
	}
	if ip := net.ParseIP(host); ip != nil {
		// canonical 字面量：内网放行（既有 loopback 直抓豁免），公网放行。
		return nil
	}
	if nip, ok := normalizeWebFetchNumericHost(host); ok {
		if isWebFetchIntranetIP(nip) {
			return fmt.Errorf("webfetch: fail-closed: non-canonical intranet literal %q (=%s) rejected", host, nip.String())
		}
		return nil // 等价于公网 IP 的数字形态放行
	}
	if !isWebFetchValidHostname(host) {
		return fmt.Errorf("webfetch: fail-closed: malformed host %q rejected", host)
	}
	rip := host
	if resolved, rerr := net.ResolveIPAddr("ip", host); rerr == nil {
		rip = resolved.IP.String()
	}
	ip := net.ParseIP(rip)
	if ip == nil {
		return fmt.Errorf("webfetch: fail-closed: cannot resolve host %q", host)
	}
	if isWebFetchIntranetIP(ip) {
		return fmt.Errorf("webfetch: dns rebinding blocked: %s resolved to intranet %s", host, rip)
	}
	return nil
}

// NewWebFetchToolWithClient builds a WebFetchTool with a custom HTTP client
// (used by tests and hosts that need transport-level control).
func NewWebFetchToolWithClient(client *http.Client) *WebFetchTool {
	impl := NewWebFetchTool()
	if client != nil {
		impl.client = client
	}
	return impl
}

// NewWebFetchToolWithPolicy builds a WebFetchTool enforcing a network policy
// on the target host (runtime sandbox wiring).
func NewWebFetchToolWithPolicy(policy sandbox.NetworkPolicy) *WebFetchTool {
	impl := NewWebFetchTool()
	impl.policy = policy
	return impl
}

func (w *WebFetchTool) Name() string { return "webfetch" }

func (w *WebFetchTool) Description() string { return webFetchToolDesc }

func (w *WebFetchTool) Schema() *tool.JSONSchema { return webFetchSchema }

func (w *WebFetchTool) Metadata() tool.Metadata {
	return tool.Metadata{IsReadOnly: true, IsConcurrencySafe: true}
}

func (w *WebFetchTool) Execute(ctx context.Context, params map[string]interface{}) (*tool.ToolResult, error) {
	if w == nil {
		return nil, errors.New("webfetch tool is not initialised")
	}
	if ctx == nil {
		return nil, errors.New("context is nil")
	}
	rawURL, err := parseWebFetchURL(params)
	if err != nil {
		return nil, err
	}
	fetchURL := upgradeToHTTPS(rawURL)

	// 域名权限：先于缓存与请求——被拒的 URL 不应从缓存读回内容，也不应
	// 发起网络访问。host 从升级后的 URL 取（与实际请求一致）。
	if w.policy != nil {
		u, err := url.Parse(fetchURL)
		if err != nil {
			return nil, fmt.Errorf("webfetch: parse url: %w", err)
		}
		if err := w.policy.Validate(u.Hostname()); err != nil {
			return nil, fmt.Errorf("webfetch: domain denied: %w", err)
		}
	}

	if e, ok := w.cache.get(fetchURL); ok {
		return w.result(e.content, e.finalURL, true, e.truncated), nil
	}

	content, finalURL, bodyTruncated, statusErr := w.fetch(ctx, fetchURL)
	if statusErr != nil {
		return &tool.ToolResult{
			Success: false,
			Output:  statusErr.Error(),
			Error:   statusErr,
			Data:    map[string]interface{}{"url": finalURL, "error": "http_error"},
		}, nil
	}
	w.cache.set(fetchURL, finalURL, content, bodyTruncated)
	return w.result(content, finalURL, false, bodyTruncated), nil
}

func (w *WebFetchTool) result(content, finalURL string, cached, bodyTruncated bool) *tool.ToolResult {
	data := map[string]interface{}{
		"url":            finalURL,
		"cached":         cached,
		"body_truncated": bodyTruncated,
	}
	output := content
	if bodyTruncated {
		// 截断标记（票 18 GA-S4-11）：模型需能区分「页面就这么多」与「被截断」。
		// 标记替换输出尾部等长内容，保证 Output 总量不超正文上限（既有
		// 上限断言依赖）。
		note := "\n[note] body truncated at size limit"
		if len(output) >= len(note) {
			output = output[:len(output)-len(note)] + note
		} else {
			output = note
		}
	}
	return &tool.ToolResult{
		Success: true,
		Output:  output,
		Data:    data,
	}
}

func (w *WebFetchTool) fetch(ctx context.Context, fetchURL string) (string, string, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fetchURL, nil)
	if err != nil {
		return "", "", false, fmt.Errorf("webfetch: cannot build request: %w", err)
	}
	req.Header.Set("User-Agent", "agentsdk-go/1.0 (WebFetch tool)")
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,text/plain;q=0.8,*/*;q=0.5")

	resp, err := w.client.Do(req)
	if err != nil {
		return "", "", false, fmt.Errorf("webfetch: request failed: %w", err)
	}
	defer resp.Body.Close()

	bodyCap := int64(webFetchMaxBodyBytes)
	if w.opts.MaxBodyBytes > 0 {
		bodyCap = w.opts.MaxBodyBytes
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, bodyCap))
	if readErr != nil {
		return "", "", false, fmt.Errorf("webfetch: read response: %w", readErr)
	}
	// 截断检测（票 18 GA-S4-11）：LimitReader 恰好读满 bodyCap 且响应体还有
	// 剩余时，正文被裁剪——透出截断标记，模型才能区分「页面就这么多」与
	// 「被截断」。
	bodyTruncated := false
	if int64(len(body)) == bodyCap {
		var probe [1]byte
		if n, _ := io.ReadFull(resp.Body, probe[:]); n > 0 {
			bodyTruncated = true
		}
	}
	finalURL := resp.Request.URL.String()
	// 票 24 #69：编码防护 —— 非文本 Content-Type 或含 NUL 判二进制拒绝；
	// UTF-8 校验失败尝试按 charset 解码，仍失败则明确拒绝，不把乱码注入上下文。
	if msg, ok := webFetchEncodingGuard(&body, resp.Header.Get("Content-Type")); !ok {
		return "", finalURL, false, errors.New("webfetch: " + msg)
	}
	content := webFetchBodyToText(body, resp.Header.Get("Content-Type"))

	if resp.StatusCode >= 400 {
		return "", finalURL, false, fmt.Errorf("webfetch: HTTP %d: %s\n\n%s", resp.StatusCode, resp.Status, content)
	}
	return content, finalURL, bodyTruncated, nil
}

func parseWebFetchURL(params map[string]interface{}) (string, error) {
	if params == nil {
		return "", errors.New("params is nil")
	}
	raw, ok := params["url"]
	if !ok {
		return "", errors.New("url is required")
	}
	value, err := coerceString(raw)
	if err != nil {
		return "", fmt.Errorf("url must be string: %w", err)
	}
	value = strings.TrimSpace(value)
	if value == "" {
		return "", errors.New("url cannot be empty")
	}
	u, err := url.ParseRequestURI(value)
	if err != nil {
		return "", fmt.Errorf("url is not a valid URI: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("unsupported scheme %q: only http/https are allowed", u.Scheme)
	}
	return value, nil
}

// upgradeToHTTPS 把 http:// 升级为 https://（官方 WebFetch 语义）。
// loopback（localhost/127.0.0.1/::1）豁免：本地明文服务是 SDK 默认网络
// 白名单的唯一放行面，强升会让本地抓取永远失败。
func upgradeToHTTPS(rawURL string) string {
	if !strings.HasPrefix(rawURL, "http://") {
		return rawURL
	}
	rest := rawURL[len("http://"):]
	host := rest
	if strings.HasPrefix(rest, "[") {
		if end := strings.Index(rest, "]"); end >= 0 {
			host = rest[:end+1]
		}
	} else if idx := strings.IndexAny(rest, "/:?#"); idx >= 0 {
		host = rest[:idx]
	}
	switch strings.ToLower(strings.Trim(host, "[]")) {
	case "localhost", "::1":
		return rawURL
	}
	if ip := net.ParseIP(strings.Trim(host, "[]")); ip != nil && ip.IsLoopback() {
		return rawURL
	}
	return "https://" + rest
}

// webFetchEncodingGuard 实现票 24 #69 的编码防护，body 可能被就地替换为解码
// 后的字节。返回 (msg, ok)：ok=true 放行；ok=false 时 msg 是给模型的拒绝说明。
// 规则：
//  1. 非 text/*、application/json、XML 类 Content-Type → 判二进制拒绝；
//  2. body 含 NUL 字节 → 二进制拒绝；
//  3. utf8.Valid 失败 → 尝试按 Content-Type charset 解码；无 charset 或解码
//     失败 → 乱码拒绝（不注入乱码）。
func webFetchEncodingGuard(body *[]byte, contentType string) (string, bool) {
	ct := strings.ToLower(contentType)
	isText := strings.HasPrefix(ct, "text/") ||
		strings.Contains(ct, "application/json") ||
		strings.Contains(ct, "+xml") ||
		strings.Contains(ct, "application/xml") ||
		strings.Contains(ct, "application/javascript") ||
		ct == ""
	if !isText {
		return fmt.Sprintf("response is binary/non-text content (Content-Type: %s); refusing to include it in context", contentType), false
	}
	if bytes.IndexByte(*body, 0) >= 0 {
		return "response body contains NUL bytes and looks binary; refusing to include it in context", false
	}
	if utf8.Valid(*body) {
		return "", true
	}
	_, params, err := mime.ParseMediaType(contentType)
	if err == nil {
		if cs := strings.TrimSpace(params["charset"]); cs != "" {
			enc, encErr := ianaindex.MIME.Encoding(cs)
			if encErr == nil && enc != nil {
				decoded, decErr := enc.NewDecoder().Bytes(*body)
				if decErr != nil {
					return fmt.Sprintf("response body is not valid UTF-8 and charset decoding failed (charset: %s); refusing to include garbled content", cs), false
				}
				*body = decoded
				return "", true
			}
		}
	}
	return "response body is not valid UTF-8 and no decodable charset was declared; refusing to include garbled content", false
}

// webFetchBodyToText 把响应体转纯文本：HTML 剥 script/style 后去标签换行，
// 其余类型原样返回。
func webFetchBodyToText(body []byte, contentType string) string {
	ct := strings.ToLower(contentType)
	if strings.Contains(ct, "text/html") || strings.Contains(ct, "application/xhtml") {
		return webFetchHTMLToText(string(body))
	}
	return string(body)
}

func webFetchHTMLToText(html string) string {
	result := webFetchRemoveTagBlock(html, "script")
	result = webFetchRemoveTagBlock(result, "style")

	for _, tag := range []string{"p", "div", "br", "h1", "h2", "h3", "h4", "h5", "h6", "li", "tr", "td", "th"} {
		result = strings.ReplaceAll(result, "<"+tag, "\n<"+tag)
		result = strings.ReplaceAll(result, "</"+tag+">", "\n")
	}

	var sb strings.Builder
	inTag := false
	for _, ch := range result {
		switch {
		case ch == '<':
			inTag = true
		case ch == '>':
			inTag = false
		case !inTag:
			sb.WriteRune(ch)
		}
	}

	lines := strings.Split(sb.String(), "\n")
	cleaned := make([]string, 0, len(lines))
	blankRun := 0
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			blankRun++
			if blankRun <= 2 {
				cleaned = append(cleaned, "")
			}
		} else {
			blankRun = 0
			cleaned = append(cleaned, trimmed)
		}
	}
	return strings.Join(cleaned, "\n")
}

func webFetchRemoveTagBlock(html, tag string) string {
	// ToLower 只做一次（票 13 GA-S3-06：循环内对剩余串反复 ToLower 是 O(n²)）；
	// 小写视图与原文按下标一一对应，切分用下标、拼装用原文。
	lower := strings.ToLower(html)
	open := "<" + tag
	close := "</" + tag + ">"
	var sb strings.Builder
	for {
		start := strings.Index(lower, open)
		if start < 0 {
			sb.WriteString(html)
			break
		}
		sb.WriteString(html[:start])
		// 无闭合（截断的 HTML 流很常见）：fail-closed 丢弃 start 之后全部内容
		// （票 13 GA-S3-06）——脚本正文不进文本管道，而不是原样泄漏。
		end := strings.Index(lower[start:], close)
		if end < 0 {
			break
		}
		html = html[start+end+len(close):]
		lower = lower[start+end+len(close):]
	}
	return sb.String()
}
