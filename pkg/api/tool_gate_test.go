package api

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/message"
	"github.com/lzq70112/agentsdk-go/pkg/model"
	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

// 会话工具门卫（票 coordinator-tool-gate）：execute 在权限 deny 评估点旁调用
// 宿主回调，命中即走 deniedCallResult——拒绝原因落 tool result、回合不中断、
// 模型读到原因自我纠正（与权限拒绝、PreToolUse 拒绝同一落点）。回调缺省不
// 装配时零行为变化。
func TestRuntimeToolExecutor_SessionToolGate(t *testing.T) {
	newRTExec := func(gate func(sessionID, toolName string) error) (*runtimeToolExecutor, *echoTool, *message.History) {
		reg := tool.NewRegistry()
		impl := &echoTool{}
		if err := reg.Register(impl); err != nil {
			t.Fatalf("register tool: %v", err)
		}
		history := message.NewHistory()
		rtExec := &runtimeToolExecutor{
			executor:  tool.NewExecutor(reg, nil),
			hooks:     &runtimeHookAdapter{},
			history:   history,
			host:      "localhost",
			sessionID: "sess-1",
			toolGate:  gate,
		}
		return rtExec, impl, history
	}
	newCall := func() model.ToolCall {
		return model.ToolCall{ID: "c1", Name: "echo", Arguments: map[string]any{"text": "hi"}}
	}

	t.Run("gate denial lands as tool result without executing", func(t *testing.T) {
		rtExec, impl, history := newRTExec(func(sessionID, toolName string) error {
			if sessionID != "sess-1" || toolName != "echo" {
				t.Fatalf("gate received session=%q tool=%q", sessionID, toolName)
			}
			return errors.New("协调者不亲自动手：请改用 create_thread 派发线程执行")
		})
		res, err := rtExec.Execute(context.Background(), newCall())
		if err == nil {
			t.Fatal("expected gate denial error")
		}
		if !errors.Is(err, ErrToolUseDenied) {
			t.Fatalf("expected ErrToolUseDenied, got %v", err)
		}
		if impl.calls != 0 {
			t.Fatalf("expected tool not to execute, got %d calls", impl.calls)
		}
		msgs := history.All()
		if len(msgs) != 1 {
			t.Fatalf("expected tool result in history, got %d entries", len(msgs))
		}
		if len(msgs[0].ToolCalls) != 1 {
			t.Fatalf("expected tool history entry, got %+v", msgs[0])
		}
		var payload map[string]string
		if unmarshalErr := json.Unmarshal([]byte(msgs[0].ToolCalls[0].Result), &payload); unmarshalErr != nil {
			t.Fatalf("history tool result not valid json: %v", unmarshalErr)
		}
		if !strings.Contains(payload["error"], "create_thread") {
			t.Fatalf("denial text should guide to create_thread, got %+v", payload)
		}
		if res == nil || res.Result == nil || !strings.Contains(res.Result.Output, "create_thread") {
			t.Fatalf("call result output should carry denial text, got %+v", res)
		}
	})

	t.Run("nil gate leaves execution untouched", func(t *testing.T) {
		rtExec, impl, _ := newRTExec(nil)
		res, err := rtExec.Execute(context.Background(), newCall())
		if err != nil {
			t.Fatalf("expected normal execution, got error: %v", err)
		}
		if impl.calls != 1 {
			t.Fatalf("expected tool executed once, got %d calls", impl.calls)
		}
		if res == nil || res.Result == nil || res.Result.Output != "hi" {
			t.Fatalf("unexpected result: %+v", res)
		}
	})

	t.Run("gate pass-through executes normally", func(t *testing.T) {
		rtExec, impl, _ := newRTExec(func(sessionID, toolName string) error {
			if sessionID != "sess-1" || toolName != "echo" {
				t.Fatalf("gate received session=%q tool=%q", sessionID, toolName)
			}
			return nil
		})
		if _, err := rtExec.Execute(context.Background(), newCall()); err != nil {
			t.Fatalf("expected normal execution, got error: %v", err)
		}
		if impl.calls != 1 {
			t.Fatalf("expected tool executed once, got %d calls", impl.calls)
		}
	})
}
