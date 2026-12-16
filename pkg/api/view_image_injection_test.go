package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/message"
	"github.com/lzq70112/agentsdk-go/pkg/model"
	"github.com/lzq70112/agentsdk-go/pkg/tool"
	toolbuiltin "github.com/lzq70112/agentsdk-go/pkg/tool/builtin"
)

func injectionTestPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

// serialImageTool 是非并发安全、返回图片的自定义工具：桥对任意带 Images 的
// 工具生效，串行段（execute 落盘路径）靠它覆盖。
type serialImageTool struct {
	data string // base64
}

func (s *serialImageTool) Name() string        { return "serial_image" }
func (s *serialImageTool) Description() string { return "returns an image; not concurrency safe" }
func (s *serialImageTool) Schema() *tool.JSONSchema {
	return &tool.JSONSchema{Type: "object"}
}
func (s *serialImageTool) Metadata() tool.Metadata {
	return tool.Metadata{IsReadOnly: true, IsConcurrencySafe: false}
}
func (s *serialImageTool) Execute(ctx context.Context, params map[string]interface{}) (*tool.ToolResult, error) {
	return &tool.ToolResult{
		Success: true,
		Output:  "serial image ready",
		Images:  []tool.ImageArtifact{{Data: s.data, MediaType: "image/png"}},
	}, nil
}

// 串行段注入：非并发安全工具返回图片后，历史中紧跟一条带图合成 user 消息，
// tool 消息本体不携带 base64（日志与工具结果通道保持纯文本）。
func TestRunLoopInjectsSerialToolImage(t *testing.T) {
	root := newClaudeProject(t)
	b64 := base64.StdEncoding.EncodeToString(injectionTestPNG(t, 6, 4))
	mdl := &stubModel{responses: []*model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{ID: "1", Name: "serial_image", Arguments: map[string]any{}}}}},
		{Message: model.Message{Role: "assistant", Content: "done"}},
	}}
	rt, err := New(context.Background(), Options{
		ProjectRoot: root,
		Model:       mdl,
		Tools:       []tool.Tool{&serialImageTool{data: b64}},
		Sandbox:     SandboxOptions{AllowedPaths: []string{root}, Root: root, NetworkAllow: []string{"localhost"}},
	})
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	if _, err := rt.Run(context.Background(), Request{SessionID: "s-serial-img", Prompt: "go", ToolWhitelist: []string{"serial_image"}}); err != nil {
		t.Fatalf("run: %v", err)
	}
	hist, ok := rt.SessionHistory("s-serial-img")
	if !ok {
		t.Fatal("session history missing")
	}
	var sawInjection bool
	for i, msg := range hist {
		if msg.Role != "user" || len(msg.ContentBlocks) == 0 {
			continue
		}
		if msg.Metadata["kind"] != "tool_image" {
			t.Fatalf("message %d has content blocks but wrong kind: %v", i, msg.Metadata)
		}
		if msg.Metadata["tool"] != "serial_image" {
			t.Fatalf("message %d wrong tool metadata: %v", i, msg.Metadata)
		}
		if len(msg.ContentBlocks) != 1 {
			t.Fatalf("message %d blocks = %d, want 1", i, len(msg.ContentBlocks))
		}
		blk := msg.ContentBlocks[0]
		if blk.Type != message.ContentBlockImage || blk.MediaType != "image/png" || blk.Data != b64 {
			t.Fatalf("message %d image block mismatch: type=%s mediaType=%s", i, blk.Type, blk.MediaType)
		}
		// 注入消息必须紧跟对应的 tool 消息。
		if i == 0 || hist[i-1].Role != "tool" || hist[i-1].ToolCalls[0].Name != "serial_image" {
			t.Fatalf("image injection at %d not preceded by its tool message", i)
		}
		sawInjection = true
	}
	if !sawInjection {
		t.Fatal("no tool_image injection message in history")
	}
	// tool 消息 Result 是纯文本确认，不含 base64。
	for _, msg := range hist {
		if msg.Role != "tool" {
			continue
		}
		if strings.Contains(msg.ToolCalls[0].Result, b64) || strings.Contains(msg.ToolCalls[0].Result, "data:image") {
			t.Fatal("tool message must not carry image bytes")
		}
	}
}

