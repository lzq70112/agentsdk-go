package api

import (
	"context"
	"strings"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/message"
	"github.com/lzq70112/agentsdk-go/pkg/middleware"
	"github.com/lzq70112/agentsdk-go/pkg/model"
	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

// TestRunLoopReasoningEffortPassthrough 守住请求级思考档位透传：宿主在
// api.Request 上带的档位必须到达 model.Request（OpenAI 适配器再转成
// reasoning_effort 请求参数）。会话切换思考等级依赖这条链——档位是采样
// 参数不进消息前缀，透传成立才能做到切换零 KV cache 失效；空档位保持空
// （SDK 不下发参数，模型默认），不得合成占位值。
func TestRunLoopReasoningEffortPassthrough(t *testing.T) {
	cases := []struct {
		name   string
		effort string
	}{
		{name: "low", effort: "low"},
		{name: "high", effort: "high"},
		{name: "empty keeps empty", effort: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reg := tool.NewRegistry()
			exec := tool.NewExecutor(reg, nil)
			mdl := &stubModel{responses: []*model.Response{
				{Message: model.Message{Role: "assistant", Content: "done"}},
			}}
			hist := message.NewHistory()
			hist.Append(message.Message{Role: "system", Content: "intro"})
			rt := &Runtime{registry: reg, executor: exec}
			rtExec := &runtimeToolExecutor{executor: exec, hooks: &runtimeHookAdapter{}, history: hist, host: "localhost"}

			var gotReq *model.Request
			chain := middleware.NewChain([]middleware.Middleware{middleware.Funcs{
				Identifier: "capture",
				OnAfterAgent: func(_ context.Context, st *middleware.State) error {
					if req, ok := st.ModelInput.(*model.Request); ok && req != nil {
						c := *req
						gotReq = &c
					}
					return nil
				},
			}})
			prep := preparedRun{
				ctx:        context.Background(),
				prompt:     "user",
				history:    hist,
				normalized: Request{SessionID: "s", ReasoningEffort: tc.effort},
			}
			if _, err := rt.runLoop(prep, mdl, &runtimeHookAdapter{}, rtExec, chain, false); err != nil {
				t.Fatalf("runLoop: %v", err)
			}
			if gotReq == nil {
				t.Fatal("model request was not captured")
			}
			if gotReq.ReasoningEffort != tc.effort {
				t.Fatalf("model.Request.ReasoningEffort = %q, want %q", gotReq.ReasoningEffort, tc.effort)
			}
		})
	}
}

// TestTurnReasoningEffortContextHelpers 守住回合档位的 ctx 传递原语：注入后可取回，
// 未注入返回空串（子代理回落模型默认），nil ctx 不 panic。
func TestTurnReasoningEffortContextHelpers(t *testing.T) {
	ctx := WithTurnReasoningEffort(context.Background(), "medium")
	if got := TurnReasoningEffortFromContext(ctx); got != "medium" {
		t.Fatalf("effort = %q, want medium", got)
	}
	if got := TurnReasoningEffortFromContext(context.Background()); got != "" {
		t.Fatalf("uninjected effort = %q, want empty", got)
	}
	if got := TurnReasoningEffortFromContext(nil); got != "" {
		t.Fatalf("nil ctx effort = %q, want empty", got)
	}
	if got := TurnReasoningEffortFromContext(WithTurnReasoningEffort(context.Background(), " high ")); got != "high" {
		t.Fatalf("trimmed effort = %q, want high", got)
	}
}

// TestSubagentInheritsReasoningEffort 守住子代理跟随父会话档位：父回合 ctx 带
// low，派发的子代理请求必须同档——会话切换思考等级后，模型派发的子任务也按
// 新档执行（用户拍板范围），且档位经请求参数传递不污染父子任一方的消息前缀。
func TestSubagentInheritsReasoningEffort(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	mm := &recordingMockModel{responses: []model.Response{
		{Message: model.Message{Role: "assistant", Content: "sub done"}},
		{Message: model.Message{Role: "assistant", Content: "sub done 2"}},
	}}

	mainOpts := Options{
		ModelFactory:        recordingMockModelFactory{model: mm},
		ProjectRoot:         root,
		SystemPrompt:        "you are a helpful assistant",
		EnabledBuiltinTools: []string{"read"},
		AutoCompact:         CompactConfig{Enabled: false},
	}
	mainRT, err := New(ctx, mainOpts)
	if err != nil {
		t.Fatalf("create main runtime: %v", err)
	}
	defer mainRT.Close()

	st := newSubagentTool(mainRT.opts)
	st.bindRuntime(mainRT)

	execCtx := WithTurnReasoningEffort(WithToolSessionID(context.Background(), "test-session"), "low")
	if _, err := st.Execute(execCtx, map[string]any{
		"name":        "analyzer",
		"instruction": "analyze something",
	}); err != nil {
		t.Fatalf("Execute: %v", err)
	}

	mm.mu.Lock()
	defer mm.mu.Unlock()
	var subReq *model.Request
	for i := range mm.calls {
		if strings.Contains(mm.calls[i].Messages[len(mm.calls[i].Messages)-1].Content, "[Subtask]") {
			subReq = &mm.calls[i]
			break
		}
	}
	if subReq == nil {
		t.Fatal("subagent delegation request not recorded")
	}
	if subReq.ReasoningEffort != "low" {
		t.Fatalf("subagent request effort = %q, want low (inherited from parent turn)", subReq.ReasoningEffort)
	}
}
