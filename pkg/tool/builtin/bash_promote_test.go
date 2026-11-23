package toolbuiltin

import (
	"context"
	"strings"
	"testing"
)

// TestBashToolPromoteOnTimeoutReturnsJob 超时转后台：超时不杀命令而是转
// 注册表继续跑，返回 jobId 与已产出输出；随后 job_output 能拿到最终输出
// 与完成状态（语义与常规后台任务一致）。
func TestBashToolPromoteOnTimeoutReturnsJob(t *testing.T) {
	dir := cleanTempDir(t)
	bashTool := NewBashToolWithRoot(dir)
	bashTool.AllowShellMetachars(true)
	bashTool.SetPromoteOnTimeout(true)
	defer bashTool.ShutdownJobs()

	res, err := bashTool.Execute(context.Background(), map[string]interface{}{
		"command": "echo started; sleep 4; echo finished",
		"timeout": 2,
	})
	if err != nil {
		t.Fatalf("promoted execute: %v", err)
	}
	if !res.Success {
		t.Fatalf("expected success on promotion, got %v", res)
	}
	data, ok := res.Data.(map[string]interface{})
	if !ok {
		t.Fatalf("data=%T", res.Data)
	}
	jobID, _ := data["job_id"].(string)
	if jobID == "" {
		t.Fatalf("expected job_id in data: %v", data)
	}
	if !strings.Contains(res.Output, "job_id="+jobID) {
		t.Fatalf("expected job_id %s in output: %q", jobID, res.Output)
	}
	if !strings.Contains(res.Output, "started") {
		t.Fatalf("expected partial output 'started' in: %q", res.Output)
	}

	// 转后台后命令继续跑完：job_output 查询拿到最终输出与完成状态。
	outTool := NewBashJobOutputTool(bashTool)
	final := pollJobStatus(t, outTool, jobID)
	if status, _ := final.Data.(map[string]interface{})["status"].(string); status != bashJobCompleted {
		t.Fatalf("expected completed, got %v", final.Data)
	}
	if !strings.Contains(final.Output, "finished") {
		t.Fatalf("expected final output 'finished' in: %q", final.Output)
	}
}

// TestBashToolPromoteDisabledByDefault 默认关闭：超时行为与现状一致
// （杀整树、报超时错误），不转后台。
func TestBashToolPromoteDisabledByDefault(t *testing.T) {
	dir := cleanTempDir(t)
	bashTool := NewBashToolWithRoot(dir)
	defer bashTool.ShutdownJobs()

	_, err := bashTool.Execute(context.Background(), map[string]interface{}{
		"command": "sleep 5",
		"timeout": 1,
	})
	if err == nil || !strings.Contains(err.Error(), "command timeout") {
		t.Fatalf("expected command timeout error, got %v", err)
	}
}
