package subagents

import (
	"context"
	"testing"
)

func TestContextCloneIsolation(t *testing.T) {
	ctx := Context{
		SessionID:     "root",
		Metadata:      map[string]any{"a": 1},
		ToolWhitelist: []string{"bash", "curl"},
		Model:         "sonnet",
	}
	cloned := ctx.Clone().WithMetadata(map[string]any{"b": 2}).RestrictTools("curl")
	if ctx.SessionID != "root" || len(ctx.Metadata) != 1 || len(ctx.ToolWhitelist) != 2 || ctx.Model != "sonnet" {
		t.Fatalf("clone mutated original: %+v", ctx)
	}
	if !cloned.Allows("curl") || cloned.Allows("bash") || cloned.Model != "sonnet" {
		t.Fatalf("expected restriction to keep curl only: %+v", cloned.ToolList())
	}
}

func TestContextStorageOnStdlibContext(t *testing.T) {
	sub := Context{SessionID: "child", ToolWhitelist: []string{"bash"}, Model: "haiku"}
	ctx := WithContext(context.Background(), sub)
	recovered, ok := FromContext(ctx)
	if !ok {
		t.Fatalf("expected context present")
	}
	if recovered.SessionID != "child" || !recovered.Allows("bash") || recovered.Model != "haiku" {
		t.Fatalf("unexpected recovered context: %+v", recovered)
	}

	if _, ok := FromContext(context.TODO()); ok {
		t.Fatalf("expected no context from nil")
	}

	merged := Context{}.WithMetadata(map[string]any{"k": "v"})
	if merged.Metadata["k"] != "v" {
		t.Fatalf("metadata merge failed")
	}
}

// 意图（ticket-09）：空清单在所有评估面含义一致——nil = 未配置（跟随缺省，
// 全放行），显式空清单 = 全禁，与主评估面 runtime_tool_executor.go 的
// 「非 nil 空 map = 全禁」对齐。锁住「以为全禁实则全放」的安全误读。
func TestContextExplicitEmptyWhitelistDeniesAll(t *testing.T) {
	explicitEmpty := Context{ToolWhitelist: []string{}}
	if explicitEmpty.Allows("bash") || explicitEmpty.Allows("read") {
		t.Fatalf("explicit empty whitelist must deny all tools, allowed bash/read")
	}
	var unconfigured Context
	if !unconfigured.Allows("anything") {
		t.Fatalf("nil (unconfigured) whitelist must keep legacy allow-all semantics")
	}
}

// 意图：RestrictTools 收窄结果为空时必须落在「显式空 = 全禁」一侧，
// 而不是退回 nil 变成全放行；显式空入参同理收窄到全禁。
func TestRestrictToolsEmptyResultStaysDenyAll(t *testing.T) {
	ctx := Context{ToolWhitelist: []string{"bash"}}
	restricted := ctx.RestrictTools("grep")
	if restricted.Allows("bash") || restricted.Allows("grep") {
		t.Fatalf("restricting to a disjoint set must deny all, not fall back to allow-all")
	}
	if len(restricted.ToolWhitelist) != 0 || restricted.ToolWhitelist == nil {
		t.Fatalf("empty restriction must keep explicit-empty (non-nil) whitelist, got %v", restricted.ToolWhitelist)
	}

	denied := Context{ToolWhitelist: []string{"bash"}}.RestrictTools([]string{}...)
	if denied.Allows("bash") {
		t.Fatalf("explicit empty restriction input must deny all")
	}

	noOp := Context{}.RestrictTools()
	if !noOp.Allows("anything") {
		t.Fatalf("variadic-nil RestrictTools call must remain a no-op (unconfigured)")
	}
}

// 意图：Clone / merge / dispatch 链路必须保留 nil 与显式空的区分，
// 否则显式空清单会中途退化为 nil 变回全放行。
func TestContextEmptySemanticsSurviveCloneAndMerge(t *testing.T) {
	cloned := Context{ToolWhitelist: []string{}}.Clone()
	if cloned.ToolWhitelist == nil {
		t.Fatalf("Clone must preserve explicit-empty (non-nil) whitelist")
	}
	if !cloned.Allows("bash") == false {
		t.Fatalf("cloned explicit-empty whitelist must deny all")
	}

	merged := Context{ToolWhitelist: []string{"bash"}}.Clone()
	merged = mergeContext(merged, Context{ToolWhitelist: []string{}})
	if merged.Allows("bash") {
		t.Fatalf("merging an explicit-empty inherited whitelist must deny all")
	}
}

func TestContextAllowsAndToolList(t *testing.T) {
	var unrestricted Context
	if !unrestricted.Allows("anything") {
		t.Fatalf("empty whitelist should allow any tool")
	}
	if unrestricted.ToolList() != nil {
		t.Fatalf("tool list for empty whitelist should be nil")
	}

	ctx := Context{ToolWhitelist: []string{"bash", "curl", "curl"}}
	ctx = ctx.RestrictTools(" CURL ", "unknown ")
	if ctx.Allows("bash") {
		t.Fatalf("bash should have been filtered out by restriction")
	}
	if !ctx.Allows("curl") {
		t.Fatalf("curl should remain allowed")
	}
	list := ctx.ToolList()
	if len(list) != 1 || list[0] != "curl" {
		t.Fatalf("unexpected tool list: %v", list)
	}
}
