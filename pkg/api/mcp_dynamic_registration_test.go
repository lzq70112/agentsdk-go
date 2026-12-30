package api

import (
	"context"
	"strings"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/config"
	"github.com/lzq70112/agentsdk-go/pkg/model"
	toolbuiltin "github.com/lzq70112/agentsdk-go/pkg/tool/builtin"
)

// TestAddMCPServerIdempotent 锁定重复注册幂等（票14 验收④）：同 spec 的
// server 已注册时再次 Add 返回 nil，不重建连接、不产生重复工具注册错误。
func TestAddMCPServerIdempotent(t *testing.T) {
	root := newClaudeProject(t)
	_, _ = withInMemoryMCPServer(t)
	mdl := &stubModel{responses: []*model.Response{
		{Message: model.Message{Role: "assistant", Content: "idle"}},
	}}

	rt, err := New(context.Background(), Options{ProjectRoot: root, Model: mdl})
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	cfg := config.MCPServerConfig{Type: "stdio", Command: "stub"}
	if err := rt.AddMCPServer(context.Background(), "cua", cfg); err != nil {
		t.Fatalf("first add: %v", err)
	}
	if err := rt.AddMCPServer(context.Background(), "cua", cfg); err != nil {
		t.Fatalf("duplicate add must be idempotent (nil), got: %v", err)
	}
	if err := rt.AddMCPServer(context.Background(), "cua2", cfg); err != nil {
		// 同 spec 不同名同样是同一 serverID，幂等收敛。
		t.Fatalf("same-spec different-name add must be idempotent, got: %v", err)
	}
	servers := rt.ListMCPServers()
	count := 0
	for _, s := range servers {
		if s.Name == "cua" || s.Name == "cua2" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("expected exactly one registered server, got %+v", servers)
	}
}

// TestAddMCPServerDeferredFaceLinks 锁定 deferred 面联动（票14 验收④）：
// 动态注册 deferred server 后——① 新工具不进下发 tools 数组；② system prompt
// 出现 <available-deferred-tools> 清单段；③ ToolSearch 现读注册表可搜到。
func TestAddMCPServerDeferredFaceLinks(t *testing.T) {
	root := newClaudeProject(t)
	_, clicks := withInMemoryMCPServer(t)
	mdl := &stubModel{responses: []*model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID:        "tool_1",
			Name:      toolbuiltin.ToolSearchName,
			Arguments: map[string]any{"query": "click"},
		}}}},
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID:        "tool_2",
			Name:      "cua__click",
			Arguments: map[string]any{},
		}}}},
		{Message: model.Message{Role: "assistant", Content: "done"}},
	}}

	rt, err := New(context.Background(), Options{ProjectRoot: root, Model: mdl})
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	if err := rt.AddMCPServer(context.Background(), "cua", config.MCPServerConfig{
		Type: "stdio", Command: "stub", Deferred: true,
	}); err != nil {
		t.Fatalf("add deferred server: %v", err)
	}

	if _, err := rt.Run(context.Background(), Request{Prompt: "click the button"}); err != nil {
		t.Fatalf("run: %v", err)
	}
	// ① 下发过滤生效：deferred 工具不进 tools 数组。
	if hasToolDef(mdl.requests[0], "cua__click") {
		t.Fatalf("dynamically added deferred tool must not join tools array: %+v", mdl.requests[0].Tools)
	}
	// ② 清单段生效：system prompt 列出该工具。
	if want := "<available-deferred-tools>\ncua__click: click a button\n</available-deferred-tools>"; !contains(mdl.requests[0].System, want) {
		t.Fatalf("deferred section missing after dynamic add: %q", mdl.requests[0].System)
	}
	// ③ 激活注入后当回合可执行。
	if !historyContainsActivation(mdl.requests[1].Messages, "cua__click") {
		t.Fatalf("activated definition not injected: %+v", mdl.requests[1].Messages)
	}
	if clicks.Load() != 1 {
		t.Fatalf("expected tool executed once, got %d", clicks.Load())
	}
}

// TestRemoveMCPServerConverges 锁定移除收敛（票14 验收④）：Remove 后——
// 工具从注册表消失（Get 报错）、deferred 激活集合清空（absorb 记账回滚）、
// 进行中调用安全收敛由会话关闭语义兜底（此处验证注册面，不再发起远程调用）。
func TestRemoveMCPServerConverges(t *testing.T) {
	root := newClaudeProject(t)
	_, _ = withInMemoryMCPServer(t)
	mdl := &stubModel{responses: []*model.Response{
		{Message: model.Message{Role: "assistant", Content: "idle"}},
	}}

	rt, err := New(context.Background(), Options{ProjectRoot: root, Model: mdl})
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	if err := rt.AddMCPServer(context.Background(), "cua", config.MCPServerConfig{
		Type: "stdio", Command: "stub", Deferred: true,
	}); err != nil {
		t.Fatalf("add: %v", err)
	}
	if _, err := rt.registry.Get("cua__click"); err != nil {
		t.Fatalf("tool registered: %v", err)
	}
	if !rt.deferred.isDeferred("cua__click") {
		t.Fatal("deferred state must absorb dynamically added tool")
	}

	var serverID string
	for _, s := range rt.ListMCPServers() {
		if s.Name == "cua" {
			serverID = s.ServerID
		}
	}
	if err := rt.RemoveMCPServer(serverID); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if _, err := rt.registry.Get("cua__click"); err == nil {
		t.Fatal("tool must be removed from registry")
	}
	if rt.deferred.isDeferred("cua__click") {
		t.Fatal("deferred state must evict removed tool")
	}
	// 重复移除：明确的 not found 语义（幂等收敛由宿主侧 List→Remove 保证）。
	if err := rt.RemoveMCPServer(serverID); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("second remove should report not found, got %v", err)
	}
}

// TestAddMCPServerHandshakeFailureDegraded 锁定握手失败降级（票14 验收④）：
// 连接失败的 server 返回错误（Admin 端据此告警跳过），不影响 runtime 与
// 其余 server——后续再 Add 另一个 server 正常成功。
func TestAddMCPServerHandshakeFailureDegraded(t *testing.T) {
	root := newClaudeProject(t)
	mdl := &stubModel{responses: []*model.Response{
		{Message: model.Message{Role: "assistant", Content: "idle"}},
	}}
	rt, err := New(context.Background(), Options{ProjectRoot: root, Model: mdl})
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	// 不 stub 拨号器：走真实连接失败路径（本机不可能监听的端口 :1，连接被拒
	// 即握手失败）。
	if err := rt.AddMCPServer(context.Background(), "bad", config.MCPServerConfig{
		Type: "http", URL: "http://127.0.0.1:1/mcp",
	}); err == nil {
		t.Fatal("expected handshake/connect failure for invalid spec")
	}
	// 失败不破坏 runtime：随后动态注册正常 server 成功（stub 拨号器此刻才
	// 注入，失败路径用真实拨号，成功路径复用进程内 server）。
	withInMemoryMCPServer(t)
	if err := rt.AddMCPServer(context.Background(), "cua", config.MCPServerConfig{
		Type: "stdio", Command: "stub",
	}); err != nil {
		t.Fatalf("subsequent add must succeed after failure: %v", err)
	}
	if len(rt.ListMCPServers()) != 1 {
		t.Fatalf("expected exactly one registered server, got %+v", rt.ListMCPServers())
	}
}
