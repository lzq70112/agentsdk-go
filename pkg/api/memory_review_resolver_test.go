package api

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/tool"
)

// TestMemoryBucketDirResolverPerSession 固化 PerSession 桶派生：memory_review
// 必须按当前会话解析桶目录（多用户 IM 下各会话只梳理自己的记忆），而非扫
// 全局桶根——扫错目录会让一个用户看到并合并另一个会话的记忆。
func TestMemoryBucketDirResolverPerSession(t *testing.T) {
	dir := t.TempDir()
	opts := Options{Memory: &MemoryOptions{Dir: dir, PerSession: true}}
	resolver := newMemoryBucketDirResolver(opts)
	if resolver == nil {
		t.Fatal("resolver must be built when memory is enabled")
	}
	ctx := WithToolSessionID(context.Background(), "dingtalk:user:123")
	got, err := resolver(ctx)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	want := filepath.Join(dir, "sessions", sanitizePathComponent("dingtalk:user:123"))
	if got != want {
		t.Fatalf("bucket dir = %q, want %q", got, want)
	}
}

// TestMemoryBucketDirResolverGlobalBucket 固化非 PerSession 语义：全局共享桶
// 模式下不分 sessions/ 子目录，直接返回 autoDir（与召回扫描的桶一致）。
func TestMemoryBucketDirResolverGlobalBucket(t *testing.T) {
	dir := t.TempDir()
	opts := Options{Memory: &MemoryOptions{Dir: dir}}
	resolver := newMemoryBucketDirResolver(opts)
	got, err := resolver(WithToolSessionID(context.Background(), "s1"))
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if got != dir {
		t.Fatalf("global bucket = %q, want %q", got, dir)
	}
}

// TestMemoryBucketDirResolverGuards 固化装配门槛：ctx 无会话 ID 时 Execute
// 阶段报错（模型收到明确失败而非静默空清单）；Memory 禁用或无目录时闭包
// 为 nil，registerTools 据此跳过注册。
func TestMemoryBucketDirResolverGuards(t *testing.T) {
	opts := Options{Memory: &MemoryOptions{Dir: t.TempDir()}}
	resolver := newMemoryBucketDirResolver(opts)
	if _, err := resolver(context.Background()); err == nil {
		t.Fatal("expected error without session id in ctx")
	}

	disabled := false
	if newMemoryBucketDirResolver(Options{Memory: &MemoryOptions{Dir: t.TempDir(), Enabled: &disabled}}) != nil {
		t.Fatal("disabled memory must yield nil resolver")
	}
	if newMemoryBucketDirResolver(Options{Memory: &MemoryOptions{Dir: " "}}) != nil {
		t.Fatal("blank dir must yield nil resolver")
	}
	if newMemoryBucketDirResolver(Options{}) != nil {
		t.Fatal("nil memory options must yield nil resolver")
	}
}

// TestMemoryReviewRegisteredAsBuiltin 固化注册面：EnabledBuiltinTools 按名
// 启用 memory_review 时工具进注册表，未启用（白名单不含）时不出现——宿主
// 的启用决定必须被尊重。
func TestMemoryReviewRegisteredAsBuiltin(t *testing.T) {
	resolver := newMemoryBucketDirResolver(Options{Memory: &MemoryOptions{Dir: t.TempDir(), PerSession: true}})
	opts := Options{
		ProjectRoot:         t.TempDir(),
		EnabledBuiltinTools: []string{"memory_review"},
	}
	opts.memoryBucketDir = resolver
	reg := tool.NewRegistry()
	if _, _, err := registerTools(reg, opts, nil, nil); err != nil {
		t.Fatalf("registerTools: %v", err)
	}
	if _, err := reg.Get("memory_review"); err != nil {
		t.Fatalf("memory_review not registered: %v", err)
	}

	optsNoMem := Options{ProjectRoot: t.TempDir(), EnabledBuiltinTools: []string{"memory_review"}}
	regNoMem := tool.NewRegistry()
	if _, _, err := registerTools(regNoMem, optsNoMem, nil, nil); err != nil {
		t.Fatalf("registerTools: %v", err)
	}
	if _, err := regNoMem.Get("memory_review"); err == nil {
		t.Fatal("memory_review must not register without memory config")
	}
}

// TestMemoryBucketDirResolverBucketKey 固化 BucketKey 透传：resolver 按当前
// 会话经 BucketKey 解析共享桶目录——漏快照会把 memory_review 指回会话私有桶，
// 梳理结果落错位置、共享召回扫不到。
func TestMemoryBucketDirResolverBucketKey(t *testing.T) {
	dir := t.TempDir()
	opts := Options{Memory: &MemoryOptions{Dir: dir, PerSession: true,
		BucketKey: func(string) string { return "project:p_x" }}}
	resolver := newMemoryBucketDirResolver(opts)
	if resolver == nil {
		t.Fatal("resolver must be built when memory is enabled")
	}
	got, err := resolver(WithToolSessionID(context.Background(), "dingtalk:user:123"))
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	want := filepath.Join(dir, "sessions", "project-p_x")
	if got != want {
		t.Fatalf("bucket dir = %q, want %q", got, want)
	}
}
