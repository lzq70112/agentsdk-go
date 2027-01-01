package toolbuiltin

import (
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 票 17 ⑥：sortGlobMatches stat 失败记日志可见（GA-S4-06）。
func TestSortGlobMatchesTicket17StatFailureLogs(t *testing.T) {
	var buf strings.Builder
	prevLog := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(prevLog)

	missing := filepath.Join(os.TempDir(), "ticket17-does-not-exist-9f2a")
	matches := []string{missing, "."}
	sortGlobMatches(matches)
	if !strings.Contains(buf.String(), "sort stat failed") {
		t.Fatalf("expected stat failure log, got %q", buf.String())
	}
}

// 票 17 ⑥：条目数超预算时跳过 stat，排序仍然完成（不 panic、不发散）。
func TestSortGlobMatchesTicket17Budget(t *testing.T) {
	prevLog := log.Writer()
	log.SetOutput(io.Discard)
	defer log.SetOutput(prevLog)
	matches := make([]string, 0, 1500)
	for i := 0; i < 1500; i++ {
		matches = append(matches, filepath.Join(os.TempDir(), "ticket17-budget", "f"+strings.Repeat("x", 4)+string(rune('a'+i%26))+".txt"))
	}
	sortGlobMatches(matches)
	if len(matches) != 1500 {
		t.Fatalf("len=%d", len(matches))
	}
}

// 票 17 ⑧：SetCommandLimits 传 0/负值归默认值，长度校验不失效（GA-S4-18）。
// 注：本用例只验证 validator 字段归一化，不依赖平台 shell。
func TestBashValidatorTicket17SetLimitsNormalize(t *testing.T) {
	v := &bashCommandValidator{maxCommandBytes: 32768, maxArgs: 512}
	v.SetMaxCommandBytes(0)
	v.mu.RLock()
	gotBytes := v.maxCommandBytes
	v.mu.RUnlock()
	if gotBytes != 32768 {
		t.Fatalf("SetMaxCommandBytes(0) = %d, want 32768", gotBytes)
	}

	v.SetMaxCommandBytes(-1)
	v.mu.RLock()
	gotBytes = v.maxCommandBytes
	v.mu.RUnlock()
	if gotBytes != 32768 {
		t.Fatalf("SetMaxCommandBytes(-1) = %d, want 32768", gotBytes)
	}

	v.SetMaxArgs(0)
	v.mu.RLock()
	gotArgs := v.maxArgs
	v.mu.RUnlock()
	if gotArgs != 512 {
		t.Fatalf("SetMaxArgs(0) = %d, want 512", gotArgs)
	}

	v.SetMaxCommandBytes(100)
	v.mu.RLock()
	gotBytes = v.maxCommandBytes
	v.mu.RUnlock()
	if gotBytes != 100 {
		t.Fatalf("SetMaxCommandBytes(100) = %d, want 100", gotBytes)
	}
}
