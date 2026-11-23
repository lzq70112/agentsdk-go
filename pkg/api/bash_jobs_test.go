package api

import (
	"context"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/model"
	toolbuiltin "github.com/lzq70112/agentsdk-go/pkg/tool/builtin"
)

// TestRuntimeCloseKillsBackgroundBashJobs 主 runtime 关闭时整树终止在跑的
// 后台 bash job——job 注册表随 runtime 生命周期，Close 阻塞到任务退出。
func TestRuntimeCloseKillsBackgroundBashJobs(t *testing.T) {
	root := newClaudeProject(t)
	mdl := &stubModel{responses: []*model.Response{{Message: model.Message{Role: "assistant", Content: "ok"}}}}
	rt, err := New(context.Background(), Options{
		ProjectRoot:  root,
		ModelFactory: ModelFactoryFunc(func(context.Context) (model.Model, error) { return mdl, nil }),
	})
	if err != nil {
		t.Fatalf("runtime: %v", err)
	}

	bashImpl, err := rt.registry.Get("bash")
	if err != nil {
		t.Fatalf("get bash tool: %v", err)
	}
	bashTool, ok := bashImpl.(*toolbuiltin.BashTool)
	if !ok {
		t.Fatalf("expected *toolbuiltin.BashTool, got %T", bashImpl)
	}
	outputImpl, err := rt.registry.Get("job_output")
	if err != nil {
		t.Fatalf("get job_output tool: %v", err)
	}
	outputTool, ok := outputImpl.(*toolbuiltin.BashJobOutputTool)
	if !ok {
		t.Fatalf("expected *toolbuiltin.BashJobOutputTool, got %T", outputImpl)
	}

	res, err := bashTool.Execute(context.Background(), map[string]interface{}{
		"command":           "sleep 30",
		"run_in_background": true,
	})
	if err != nil {
		t.Fatalf("start background job: %v", err)
	}
	jobID, _ := res.Data.(map[string]interface{})["job_id"].(string)
	if jobID == "" {
		t.Fatalf("expected job_id: %v", res.Data)
	}

	if err := rt.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	outRes, err := outputTool.Execute(context.Background(), map[string]interface{}{"job_id": jobID})
	if err != nil {
		t.Fatalf("job_output after close: %v", err)
	}
	if status, _ := outRes.Data.(map[string]interface{})["status"].(string); status != "stopped" {
		t.Fatalf("expected job stopped after runtime close, got %v", outRes.Data)
	}
}
