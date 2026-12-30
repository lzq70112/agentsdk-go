package api

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/config"
	"github.com/lzq70112/agentsdk-go/pkg/model"
)

// checkpointTestRuntime 构造启用快照且权限模式全直通的 runtime（默认 settings
// 的 askBeforeRunningTools 会把 write 转审批，无桥即拒，工具根本不会执行）。
func checkpointTestRuntime(t *testing.T, root, store string, mdl model.Model) *Runtime {
	t.Helper()
	return checkpointTestRuntimeNamed(t, root, store, mdl, []string{"read", "write", "edit"})
}

// checkpointTestRuntimeNamed 同上但允许指定内置工具清单（票 07：NotebookEdit
// 验收需把新工具加入启用面）。
func checkpointTestRuntimeNamed(t *testing.T, root, store string, mdl model.Model, tools []string) *Runtime {
	t.Helper()
	rt, err := New(nil, Options{
		ProjectRoot:         root,
		Model:               mdl,
		EnabledBuiltinTools: tools,
		RulesEnabled:        boolPtr(false),
		checkpointStore:     store,
		SettingsOverrides: &config.Settings{
			Permissions: &config.PermissionsConfig{DefaultMode: "bypassPermissions"},
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	return rt
}

// 票 05-①：每次 turn 的写类工具（write/edit）执行前自动快照。
func TestWriteToolCreatesCheckpointBeforeExecution(t *testing.T) {
	root := t.TempDir()
	store := t.TempDir()
	mdl := &stubModel{responses: []*model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID: "t1", Name: "write", Arguments: map[string]any{
				"file_path": "a.txt", "content": "written",
			},
		}}}},
		{Message: model.Message{Role: "assistant", Content: "done"}},
	}}
	rt := checkpointTestRuntime(t, root, store, mdl)

	if _, err := rt.Run(nil, Request{SessionID: "s-ckpt", Prompt: "write a file"}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	// 写前快照：a.txt 尚不存在 → 快照记录 deleted。
	snaps, err := rt.ListCheckpoints("s-ckpt")
	if err != nil {
		t.Fatalf("ListCheckpoints: %v", err)
	}
	if len(snaps) != 1 {
		t.Fatalf("checkpoints = %d, want 1", len(snaps))
	}
	if _, err := os.Stat(filepath.Join(root, "a.txt")); err != nil {
		t.Fatalf("write tool did not create file: %v", err)
	}
}

// 票 05-②：编辑→快照→再编辑→Rewind→文件内容恢复且后续转写连续。
func TestRewindRestoresFilesAndKeepsTranscript(t *testing.T) {
	root := t.TempDir()
	store := t.TempDir()
	file := filepath.Join(root, "a.txt")
	if err := os.WriteFile(file, []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	mdl := &stubModel{responses: []*model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID: "t0", Name: "read", Arguments: map[string]any{"file_path": "a.txt"},
		}}}},
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID: "t1", Name: "write", Arguments: map[string]any{
				"file_path": "a.txt", "content": "v2",
			},
		}}}},
		{Message: model.Message{Role: "assistant", Content: "turn done"}},
	}}
	rt := checkpointTestRuntime(t, root, store, mdl)

	if _, err := rt.Run(nil, Request{SessionID: "s-rw", Prompt: "rewrite"}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := mustRead(t, file); got != "v2" {
		t.Fatalf("precondition: file = %q, want v2", got)
	}

	snap, err := rt.Rewind("s-rw", 1)
	if err != nil {
		t.Fatalf("Rewind: %v", err)
	}
	if snap == nil || snap.ID != 1 {
		t.Fatalf("Rewind snapshot = %+v, want ID 1", snap)
	}
	if got := mustRead(t, file); got != "v1" {
		t.Fatalf("after rewind file = %q, want v1", got)
	}
	// 后续转写连续：rewind 后历史仍可继续 Run。
	mdl.responses = []*model.Response{{Message: model.Message{Role: "assistant", Content: "continued"}}}
	if _, err := rt.Run(nil, Request{SessionID: "s-rw", Prompt: "continue"}); err != nil {
		t.Fatalf("Run after rewind: %v", err)
	}
}

