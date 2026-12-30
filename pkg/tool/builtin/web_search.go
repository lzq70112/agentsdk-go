package toolbuiltin

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/lzq70112/agentsdk-go/pkg/sandbox"
	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

const (
	webSearchDefaultCount = 10
	webSearchMaxBodyBytes = 2 * 1024 * 1024 // 2 MiB
	webSearchTimeout      = 30 * time.Second
)

// braveSearchAPIURL 是 Brave Search API 的官方端点。
const braveSearchAPIURL = "https://api.search.brave.com/res/v1/web/search"

// webSearchToolDesc 对齐 Claude Code WebSearch 语义：检索返回标题/URL/摘要，
// 支持 allowed_domains/blocked_domains 域过滤；依赖 BRAVE_API_KEY。
var webSearchToolDesc = `
Searches the web and returns result titles, URLs, and descriptions.

Usage notes:
- Requires the BRAVE_API_KEY environment variable (or a configured API key)
- Supports domain filtering via allowed_domains and blocked_domains
- This tool is read-only and concurrency-safe
`

var webSearchSchema = &tool.JSONSchema{
	Type: "object",
	Properties: map[string]interface{}{
		"query": map[string]interface{}{
			"type":        "string",
			"description": "The search query",
		},
		"allowed_domains": map[string]interface{}{
			"type":        "array",
			"items":       map[string]interface{}{"type": "string"},
			"description": "Only include results from these domains",
		},
		"blocked_domains": map[string]interface{}{
			"type":        "array",
			"items":       map[string]interface{}{"type": "string"},
			"description": "Never include results from these domains",
		},
	},
	Required: []string{"query"},
}

// WebSearchTool 检索 web 并返回标题/URL/摘要（票04）。
type WebSearchTool struct {
	mu          sync.Mutex
	apiKey      string
	allowEnvKey bool
	baseURL     string
	client      *http.Client
	policy      sandbox.NetworkPolicy
}

// NewWebSearchTool 构造默认工具：API key 从 BRAVE_API_KEY 环境变量读取。
func NewWebSearchTool() *WebSearchTool {
	return &WebSearchTool{
		allowEnvKey: true,
		client:      &http.Client{Timeout: webSearchTimeout},
	}
}

// NewWebSearchToolWithPolicy 构造带网络策略的工具：出站请求前按目标 host
// 校验（票04 域名权限接缝——被 deny 的 host 不发起请求）。
func NewWebSearchToolWithPolicy(policy sandbox.NetworkPolicy) *WebSearchTool {
	ws := NewWebSearchTool()
	ws.policy = policy
	return ws
}

// SetAPIKey 显式注入 API key（测试与宿主配置用），压过环境变量回退。
func (w *WebSearchTool) SetAPIKey(key string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.apiKey = key
}

// SetAllowEnvKey 控制是否回退读 BRAVE_API_KEY 环境变量（测试隔离用）。
func (w *WebSearchTool) SetAllowEnvKey(allow bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.allowEnvKey = allow
}

// SetBaseURL 覆盖搜索 API 端点（测试 stub 用）。
func (w *WebSearchTool) SetBaseURL(u string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.baseURL = u
}

// SetNetworkPolicy 注入网络策略（票04 接缝）。
func (w *WebSearchTool) SetNetworkPolicy(policy sandbox.NetworkPolicy) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.policy = policy
}

func (w *WebSearchTool) Name() string { return "websearch" }

func (w *WebSearchTool) Description() string { return webSearchToolDesc }

func (w *WebSearchTool) Schema() *tool.JSONSchema { return webSearchSchema }

func (w *WebSearchTool) Metadata() tool.Metadata {
	return tool.Metadata{IsReadOnly: true, IsConcurrencySafe: true}
}

func (w *WebSearchTool) Execute(ctx context.Context, params map[string]interface{}) (*tool.ToolResult, error) {
	if ctx == nil {
		return webSearchFailure("websearch: context is nil")
	}
	if w == nil {
		return webSearchFailure("websearch tool is not initialised")
	}
	query, _ := params["query"].(string)
	query = strings.TrimSpace(query)
	if query == "" {
		return webSearchFailure("websearch: query is required and must be non-empty")
	}
	allowed := stringSliceParam(params["allowed_domains"])
	blocked := stringSliceParam(params["blocked_domains"])

	key := w.resolveAPIKey()
	if key == "" {
		return webSearchFailure("BRAVE_API_KEY environment variable is not set. " +
			"WebSearch requires a Brave Search API key (set BRAVE_API_KEY or configure the tool's API key).")
	}

	endpoint := w.baseURL
	if endpoint == "" {
		endpoint = braveSearchAPIURL
	}
	u, err := url.Parse(endpoint)
	if err != nil || u == nil || u.Hostname() == "" {
		return webSearchFailure(fmt.Sprintf("websearch: invalid search endpoint %q: %v", endpoint, err))
	}

	// 域名权限接缝（票04）：出站请求前按目标 host 校验网络策略，被 deny 的
	// host 不发起请求，返回明确可诊断错误。
	if w.policy != nil {
		if err := w.policy.Validate(u.Hostname()); err != nil {
			return webSearchFailure(fmt.Sprintf("websearch: request to %s denied by network policy: %v", u.Hostname(), err))
		}
	}

	results, err := w.callBrave(ctx, key, u.String(), query, allowed, blocked)
	if err != nil {
		return webSearchFailure(fmt.Sprintf("websearch: search failed: %v", err))
	}
	return &tool.ToolResult{Success: true, Output: formatWebSearchResults(query, results), Data: results}, nil
}

