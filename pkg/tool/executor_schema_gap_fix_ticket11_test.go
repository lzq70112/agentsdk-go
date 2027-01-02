package tool

import (
	"context"
	"strings"
	"testing"
)

// 票 11（gap-fix #9）：Executor 主链路 schema 校验。此前校验仅存于
// Registry.Execute，主链路（runtime_tool_executor → executor.Execute）直达
// 工具实现，required/enum/type 全不校验。修复后 executor.Execute 与
// Registry.Execute 同口径先校验，错误形态一致。

type schemaEchoTool struct{ executed *int }

func (t *schemaEchoTool) Name() string { return "echo" }
func (t *schemaEchoTool) Description() string {
	return "echo tool with schema constraints"
}
func (t *schemaEchoTool) Schema() *JSONSchema {
	return &JSONSchema{
		Type: "object",
		Properties: map[string]interface{}{
			"mode": map[string]interface{}{"type": "string", "enum": []interface{}{"fast", "slow"}},
		},
		Required: []string{"mode"},
	}
}
func (t *schemaEchoTool) Execute(ctx context.Context, params map[string]any) (*ToolResult, error) {
	*t.executed++
	return &ToolResult{Success: true, Output: "ok"}, nil
}

// TestExecutorExecuteValidatesSchema：缺 required 参数 / 错 enum 值被拒，
// 错误形态与 Registry.Execute 一致（"tool %s validation failed: %w"）；
// 合法参数放行；无 schema 工具不受影响。
func TestExecutorExecuteValidatesSchema(t *testing.T) {
	executed := 0
	reg := NewRegistry()
	impl := &schemaEchoTool{executed: &executed}
	if err := reg.Register(impl); err != nil {
		t.Fatal(err)
	}
	ex := NewExecutor(reg, nil)

	// 缺 required：拒绝且不直达工具实现。
	_, err := ex.Execute(context.Background(), Call{Name: "echo", Params: map[string]any{}})
	if err == nil {
		t.Fatal("missing required param should be rejected")
	}
	if !strings.Contains(err.Error(), "validation failed") {
		t.Fatalf("error form mismatch: %v", err)
	}
	if executed != 0 {
		t.Fatalf("tool executed %d times on invalid params; want 0", executed)
	}

	// 错 enum：拒绝。
	_, err = ex.Execute(context.Background(), Call{Name: "echo", Params: map[string]any{"mode": "turbo"}})
	if err == nil || !strings.Contains(err.Error(), "validation failed") {
		t.Fatalf("invalid enum should be rejected with validation error, got: %v", err)
	}
	if executed != 0 {
		t.Fatalf("tool executed on invalid enum; want 0, got %d", executed)
	}

	// 合法参数：放行。
	cr, err := ex.Execute(context.Background(), Call{Name: "echo", Params: map[string]any{"mode": "fast"}})
	if err != nil {
		t.Fatalf("valid params should pass: %v", err)
	}
	if cr == nil || !cr.Result.Success || executed != 1 {
		t.Fatalf("valid params should execute once: cr=%v executed=%d", cr, executed)
	}
}

// TestExecutorExecuteMatchesRegistryExecuteErrorForm：同一非法参数经
// executor.Execute 与 Registry.Execute 产生一致错误形态（票面要求）。
func TestExecutorExecuteMatchesRegistryExecuteErrorForm(t *testing.T) {
	executed := 0
	reg := NewRegistry()
	if err := reg.Register(&schemaEchoTool{executed: &executed}); err != nil {
		t.Fatal(err)
	}
	ex := NewExecutor(reg, nil)
	_, errExec := ex.Execute(context.Background(), Call{Name: "echo", Params: map[string]any{}})
	_, errReg := reg.Execute(context.Background(), "echo", map[string]any{})
	if errExec == nil || errReg == nil {
		t.Fatalf("both paths must reject: exec=%v reg=%v", errExec, errReg)
	}
	if errExec.Error() != errReg.Error() {
		t.Fatalf("error forms differ:\n executor: %v\n registry: %v", errExec, errReg)
	}
}

// TestExecutorExecuteNoSchemaUnaffected：无 schema 工具不受校验影响。
func TestExecutorExecuteNoSchemaUnaffected(t *testing.T) {
	reg := NewRegistry()
	if err := reg.Register(&noSchemaTool{}); err != nil {
		t.Fatal(err)
	}
	ex := NewExecutor(reg, nil)
	if _, err := ex.Execute(context.Background(), Call{Name: "noschema", Params: map[string]any{"anything": 1}}); err != nil {
		t.Fatalf("schema-less tool should pass through: %v", err)
	}
}

type noSchemaTool struct{}

func (t *noSchemaTool) Name() string        { return "noschema" }
func (t *noSchemaTool) Description() string { return "tool without schema" }
func (t *noSchemaTool) Schema() *JSONSchema { return nil }
func (t *noSchemaTool) Execute(ctx context.Context, params map[string]any) (*ToolResult, error) {
	return &ToolResult{Success: true, Output: "ok"}, nil
}
