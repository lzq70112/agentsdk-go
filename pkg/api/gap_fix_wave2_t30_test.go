package api

import (
	"strings"
	"testing"
	"time"
)

// 票 30 #79：thrashing/idle 记账 map 在长寿宿主下缓慢泄漏，超限后条目数必须封顶。
func TestThrashingStatesCapped(t *testing.T) {
	s := newSessionThrashingStates()
	if maxTrackedSessions >= 2*maxTrackedSessions {
		t.Fatalf("sanity")
	}
	// 整体重置语义：第 cap+1 次插入触发清空，之后重新积累，最终条目数 ≤ cap。
	for i := 0; i < maxTrackedSessions+16; i++ {
		s.recordFailure(sessionKeyForIndex(i))
	}
	if len(s.state) > maxTrackedSessions {
		t.Fatalf("thrashing map leaked: got %d entries, cap %d", len(s.state), maxTrackedSessions)
	}
	if len(s.state) != 16 {
		t.Fatalf("expected reset-then-refill semantics: got %d entries, want 16", len(s.state))
	}
	if len(s.notified) > maxTrackedSessions {
		t.Fatalf("notified map leaked: got %d entries, cap %d", len(s.notified), maxTrackedSessions)
	}
}

// 票 30 #79：idle 记账 map 同样封顶。
func TestIdleTimesCapped(t *testing.T) {
	s := newSessionIdleTimes()
	for i := 0; i < maxTrackedSessions+16; i++ {
		s.touch(sessionKeyForIndex(i))
	}
	if len(s.last) != 16 {
		t.Fatalf("idle map reset-then-refill: got %d entries, want 16 (cap %d)", len(s.last), maxTrackedSessions)
	}
	if _, ok := s.since(sessionKeyForIndex(maxTrackedSessions), time.Now()); !ok {
		t.Fatalf("expected a live entry after reset")
	}
}

// 票 30 #79：默认 allowlist 不含私网段（10.0.0.0/8 等）。
func TestDefaultNetworkAllowListPrivateRanges(t *testing.T) {
	got := defaultNetworkAllowList(EntryPointCLI)
	joined := strings.Join(got, ",")
	if strings.Contains(joined, "10.") || strings.Contains(joined, "192.168.") || strings.Contains(joined, "172.16.") {
		t.Fatalf("default allowlist must not allow private ranges: %q", joined)
	}
	if !strings.Contains(joined, "::1") {
		t.Fatalf("default allowlist must keep ::1: %q", joined)
	}
}

func sessionKeyForIndex(i int) string {
	const digits = "0123456789abcdef"
	return string(digits[(i>>12)%16]) + string(digits[(i>>8)%16]) + string(digits[(i>>4)%16]) + string(digits[i%16])
}