func (w *WebSearchTool) resolveAPIKey() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.apiKey != "" {
		return w.apiKey
	}
	if w.allowEnvKey {
		return os.Getenv("BRAVE_API_KEY")
	}
	return ""
}

func webSearchFailure(msg string) (*tool.ToolResult, error) {
	return &tool.ToolResult{Success: false, Output: msg, Data: map[string]any{"error": msg}}, nil
}

func stringSliceParam(v interface{}) []string {
	// 模型侧参数经 JSON 解析是 []interface{}，但注册表 validator 可能透传
	// []string；两种形态都接受（系统边界，宽容解析）。
	switch items := v.(type) {
	case []string:
		return nonEmptyTrimmed(items)
	case []interface{}:
		out := make([]string, 0, len(items))
		for _, item := range items {
			s, ok := item.(string)
			if !ok {
				continue
			}
			out = append(out, s)
		}
		return nonEmptyTrimmed(out)
	default:
		return nil
	}
}

func nonEmptyTrimmed(in []string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		if t := strings.TrimSpace(s); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func (w *WebSearchTool) callBrave(ctx context.Context, key, endpoint, query string, allowed, blocked []string) ([]webSearchResult, error) {
	reqURL := endpoint + "?q=" + url.QueryEscape(query) + "&count=" + fmt.Sprint(webSearchDefaultCount)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Subscription-Token", key)

	w.mu.Lock()
	client := w.client
	w.mu.Unlock()
	if client == nil {
		client = http.DefaultClient
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		// 远端错误体透出前脱敏 token：换后端/经代理时第三方理论上可把请求
		// 头内容回显进 body，安全边界宁可多滤。
		detail := strings.ReplaceAll(string(body), key, "[redacted]")
		return nil, fmt.Errorf("API returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(detail))
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, webSearchMaxBodyBytes))
	if err != nil {
		return nil, err
	}
	return parseBraveResponse(body, allowed, blocked)
}

type webSearchResult struct {
	Title       string `json:"title"`
	URL         string `json:"url"`
	Description string `json:"description"`
}

func parseBraveResponse(body []byte, allowed, blocked []string) ([]webSearchResult, error) {
	var raw struct {
		Web struct {
			Results []webSearchResult `json:"results"`
		} `json:"web"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("cannot parse API response: %w", err)
	}
	var results []webSearchResult
	for _, r := range raw.Web.Results {
		if !webSearchDomainAllowed(r.URL, allowed, blocked) {
			continue
		}
		results = append(results, r)
	}
	return results, nil
}

// webSearchDomainAllowed 对齐官方 allowed/blocked_domains 语义：host 精确
// 等于域或是其子域时命中；blocked 优先于 allowed。
func webSearchDomainAllowed(rawURL string, allowed, blocked []string) bool {
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed == nil {
		return false
	}
	host := strings.ToLower(strings.TrimSuffix(parsed.Hostname(), "."))
	if host == "" {
		return false
	}
	for _, d := range blocked {
		if webSearchHostMatches(host, d) {
			return false
		}
	}
	if len(allowed) == 0 {
		return true
	}
	for _, d := range allowed {
		if webSearchHostMatches(host, d) {
			return true
		}
	}
	return false
}

func webSearchHostMatches(host, domain string) bool {
	domain = strings.ToLower(strings.TrimSpace(strings.TrimSuffix(domain, ".")))
	if domain == "" || host == "" {
		return false
	}
	if strings.HasPrefix(domain, "*.") {
		return strings.HasSuffix(host, "."+strings.TrimPrefix(domain, "*."))
	}
	return host == domain || strings.HasSuffix(host, "."+domain)
}

func formatWebSearchResults(query string, results []webSearchResult) string {
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("Search results for: %s\n\n", query))
	if len(results) == 0 {
		sb.WriteString("No results found.")
		return sb.String()
	}
	for i, r := range results {
		sb.WriteString(fmt.Sprintf("%d. %s\n   %s\n   %s\n\n", i+1, r.Title, r.URL, r.Description))
	}
	return sb.String()
}
