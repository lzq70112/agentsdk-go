package tool

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/openai/openai-go"
)

// 票 03 OAuth 第一落点（半步边界，票面拍板）：认证支持 = settings per-server
// headers/token 静态注入（MCPServerConfig.Headers → MCPServerOptions.Headers
// → headerRoundTripper，http/sse transport 生效）+ 认证失败错误透出 server 名。
// 完整 OAuth2 授权码流（浏览器回调、token 刷新）明确留遗留，不在本票伪装完成
// ——见票文件「遗留」。

// mcpAuthStatusError 是 HTTP 客户端错误的宽松探测面：标准库 *url.Error 包裹的
// Response、以及 openai-go *apierror.Error 的 StatusCode 字段可经它取回，供
// #39 结构化判定 401/403（优先于字符串匹配，防错误文案碰巧含 "14013" 之类
// 数字被误标为认证错误）。
type mcpAuthStatusError interface {
	StatusCode() int
}

// wrapMCPAuthError 把连接/初始化阶段的认证类错误（401/403）包装为带 server
// 名与恢复指引的错误；非认证错误原样透传（不误标）。
//
// 判定优先级：① HTTP status 结构化字段（openai-go *apierror.Error，errors.As
// 取 StatusCode）；② 字符串匹配兜底（未结构化的 401/403 措辞）——兜底面保持
// 原 unauthorized/forbidden 词匹配，并移除裸数字 "401"/"403" Contains（会误伤
// "error 14013: quota" 之类的普通错误，票 15 #39）。
func wrapMCPAuthError(serverName string, err error) error {
	if err == nil {
		return nil
	}
	if isMCPAuthStatus(err) {
		return wrapMCPAuthMessage(serverName, err)
	}
	msg := strings.ToLower(err.Error())
	if !strings.Contains(msg, "unauthorized") && !strings.Contains(msg, "forbidden") {
		return err
	}
	return wrapMCPAuthMessage(serverName, err)
}

// isMCPAuthStatus 报告错误链上是否带 401/403 的结构化状态码。
func isMCPAuthStatus(err error) bool {
	var statusErr mcpAuthStatusError
	if errors.As(err, &statusErr) {
		code := statusErr.StatusCode()
		return code == http.StatusUnauthorized || code == http.StatusForbidden
	}
	var oaiErr *openai.Error
	if errors.As(err, &oaiErr) {
		return oaiErr.StatusCode == http.StatusUnauthorized || oaiErr.StatusCode == http.StatusForbidden
	}
	return false
}

func wrapMCPAuthMessage(serverName string, err error) error {
	name := strings.TrimSpace(serverName)
	if name == "" {
		return fmt.Errorf("%v (authentication failed: check the server's Authorization headers/token configuration)", err)
	}
	return fmt.Errorf("%v (authentication failed for MCP server %q: check its Authorization headers/token configuration)", err, name)
}
