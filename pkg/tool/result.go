package tool

// OutputRef describes where tool output has been persisted when it is too large
// (or otherwise undesirable) to embed directly in ToolResult.Output.
type OutputRef struct {
	Path      string `json:"path,omitempty"`
	SizeBytes int64  `json:"size_bytes,omitempty"`
	Truncated bool   `json:"truncated,omitempty"`
}

// ToolResult captures the outcome of a tool invocation.
type ToolResult struct {
	Success   bool
	Output    string
	OutputRef *OutputRef
	Data      interface{}
	Error     error
	// EndTurn 表示工具要求本批工具调用执行完毕后回合就此收尾：运行时不再
	// 进行下一轮模型迭代，以当前响应干净结束（如提问超时需等待用户指示）。
	EndTurn bool
	// Images 携带工具产出的图片（base64 编码），运行时在工具结果落盘后以
	// 合成 user 消息注入对话（工具结果通道本身是纯文本，无法携带图片）。
	// 图片不进日志与 hooks payload（两者只取 Output 文本）。
	Images []ImageArtifact
}

// ImageArtifact 是工具返回的一张图片：base64 编码的字节与 MIME 类型。
type ImageArtifact struct {
	Data      string
	MediaType string
}
