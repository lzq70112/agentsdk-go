package toolbuiltin

import (
	"context"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

// 票07：ToolSearch query 支持正则语义；正则非法时回落子串匹配，不 panic。

type toolSearchStub struct {
	name string
	desc string
}

func (t *toolSearchStub) Name() string             { return t.name }
func (t *toolSearchStub) Description() string      { return t.desc }
func (t *toolSearchStub) Schema() *tool.JSONSchema { return &tool.JSONSchema{Type: "object"} }
func (t *toolSearchStub) ShouldDefer() bool        { return true }
func (t *toolSearchStub) Execute(context.Context, map[string]any) (*tool.ToolResult, error) {
	return &tool.ToolResult{Success: true, Output: t.name}, nil
}

func toolSearchTestTools() []tool.Tool {
	return []tool.Tool{
		&toolSearchStub{name: "web_fetch", desc: "Fetches a URL"},
		&toolSearchStub{name: "web_search", desc: "Searches the web"},
		&toolSearchStub{name: "file_read", desc: "Reads a file"},
	}
}

// 验收④a：正则 query（^web_.*search$）锚定命中 web_search，不命中 web_fetch
//（子串语义下 "web_" 会同时命中两者——正则锚点语义生效）。
func TestToolSearchQueryRegexAnchored(t *testing.T) {
	ts := NewToolSearchTool(toolSearchTestTools())
	res, err := ts.Execute(context.Background(), map[string]any{"query": "^web_.*search$"})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	activated := res.Data.(map[string]any)["activated"].([]string)
	if len(activated) != 1 || activated[0] != "web_search" {
		t.Fatalf("activated = %v, want [web_search]", activated)
	}
}

// 验收④b：非法正则不 panic，回落子串匹配并保持可用。
func TestToolSearchInvalidRegexFallsBackToSubstring(t *testing.T) {
	ts := NewToolSearchTool(toolSearchTestTools())
	res, err := ts.Execute(context.Background(), map[string]any{"query": "["})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	activated := res.Data.(map[string]any)["activated"].([]string)
	if len(activated) != 0 {
		t.Fatalf("expected no matches for literal '[', got %v", activated)
	}
	res, err = ts.Execute(context.Background(), map[string]any{"query": "web_fetch"})
	if err != nil {
		t.Fatalf("execute2: %v", err)
	}
	activated = res.Data.(map[string]any)["activated"].([]string)
	if len(activated) != 1 || activated[0] != "web_fetch" {
		t.Fatalf("activated = %v, want [web_fetch]", activated)
	}
}
