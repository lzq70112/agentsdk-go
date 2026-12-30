package tool

import (
	"strings"
	"testing"
)

// 票 12：密钥扫描下沉为共享面——memory_save 工具与 auto memory 写域守卫
// 共用同一规则集；检出即拒，错误信息只报规则名，绝不回显密钥明文。

func TestScanSecretsDetectsCommonCredentialFormats(t *testing.T) {
	cases := []struct {
		name    string
		content string
		rule    string
	}{
		{"aws access key", "key is AKIAIOSFODNN7EXAMPLE inline", "aws_access_key_id"},
		{"openai api key", "sk-proj-abcdefghij0123456789ABCDEFGH", "openai_api_key"},
		{"github token", "ghp_0123456789abcdefghijklmnopqrstuvwxyz", "github_token"},
		{"slack token", "xoxb-123456-abcdef", "slack_token"},
		{"private key block", "-----BEGIN RSA PRIVATE KEY-----", "private_key_block"},
		{"generic credential assignment", `api_key = "AbCdEf0123456789AbCdEf0123456789AbCdEf01"`, "credential_assignment"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ScanSecrets(tc.content)
			if err == nil {
				t.Fatalf("content with %s must be detected", tc.rule)
			}
			if !strings.Contains(err.Error(), tc.rule) {
				t.Fatalf("error should name rule %q, got %q", tc.rule, err.Error())
			}
			if strings.Contains(err.Error(), tc.content) {
				t.Fatalf("error must not echo the secret content")
			}
		})
	}
}

func TestScanSecretsAllowsCleanContent(t *testing.T) {
	clean := "---\nname: deploy\n---\n\nDeploy uses the staging cluster; credentials live in the vault, never inline."
	if err := ScanSecrets(clean); err != nil {
		t.Fatalf("clean content must pass, got %v", err)
	}
	if err := ScanSecrets(""); err != nil {
		t.Fatalf("empty content must pass, got %v", err)
	}
}

func TestRedactSecretsReplacesWithPlaceholder(t *testing.T) {
	out := RedactSecrets("token ghp_0123456789abcdefghijklmnopqrstuvwxyz end")
	if strings.Contains(out, "ghp_0123456789") {
		t.Fatalf("redact must remove the secret, got %q", out)
	}
	if !strings.Contains(out, "[REDACTED]") {
		t.Fatalf("redact must insert placeholder, got %q", out)
	}
	if out != "token [REDACTED] end" {
		t.Fatalf("unexpected redacted output: %q", out)
	}
}
