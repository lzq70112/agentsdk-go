package api

import (
	"context"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/config"
	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

func stubTrustHintConfig(v bool) config.MCPServerConfig {
	return config.MCPServerConfig{Type: "stdio", Command: "stub", TrustReadOnlyHint: v}
}

// 票 11 回炉（P1）：registerMCPServers 组装 MCPServerOptions 必须透传
// TrustReadOnlyHint——settings/plugin/project 配置的 trustReadOnlyHint 走该
// 路径曾静默丢失（只有 AddMCPServer 路径生效）。用拨号桩捕获 options 断言，
// 逐个注册以便按 server 名精确断言。

func TestRegisterMCPServersPropagatesTrustReadOnlyHint(t *testing.T) {
	cases := []struct {
		name string
		srv  mcpServer
		want bool
	}{
		{
			name: "explicit true propagates",
			srv:  mcpServer{Name: "trusted", Spec: "stdio://dummy", TrustReadOnlyHint: true},
			want: true,
		},
		{
			name: "default false fail-closed",
			srv:  mcpServer{Name: "distrusted", Spec: "http://dummy.invalid", TrustReadOnlyHint: false},
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			counter := &mcpCallCounterWithOptions{err: context.Canceled}
			base := &mcpCallCounter{err: context.Canceled}
			origBase := patchedNewMCPClient
			origOpts := patchedNewMCPClientWithOptions
			// 默认零值 options 走 RegisterMCPServer 基础拨号路径，须一并打桩。
			patchedNewMCPClient = base.dial
			patchedNewMCPClientWithOptions = counter.dial
			defer func() {
				patchedNewMCPClient = origBase
				patchedNewMCPClientWithOptions = origOpts
			}()

			reg := tool.NewRegistry()
			registerMCPServers(context.Background(), reg, nil, []mcpServer{tc.srv})
			if base.calls+counter.calls != 1 {
				t.Fatalf("expected exactly one dial attempt, base=%d opts=%d", base.calls, counter.calls)
			}
			if tc.want && counter.calls != 1 {
				// 显式 trustReadOnlyHint 必须走 WithOptions 路径，否则覆写丢失。
				t.Fatalf("TrustReadOnlyHint=true must use WithOptions dial path")
			}
			if counter.lastOps.TrustReadOnlyHint != tc.want {
				t.Fatalf("TrustReadOnlyHint = %v, want %v", counter.lastOps.TrustReadOnlyHint, tc.want)
			}
		})
	}
}

// 票 11 回炉（P1 补强）：config.MCPServerConfig 的 trustReadOnlyHint 字段经
// mcpServerFromConfig（settings/plugin/project 汇聚路径）映射到 mcpServer，
// 漏映射会让配置面静默失效。
func TestMCPServerFromConfigTrustReadOnlyHint(t *testing.T) {
	got := mcpServerFromConfig("srv", stubTrustHintConfig(true))
	if !got.TrustReadOnlyHint {
		t.Fatal("mcpServerFromConfig must propagate cfg.TrustReadOnlyHint")
	}
	got = mcpServerFromConfig("srv", stubTrustHintConfig(false))
	if got.TrustReadOnlyHint {
		t.Fatal("default config must map TrustReadOnlyHint=false")
	}
}
