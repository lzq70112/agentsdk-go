package tool

import (
	"fmt"
	"regexp"
	"strings"
)

// 票 12：记忆密钥扫描共享面。规则形态参考 claude-code-go
// internal/memdir/secret_scanner.go（只读参照后按本项目约定重写）：检出即拒，
// 错误信息只报规则名，绝不回显密钥明文。memory_save 工具与 auto memory
// 写域守卫（pkg/api/memoryWriteGuard）共用本规则集，保证两写入域口径一致。

// SecretPattern 是一条密钥规则：name 用于错误信息定位（不回显明文）。
type SecretPattern struct {
	Name string
	Re   *regexp.Regexp
}

// SecretPatterns 是共享密钥规则集：新增规则须同步 pkg/api 侧守卫测试样本。
// 票 16 #43：只收高置信模式（JWT 三段式、AIza 定长、sk_live_ 前缀、URL 内嵌
// 凭据、Bearer 头），不收短密钥等低置信族——防误报膨胀。
var SecretPatterns = []SecretPattern{
	{"aws_access_key_id", regexp.MustCompile(`(AKIA|ASIA|ABIA|ACCA)[0-9A-Z]{16}`)},
	{"openai_api_key", regexp.MustCompile(`sk-[A-Za-z0-9_-]{20,}`)},
	{"stripe_live_key", regexp.MustCompile(`sk_live_[A-Za-z0-9]{16,}`)},
	{"github_token", regexp.MustCompile(`gh[pousr]_[A-Za-z0-9]{30,}`)},
	{"google_api_key", regexp.MustCompile(`AIza[0-9A-Za-z_-]{35}`)},
	{"slack_token", regexp.MustCompile(`xox[baprs]-[A-Za-z0-9-]{10,}`)},
	{"jwt_token", regexp.MustCompile(`eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}`)},
	{"url_embedded_credentials", regexp.MustCompile(`[a-zA-Z][a-zA-Z0-9+.-]*://[^\s/:@]+:[^\s/@]+@[^\s]`)},
	{"bearer_header", regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9._+/=-]{20,}`)},
	{"private_key_block", regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----`)},
	{"credential_assignment", regexp.MustCompile(`(?i)\b(api[_-]?key|secret|token|password)\b\s*[:=]\s*["']?[A-Za-z0-9+/=_-]{32,}`)},
}

// ScanSecrets 返回 nil 表示内容无密钥；检出即返回只含规则名的错误。
func ScanSecrets(content string) error {
	for _, p := range SecretPatterns {
		if p.Re.MatchString(content) {
			return fmt.Errorf("content appears to contain a secret (rule: %s); memory write blocked", p.Name)
		}
	}
	return nil
}

// RedactSecrets 把检出的密钥子串替换为占位符（供记忆整理等旁路场景脱敏）。
func RedactSecrets(content string) string {
	out := content
	for _, p := range SecretPatterns {
		out = p.Re.ReplaceAllString(out, "[REDACTED]")
	}
	return strings.TrimSpace(out)
}