// 并发段注入：view_image（并发安全）单调用走 withoutHistory + appendCallResult
// 落盘路径，注入消息同样紧跟 tool 消息。
func TestRunLoopInjectsViewImageConcurrent(t *testing.T) {
	root := newClaudeProject(t)
	imgPath := filepath.Join(root, "pic.png")
	if err := os.WriteFile(imgPath, injectionTestPNG(t, 8, 6), 0o644); err != nil {
		t.Fatal(err)
	}
	mdl := &stubModel{responses: []*model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{ID: "1", Name: "view_image", Arguments: map[string]any{"path": "pic.png"}}}}},
		{Message: model.Message{Role: "assistant", Content: "done"}},
	}}
	rt, err := New(context.Background(), Options{
		ProjectRoot: root,
		Model:       mdl,
		Sandbox:     SandboxOptions{AllowedPaths: []string{root}, Root: root, NetworkAllow: []string{"localhost"}},
	})
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	if _, err := rt.Run(context.Background(), Request{SessionID: "s-view-img", Prompt: "look", ToolWhitelist: []string{"view_image"}}); err != nil {
		t.Fatalf("run: %v", err)
	}
	hist, ok := rt.SessionHistory("s-view-img")
	if !ok {
		t.Fatal("session history missing")
	}
	var toolMsg, injectMsg *message.Message
	for i := range hist {
		msg := &hist[i]
		if msg.Role == "tool" && len(msg.ToolCalls) > 0 && msg.ToolCalls[0].Name == "view_image" {
			toolMsg = msg
			if i+1 < len(hist) && hist[i+1].Role == "user" && hist[i+1].Metadata["kind"] == "tool_image" {
				injectMsg = &hist[i+1]
			}
		}
	}
	if toolMsg == nil {
		t.Fatal("view_image tool message missing from history")
	}
	if injectMsg == nil {
		t.Fatal("image injection message missing right after view_image tool message")
	}
	if !strings.Contains(toolMsg.ToolCalls[0].Result, "pic.png") {
		t.Fatalf("tool result should confirm the loaded path, got: %s", toolMsg.ToolCalls[0].Result)
	}
	if len(injectMsg.ContentBlocks) != 1 || injectMsg.ContentBlocks[0].Type != message.ContentBlockImage {
		t.Fatalf("injection blocks wrong: %+v", injectMsg.ContentBlocks)
	}
	if injectMsg.ContentBlocks[0].Data == "" {
		t.Fatal("injection image data empty")
	}
}

// vision 关闭：view_image 返回固定拒绝文案，历史中不出现图片注入消息。
func TestRunLoopViewImageVisionDisabled(t *testing.T) {
	root := newClaudeProject(t)
	if err := os.WriteFile(filepath.Join(root, "pic.png"), injectionTestPNG(t, 4, 4), 0o644); err != nil {
		t.Fatal(err)
	}
	mdl := &stubModel{responses: []*model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{ID: "1", Name: "view_image", Arguments: map[string]any{"path": "pic.png"}}}}},
		{Message: model.Message{Role: "assistant", Content: "done"}},
	}}
	rt, err := New(context.Background(), Options{
		ProjectRoot:   root,
		Model:         mdl,
		DisableVision: true,
		Sandbox:       SandboxOptions{AllowedPaths: []string{root}, Root: root, NetworkAllow: []string{"localhost"}},
	})
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	if _, err := rt.Run(context.Background(), Request{SessionID: "s-no-vision", Prompt: "look", ToolWhitelist: []string{"view_image"}}); err != nil {
		t.Fatalf("run: %v", err)
	}
	hist, ok := rt.SessionHistory("s-no-vision")
	if !ok {
		t.Fatal("session history missing")
	}
	var refusal string
	for i := range hist {
		msg := &hist[i]
		if msg.Role == "tool" && len(msg.ToolCalls) > 0 && msg.ToolCalls[0].Name == "view_image" {
			refusal = msg.ToolCalls[0].Result
		}
		if msg.Metadata["kind"] == "tool_image" {
			t.Fatal("vision disabled must not inject images")
		}
	}
	if !strings.Contains(refusal, "does not support image inputs") {
		t.Fatalf("expected vision refusal text, got: %q", refusal)
	}
}

