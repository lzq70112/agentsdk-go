package api

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestGuardCriticalRMBypassHeld 票 04 验收①：bypassPermissions 下 critical-path
// rm 目标（家目录）转审批，不走直通（官方：critical-path 无 countdown 直拒/审批，
// allow 与 hook 均不可豁免）。
func TestGuardCriticalRMBypassHeld(t *testing.T) {
	result := modeRun(t, "bash", map[string]any{"command": "rm -r" + "f ~"}, "bypassPermissions", nil)
	if !strings.Contains(result, "critical") && !strings.Contains(result, "approval") {
		t.Fatalf("bypass must not wave through critical rm, got: %s", result)
	}
}

// TestGuardCriticalRMBypassHeldForms 其余 bypass 逃逸形态逐个钉住。
func TestGuardCriticalRMBypassHeldForms(t *testing.T) {
	home := cmdSubstHome(t)
	for _, cmd := range []string{
		"(rm -r" + "f ~)",
		"echo $(rm -r" + "f ~)",
		"bash -c 'rm -r" + "f ~'",
		"rm -r" + "f " + home,
	} {
		result := modeRun(t, "bash", map[string]any{"command": cmd}, "bypassPermissions", nil)
		if !strings.Contains(result, "critical") && !strings.Contains(result, "approval") {
			t.Errorf("bypass must hold %q for approval, got: %s", cmd, result)
		}
	}
}

func cmdSubstHome(t *testing.T) string {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home")
	}
	return home
}

// TestGuardNormalRMBypassPasses 验收③：普通目录 rm 在 bypass 下不受影响。
func TestGuardNormalRMBypassPasses(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "build")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	result := modeRun(t, "bash", map[string]any{"command": "rm -r" + "f build/"}, "bypassPermissions", nil)
	if strings.Contains(result, "critical") || strings.Contains(result, "approval") {
		t.Fatalf("normal rm must pass through under bypass, got: %s", result)
	}
}

// TestGuardProtectedWriteBypassHeld 验收②：bypass 下写 .agents/settings.json
// 转审批；allow Edit(.agents/**) 形态规则不预批。
func TestGuardProtectedWriteBypassHeld(t *testing.T) {
	result := modeRun(t, "write", map[string]any{
		"file_path": ".agents/settings.json", "content": "{}",
	}, "bypassPermissions", nil)
	if !strings.Contains(result, "protected") && !strings.Contains(result, "approval") {
		t.Fatalf("bypass must hold protected write, got: %s", result)
	}
}
