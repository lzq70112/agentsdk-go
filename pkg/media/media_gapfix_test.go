package media

import (
	"strings"
	"testing"
)

// 票 40 #115：超大输入直接拒绝（含尺寸信息）。
func TestProcessRejectsOversizedInput(t *testing.T) {
	huge := make([]byte, MaxInputBytes+1)
	_, err := Process(huge)
	if err == nil || !strings.Contains(err.Error(), "拒绝处理") {
		t.Fatalf("expected oversized rejection, err=%v", err)
	}
}
