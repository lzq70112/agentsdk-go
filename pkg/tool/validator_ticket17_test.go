package tool

import (
	"log"
	"strings"
	"testing"
)

// 票 17 ⑤：required 缺失报错文案与 wrapFieldError 统一（GA-S4-05）。
func TestValidatorTicket17RequiredWrapsFieldError(t *testing.T) {
	schema := &JSONSchema{
		Type:       "object",
		Properties: map[string]interface{}{"cmd": map[string]interface{}{"type": "string"}},
		Required:   []string{"cmd"},
	}
	err := DefaultValidator{}.Validate(map[string]interface{}{}, schema)
	if err == nil {
		t.Fatal("expected error")
	}
	// 顶层 path 为空时不加 "field " 前缀；嵌套路径时必须带前缀。
	if !strings.Contains(err.Error(), "missing required field: cmd") {
		t.Fatalf("err=%v", err)
	}
	nested := &JSONSchema{
		Type: "object",
		Properties: map[string]interface{}{
			"inner": schema,
		},
	}
	err = DefaultValidator{}.Validate(map[string]interface{}{"inner": map[string]interface{}{}}, nested)
	if err == nil || !strings.HasPrefix(err.Error(), "field inner: missing required field: cmd") {
		t.Fatalf("expected wrapped field error, got %v", err)
	}
}

// 票 17 ⑤：minLength/maxLength/minItems 静默忽略改为告警日志（GA-S4-05）。
func TestValidatorTicket17UnenforcedConstraintLogs(t *testing.T) {
	var buf strings.Builder
	prevLog := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(prevLog)

	schema := &JSONSchema{
		Type:      "string",
		MinLength: 5,
		MaxLength: 10,
	}
	// 约束未实现：1 字符的值不应报错，但必须出现告警日志。
	v17 := DefaultValidator{}
	if err := v17.validateValue("x", schema, "v"); err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if !strings.Contains(buf.String(), "minLength/maxLength/minItems") {
		t.Fatalf("expected constraint warning log, got %q", buf.String())
	}

	buf.Reset()
	arrSchema := &JSONSchema{
		Type:     "array",
		Items:    &JSONSchema{Type: "string"},
		MinItems: 2,
	}
	v17 = DefaultValidator{}
	if err := v17.validateValue([]interface{}{"a"}, arrSchema, "v"); err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if !strings.Contains(buf.String(), "minLength/maxLength/minItems") {
		t.Fatalf("expected minItems warning log, got %q", buf.String())
	}
}

// 票 17 ①：convertMCPSchema 对未识别键（anyOf/$ref/additionalProperties）
// 记日志丢弃，既有行为不变（GA-S4-01）。
func TestConvertMCPSchemaTicket17UnknownKeyLogs(t *testing.T) {
	var buf strings.Builder
	prevLog := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(prevLog)

	raw := `{
		"type": "object",
		"properties": {"p": {"type": "string"}},
		"required": ["p"],
		"anyOf": [],
		"additionalProperties": false
	}`
	schema, err := convertMCPSchema([]byte(raw))
	if err != nil {
		t.Fatalf("convertMCPSchema: %v", err)
	}
	if schema == nil || schema.Type != "object" || len(schema.Required) != 1 {
		t.Fatalf("schema behavior changed: %+v", schema)
	}
	if !strings.Contains(buf.String(), `dropped unrecognized schema key "anyOf"`) {
		t.Fatalf("expected drop log, got %q", buf.String())
	}
	if !strings.Contains(buf.String(), `dropped unrecognized schema key "additionalProperties"`) {
		t.Fatalf("expected drop log, got %q", buf.String())
	}
}