// 未配置快照库时 Rewind 返回明确错误（行为开关缺失可诊断）。
func TestRewindWithoutStoreFails(t *testing.T) {
	rt := newTestRuntime(t, staticModel{content: "ok"}, CompactConfig{})
	if _, err := rt.Rewind("s-x", 1); err == nil {
		t.Fatal("Rewind without checkpoint store should fail")
	}
	if _, err := rt.ListCheckpoints("s-x"); err == nil {
		t.Fatal("ListCheckpoints without checkpoint store should fail")
	}
}

// 票 05-②：rewind 后 edit 不被 stale 指纹误拒——rewind 作废 FileState 条目，
// 模型重新 read 后 edit 应成功（否则守卫按 write 后的旧指纹判"外部修改"拒绝）。
func TestRewindThenEditSucceedsAfterReread(t *testing.T) {
	root := t.TempDir()
	store := t.TempDir()
	file := filepath.Join(root, "a.txt")
	if err := os.WriteFile(file, []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	mdl := &stubModel{responses: []*model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID: "t0", Name: "read", Arguments: map[string]any{"file_path": "a.txt"},
		}}}},
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID: "t1", Name: "write", Arguments: map[string]any{
				"file_path": "a.txt", "content": "v2",
			},
		}}}},
		{Message: model.Message{Role: "assistant", Content: "turn done"}},
		// rewind 后的续跑：重新 read 再 edit，edit 应正常落盘。
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID: "t2", Name: "read", Arguments: map[string]any{"file_path": "a.txt"},
		}}}},
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID: "t3", Name: "edit", Arguments: map[string]any{
				"file_path": "a.txt", "old_string": "v1", "new_string": "v3",
			},
		}}}},
		{Message: model.Message{Role: "assistant", Content: "edited"}},
	}}
	rt := checkpointTestRuntime(t, root, store, mdl)

	if _, err := rt.Run(nil, Request{SessionID: "s-rw2", Prompt: "rewrite"}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if _, err := rt.Rewind("s-rw2", 1); err != nil {
		t.Fatalf("Rewind: %v", err)
	}
	if got := mustRead(t, file); got != "v1" {
		t.Fatalf("after rewind file = %q, want v1", got)
	}
	if _, err := rt.Run(nil, Request{SessionID: "s-rw2", Prompt: "continue"}); err != nil {
		t.Fatalf("Run after rewind: %v", err)
	}
	if got := mustRead(t, file); got != "v3" {
		t.Fatalf("after post-rewind edit file = %q, want v3 (edit was wrongly rejected or misapplied)", got)
	}
}

// 票 05-②：会话终止（ClearSession/容量淘汰）即清盘——磁盘上的会话快照目录
// 一并删除，防快照库无限增长。
func TestSessionReleaseCleansDiskSnapshots(t *testing.T) {
	root := t.TempDir()
	store := t.TempDir()
	rt := checkpointTestRuntime(t, root, store, &stubModel{responses: []*model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID: "t1", Name: "write", Arguments: map[string]any{
				"file_path": "a.txt", "content": "x",
			},
		}}}},
		{Message: model.Message{Role: "assistant", Content: "done"}},
	}})
	if _, err := rt.Run(nil, Request{SessionID: "s-gc", Prompt: "write"}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	sessDir := filepath.Join(store, "s-gc")
	if _, err := os.Stat(sessDir); err != nil {
		t.Fatalf("session snapshot dir should exist before release: %v", err)
	}
	if !rt.ClearSession("s-gc") {
		t.Fatal("ClearSession = false")
	}
	if _, err := os.Stat(sessDir); !os.IsNotExist(err) {
		t.Fatalf("session snapshot dir should be removed after ClearSession, stat err = %v", err)
	}
}

func mustRead(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}

