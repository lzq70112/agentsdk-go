package tool

import (
	"fmt"
	"strings"
)

// 票 03 OAuth 第一落点（半步边界，票面拍板）：认证支持 = settings per-server
// headers/token 静态注入（MCPServerConfig.Headers → MCPServerOptions.Headers
// → headerRoundTripper，http/sse transport 生效）+ 认证失败错误透出 server 名。
// 完整 OAuth2 授权码流（浏览器回调、token 刷新）明确留遗留，不在本票伪装完成
// ——见票文件「遗留」。

// wrapMCPAuthError 把连接/初始化阶段的认证类错误（401/403）包装为带 server
// 名与恢复指引的错误；非认证错误原样透传（不误标）。
func wrapMCPAuthError(serverName string, err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	if !strings.Contains(msg, "401") && !strings.Contains(msg, "403") &&
		!strings.Contains(strings.ToLower(msg), "unauthorized") &&
		!strings.Contains(strings.ToLower(msg), "forbidden") {
		return err
	}
	name := strings.TrimSpace(serverName)
	if name == "" {
		return fmt.Errorf("%v (authentication failed: check the server's Authorization headers/token configuration)", err)
	}
	return fmt.Errorf("%v (authentication failed for MCP server %q: check its Authorization headers/token configuration)", err, name)
}
