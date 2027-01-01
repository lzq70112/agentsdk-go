package shellmatch

import "testing"

// 票 09 回炉：剥成对引号的二遍匹配只存在于 deny 专用入口 MatchSegmentDeny。
// MatchSegment 必须保持基线语义（工具级 bash/powershell allow 白名单
// pkg/tool/builtin/bash.go 与 pkg/api/session_sandbox.go 走本入口）——
// `e""val` 形态对 allow 不得命中，防止将来误接扩大放行面。
func TestMatchSegmentDoesNotStripQuotes(t *testing.T) {
	p := Compile("eval:*")
	if p.MatchSegment(`e""val x`) {
		t.Error("MatchSegment must not match quote-split form (allow baseline)")
	}
	if !p.MatchSegmentDeny(`e""val x`) {
		t.Error("MatchSegmentDeny must match quote-split form (deny, GB-202)")
	}
	if !p.MatchSegment("eval x") {
		t.Error("plain form must match both entries")
	}
}
