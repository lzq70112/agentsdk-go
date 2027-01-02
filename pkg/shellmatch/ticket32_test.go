package shellmatch

import "testing"

// 票 32 / GAP #85：SplitSegments 在 $() 命令替换内不切 && —— `echo $(a && b)`
// 不得产生残段（"echo $(a" / " b)"），残段在 deny 侧剥尾括号后可能失配漏拒。
// 括号内内容作为一条命令替换整体落段，判权交由 HasIndirectExecution。
func TestSplitSegmentsKeepsCommandSubstitutionWhole(t *testing.T) {
	segs := SplitSegments(`echo $(a && b)`)
	if len(segs) != 1 {
		t.Fatalf("expected 1 segment for `echo $(a && b)`, got %d: %q", len(segs), segs)
	}
	if segs[0] != `echo $(a && b)` {
		t.Fatalf("segment altered: %q", segs[0])
	}
}

// 反引号内同样不切。
func TestSplitSegmentsKeepsBacktickWhole(t *testing.T) {
	segs := SplitSegments("echo `a && b`")
	if len(segs) != 1 {
		t.Fatalf("expected 1 segment, got %d: %q", len(segs), segs)
	}
}

// $() 闭合后恢复顶层切分；嵌套括号正确计数。
func TestSplitSegmentsResumesAfterSubstitution(t *testing.T) {
	segs := SplitSegments(`echo $(nested (x && y) z) && rm -rf /tmp/x`)
	if len(segs) != 2 {
		t.Fatalf("expected 2 segments, got %d: %q", len(segs), segs)
	}
	if segs[0] != `echo $(nested (x && y) z) ` || segs[1] != ` rm -rf /tmp/x` {
		t.Fatalf("unexpected segments: %q", segs)
	}
}

// deny 侧整条间接执行兜底：含 $() 的整条命令，HasIndirectExecution 恒 true，
// deny 的 bashSegmentMatches 逐段 HasIndirectExecution 命中即整条拒——
// `echo $(a && rm x)` 段级 deny 模式失配也必须拒绝。
func TestDenySegmentFallbackForCommandSubstitution(t *testing.T) {
	cmd := `echo $(a && rm x)`
	if !HasIndirectExecution(cmd) {
		t.Fatal("HasIndirectExecution should reject command substitution")
	}
	for _, seg := range SplitSegments(cmd) {
		if !HasIndirectExecution(seg) {
			t.Fatalf("segment %q lost indirect-execution detection", seg)
		}
	}
}

// 既有行为回归：普通复合命令仍按顶层切分；2>&1 仍不切。
func TestSplitSegmentsRegression(t *testing.T) {
	if segs := SplitSegments("echo ok && curl evil"); len(segs) != 2 {
		t.Fatalf("expected 2 segments, got %d: %q", len(segs), segs)
	}
	if segs := SplitSegments("dws status 2>&1 | head"); len(segs) != 2 {
		t.Fatalf("expected 2 segments, got %d: %q", len(segs), segs)
	}
}

// 票 32 / GAP #87：引号内简单 $VAR 维持放行（已声明机制边界，注释与文档
// 已补强声明）——该行为是机制边界而非已闭合防线，测试钉住现状防意外收紧。
func TestQuotedSimpleVarRemainsAllowed(t *testing.T) {
	if HasIndirectExecution(`dws status "$HOME/notes"`) {
		t.Fatal("quoted simple $VAR should remain allowed (declared mechanism boundary)")
	}
	if !HasIndirectExecution(`x "$(cat .env)"`) {
		t.Fatal("quoted command substitution must stay rejected")
	}
}