// 票 14 遗留修复：宿主用结构体字面量装配 New（本项目宿主 im-robot 的装配
// 方式）时，必须能经导出字段 CheckpointStore 启用快照库——WithCheckpointStore
// 是 func(*Options)，对字面量装配无应用通道。断言：传目录即产快照，不传
// （空串）则 ListCheckpoints 报「未启用」可诊断错误，行为与未接线时一致。
func TestCheckpointStoreExportedField(t *testing.T) {
	root := t.TempDir()
	store := t.TempDir()
	mdl := &stubModel{responses: []*model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID: "t1", Name: "write", Arguments: map[string]any{
				"file_path": "a.txt", "content": "x",
			},
		}}}},
		{Message: model.Message{Role: "assistant", Content: "done"}},
	}}
	rt, err := New(nil, Options{
		ProjectRoot:     root,
		Model:           mdl,
		EnabledBuiltinTools: []string{"write"},
		CheckpointStore: store,
		SettingsOverrides: &config.Settings{
			Permissions: &config.PermissionsConfig{DefaultMode: "bypassPermissions"},
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	if _, err := rt.Run(nil, Request{SessionID: "s-exp", Prompt: "write"}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	snaps, err := rt.ListCheckpoints("s-exp")
	if err != nil || len(snaps) != 1 {
		t.Fatalf("ListCheckpoints with exported CheckpointStore = %v, %v; want 1 snapshot", snaps, err)
	}

	// 未传（空串）：不启用，ListCheckpoints 报可诊断错误。
	rtOff, err := New(nil, Options{
		ProjectRoot:     root,
		Model:           mdl,
		EnabledBuiltinTools: []string{"write"},
		SettingsOverrides: &config.Settings{
			Permissions: &config.PermissionsConfig{DefaultMode: "bypassPermissions"},
		},
	})
	if err != nil {
		t.Fatalf("New(off): %v", err)
	}
	t.Cleanup(func() { _ = rtOff.Close() })
	if _, err := rtOff.ListCheckpoints("s-exp"); err == nil {
		t.Fatal("ListCheckpoints without CheckpointStore should fail (diagnosable)")
	}
}

// 票 07：NotebookEdit 落盘前自动快照、Rewind 恢复 notebook 原文（写入面
// full-parity checkpoint 语义覆盖新工具）。
func TestNotebookEditCheckpointAndRewind(t *testing.T) {
	root := t.TempDir()
	store := t.TempDir()
	const nbOriginal = "{\"cells\":[{\"cell_type\":\"code\",\"id\":\"c1\",\"metadata\":{},\"source\":[\"print(1)\\n\"]}],\"nbformat\":4}"
	nbPath := filepath.Join(root, "nb.ipynb")
	if err := os.WriteFile(nbPath, []byte(nbOriginal), 0o644); err != nil {
		t.Fatal(err)
	}
	mdl := &stubModel{responses: []*model.Response{
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID: "t0", Name: "read", Arguments: map[string]any{"file_path": "nb.ipynb"},
		}}}},
		{Message: model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{
			ID: "t1", Name: "NotebookEdit", Arguments: map[string]any{
				"notebook_path": "nb.ipynb", "cell_id": "c1", "new_source": "print(2)",
			},
		}}}},
		{Message: model.Message{Role: "assistant", Content: "turn done"}},
	}}
	rt := checkpointTestRuntimeNamed(t, root, store, mdl, []string{"read", "write", "edit", "NotebookEdit"})
	if _, err := rt.Run(nil, Request{SessionID: "s-nb", Prompt: "edit notebook"}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	snaps, err := rt.ListCheckpoints("s-nb")
	if err != nil {
		t.Fatalf("ListCheckpoints: %v", err)
	}
	if len(snaps) != 1 {
		t.Fatalf("checkpoints = %d, want 1", len(snaps))
	}
	data, err := os.ReadFile(nbPath)
	if err != nil || !strings.Contains(string(data), "print(2)") {
		t.Fatalf("notebook edit not applied: %v %s", err, data)
	}
	if _, err := rt.Rewind("s-nb", snaps[0].ID); err != nil {
		t.Fatalf("Rewind: %v", err)
	}
	data, err = os.ReadFile(nbPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != nbOriginal {
		t.Fatalf("rewind did not restore notebook: %s", data)
	}
}
