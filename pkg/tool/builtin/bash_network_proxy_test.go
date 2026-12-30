package toolbuiltin

import (
	"context"
	"os"
	"strings"
	"testing"
)

// 票 07 验收①接线面：SetNetworkProxy 后子进程环境携带 HTTP(S)_PROXY（bash
// 内 curl 经白名单代理出网的前提）。三条执行路径共用 childEnv，前台路径
// 代表性覆盖即可。
func TestBashToolNetworkProxyEnvInjection(t *testing.T) {
	skipIfNoBash(t)
	dir := cleanTempDir(t)
	tool := NewBashToolWithRoot(dir)
	tool.AllowShellMetachars(true)
	tool.SetNetworkProxy("http://127.0.0.1:3128")

	res, err := tool.Execute(context.Background(), map[string]any{"command": `set | grep -i https_proxy | head -1`})
	if err != nil || res == nil {
		t.Fatalf("res=%v err=%v", res, err)
	}
	if !strings.Contains(strings.ToLower(res.Output), "http://127.0.0.1:3128") {
		t.Fatalf("proxy env not injected: %q", res.Output)
	}
}

// 未注入代理时旧行为：环境里不凭空出现 HTTP(S)_PROXY。
func TestBashToolNoProxyByDefault(t *testing.T) {
	skipIfNoBash(t)
	os.Unsetenv("HTTP_PROXY")
	os.Unsetenv("HTTPS_PROXY")
	dir := cleanTempDir(t)
	tool := NewBashToolWithRoot(dir)
	tool.AllowShellMetachars(true)

	res, err := tool.Execute(context.Background(), map[string]any{"command": `set | grep -ci _proxy || true`})
	if err != nil || res == nil {
		t.Fatalf("res=%v err=%v", res, err)
	}
	if strings.TrimSpace(res.Output) != "0" {
		t.Fatalf("default env must not contain proxy vars, got: %q", res.Output)
	}
}
