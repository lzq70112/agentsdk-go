package toolbuiltin

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// 票 16：能 Stat 到不等于能执行——MSIX 占位 stub（0 字节 reparse 点）
// 不得被选为 pwsh；探测须跳过 stub，继续尝试后续有效候选。
func TestPowerShellResolverSkipsMSIXStubTicket16(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("windows-only resolver semantics")
	}
	dir := t.TempDir()

	// 候选①：0 字节 stub（模拟 MSIX AppExecutionAlias 占位）。
	stubDir := filepath.Join(dir, "WindowsApps")
	if err := os.MkdirAll(stubDir, 0o755); err != nil {
		t.Fatal(err)
	}
	stub := filepath.Join(stubDir, "pwsh.exe")
	if err := os.WriteFile(stub, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	// 候选②：后续有效候选（非空普通文件）。
	valid := filepath.Join(dir, "pwsh.exe")
	if err := os.WriteFile(valid, []byte("fake-but-nonempty"), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Setenv("AGENTSDK_PWSH_EXECUTABLE", "")
	t.Setenv("ProgramFiles", "")
	t.Setenv("ProgramFiles(x86)", "")
	t.Setenv("LOCALAPPDATA", stubDir)
	t.Setenv("SystemRoot", "")
	// 逃过 LOCALAPPDATA 之后的固定候选也指向本测试目录里的有效文件。
	origCandidates := powerShellExtraCandidates
	powerShellExtraCandidates = []string{valid}
	defer func() { powerShellExtraCandidates = origCandidates }()

	path, err := resolvePowerShellExecutable()
	if err != nil {
		t.Fatalf("resolver should skip stub and pick valid candidate: %v", err)
	}
	if path != valid {
		t.Fatalf("must skip 0-byte MSIX stub, picked %q", path)
	}
}
