package toolbuiltin

import (
	"os"
	"runtime"
	"strings"
	"testing"
)

func TestEnsureBashOutputDirEmpty(t *testing.T) {
	if err := ensureBashOutputDir(" "); err == nil {
		t.Fatalf("expected empty dir error")
	}
}

func TestResolveRootDeletedCwd(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("windows does not allow removing current working directory")
	}
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	tmp := t.TempDir()
	if err := os.Chdir(tmp); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	if err := os.RemoveAll(tmp); err != nil {
		t.Fatalf("remove: %v", err)
	}
	defer func() { _ = os.Chdir(cwd) }()

	if got := resolveRoot(""); strings.TrimSpace(got) == "" {
		t.Fatalf("expected fallback root")
	}
}