// 子 agent 同权：主 agent 派发子任务，子 agent 调 view_image 后下一轮模型
// 请求携带图片块（子 runtime 继承同一注册面与桥）。
func TestSubagentViewImageInjection(t *testing.T) {
	root := newClaudeProject(t)
	b64 := base64.StdEncoding.EncodeToString(injectionTestPNG(t, 8, 6))
	if err := os.WriteFile(filepath.Join(root, "img.png"), injectionTestPNG(t, 8, 6), 0o644); err != nil {
		t.Fatal(err)
	}
	mdl := &stubModel{responses: []*model.Response{
		// 主 agent 第 1 轮：派发子任务。
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{ID: "p1", Name: "subagent", Arguments: map[string]any{"name": "checker", "instruction": "查看 img.png 并描述内容"}}}}},
		// 子 agent 第 1 轮：查看图片。
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{ID: "c1", Name: "view_image", Arguments: map[string]any{"path": "img.png"}}}}},
		// 子 agent 第 2 轮：图片已在上一轮请求中可见，给出描述。
		{Message: model.Message{Role: "assistant", Content: "image looks good"}},
		// 主 agent 第 2 轮：汇总结束。
		{Message: model.Message{Role: "assistant", Content: "final"}},
	}}
	rt, err := New(context.Background(), Options{
		ProjectRoot: root,
		Model:       mdl,
		Sandbox:     SandboxOptions{AllowedPaths: []string{root}, Root: root, NetworkAllow: []string{"localhost"}},
	})
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	resp, err := rt.Run(context.Background(), Request{SessionID: "s-sub-img", Prompt: "dispatch", ToolWhitelist: []string{"subagent"}})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if resp == nil || resp.Result == nil || resp.Result.Output != "final" {
		t.Fatalf("unexpected final response: %+v", resp)
	}
	// 子 agent 第二轮的模型请求必须携带图片块（主 agent 自身不看图，含图请求
	// 只能来自子 runtime）。model.Message 无 Metadata，注入消息按合成文案前缀
	// 与 image block 判定。
	sawSubRequest := false
	for _, req := range mdl.requests {
		var hasDelegation, hasImage bool
		for _, m := range req.Messages {
			if m.Role == "user" && strings.Contains(m.Content, "[Subtask]") {
				hasDelegation = true
			}
			if m.Role == "user" && strings.HasPrefix(m.Content, "[system] 工具 view_image 返回") {
				for _, blk := range m.ContentBlocks {
					if blk.Type == model.ContentBlockImage && blk.Data == b64 {
						hasImage = true
					}
				}
			}
		}
		if hasDelegation && hasImage {
			sawSubRequest = true
			break
		}
	}
	if !sawSubRequest {
		t.Fatal("subagent's follow-up model request did not carry the injected image block")
	}
}

// view_image 的 tool 结果确认文本不携带 base64（图片只经合成消息注入）。
func TestViewImageToolResultStaysTextual(t *testing.T) {
	root := newClaudeProject(t)
	b64 := base64.StdEncoding.EncodeToString(injectionTestPNG(t, 4, 4))
	if err := os.WriteFile(filepath.Join(root, "x.png"), injectionTestPNG(t, 4, 4), 0o644); err != nil {
		t.Fatal(err)
	}
	vt := toolbuiltin.NewViewImageToolWithRoot(root, true)
	res, err := vt.Execute(context.Background(), map[string]interface{}{"path": "x.png"})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if strings.Contains(res.Output, b64) || strings.Contains(res.Output, "data:image") {
		t.Fatal("ToolResult.Output must not contain image bytes (log sanitization)")
	}
	if len(res.Images) != 1 || res.Images[0].Data == "" {
		t.Fatal("ToolResult.Images must carry the image")
	}
}
