package tool

// JSONSchema captures the subset of JSON Schema we require for tool validation.
type JSONSchema struct {
	Type       string                 `json:"type"`
	Properties map[string]interface{} `json:"properties"`
	Required   []string               `json:"required"`
	// AdditionalProperties 是官方 strict MCP 的双轨语义键（票 16 #44）：
	// 显式 false 时未知参数在校验层被拒；缺省（未设）不拒——与 JSON Schema
	// 缺省行为（允许）一致。
	AdditionalProperties *bool         `json:"additionalProperties,omitempty"`
	Enum                 []interface{} `json:"enum,omitempty"`
	Pattern              string        `json:"pattern,omitempty"`
	Minimum              *float64      `json:"minimum,omitempty"`
	Maximum              *float64      `json:"maximum,omitempty"`
	Items                *JSONSchema   `json:"items,omitempty"`

	// 下方约束键不在校验子集内（GA-S4-05），仅在验证时用于告警留痕。
	MinLength int `json:"minLength,omitempty"`
	MaxLength int `json:"maxLength,omitempty"`
	MinItems  int `json:"minItems,omitempty"`
}

// hasUnenforcedConstraints 报告 schema 是否携带了校验器尚未实现的约束键。
func (s *JSONSchema) hasUnenforcedConstraints() bool {
	return s.MinLength > 0 || s.MaxLength > 0 || s.MinItems > 0
}

// ToolSchema defines the structure for tool definitions passed to LLM.
// It follows the OpenAI/Anthropic tool schema format.
type ToolSchema struct {
	Type     string          `json:"type"` // Always "function"
	Function *FunctionSchema `json:"function"`
}

// FunctionSchema describes a callable tool function.
type FunctionSchema struct {
	Name        string           `json:"name"`
	Description string           `json:"description"`
	Parameters  *ParameterSchema `json:"parameters,omitempty"`
}

// ParameterSchema defines the input parameters for a tool.
type ParameterSchema struct {
	Type       string                     `json:"type"` // Always "object"
	Properties map[string]*PropertySchema `json:"properties"`
	Required   []string                   `json:"required,omitempty"`
}

// PropertySchema describes a single parameter property.
type PropertySchema struct {
	Type        string          `json:"type"`        // "string", "number", "boolean", "array", "object"
	Description string          `json:"description"` // Human-readable description
	Enum        []string        `json:"enum,omitempty"`
	Items       *PropertySchema `json:"items,omitempty"` // For array types
}
