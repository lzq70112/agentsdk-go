package config

import _ "embed"

// schemaJSON 是 settings.schema.json 的嵌入内容（draft-07）。与 Keys() 的
// 字段集一致性由 TestKeysAndSchemaConsistency 钉住（票 T1）。
//
//go:embed schema/settings.schema.json
var schemaJSON []byte

// SchemaJSON 返回 settings JSON Schema 的原始字节（供宿主下发编辑器校验）。
func SchemaJSON() []byte {
	out := make([]byte, len(schemaJSON))
	copy(out, schemaJSON)
	return out
}
