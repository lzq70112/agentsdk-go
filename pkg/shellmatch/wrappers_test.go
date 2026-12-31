package shellmatch

import "testing"

// 票 01：官方 Claude Code 在权限分析前剥掉 shell 包装器
// （timeout/time/nice/nohup/stdbuf/command/builtin），令
// Bash(npm test *) 命中 timeout 30 npm test 等形态。
// allow 语义剥（包装后的名单内命令仍免审批），deny 语义同剥
// （deny 不因包装逃逸）。command -v 查询形态不剥；
// timeout 带选项且无法可靠识别目标时整段不匹配（走审批，宁严勿松）。

func TestMatchSegmentStripsWrappers(t *testing.T) {
	p := Compile("npm test *")
	if !p.MatchSegment("timeout 30 npm test") {
		t.Error("timeout 30 npm test should match npm test *")
	}
	if !p.MatchSegment("nice npm test") {
		t.Error("nice npm test should match npm test *")
	}
	if !p.MatchSegment("nohup npm test &") {
		t.Error("nohup npm test & should match npm test *")
	}
	if !p.MatchSegment("time npm test") {
		t.Error("time npm test should match npm test *")
	}
	if !p.MatchSegment("stdbuf -oL npm test") {
		t.Error("stdbuf -oL npm test should match npm test *")
	}
	if !p.MatchSegment("builtin npm test") {
		t.Error("builtin npm test should match npm test *")
	}
	// 叠加形态：多层包装连续剥离。
	if !p.MatchSegment("nohup nice timeout 30 npm test") {
		t.Error("stacked wrappers should still match")
	}
}

func TestMatchCommandAllStripsWrappers(t *testing.T) {
	p := Compile("npm test *")
	if !p.MatchCommandAll("nohup npm test &") {
		t.Error("MatchCommandAll should strip nohup wrapper")
	}
}

func TestDenyEscapesThroughWrapper(t *testing.T) {
	// deny 语义同剥：deny Bash(rm *) 不得因 nohup 包装逃逸。
	p := Compile("rm *")
	if !p.MatchSegment("nohup rm -rf x") {
		t.Error("deny rm * must still match nohup rm -rf x")
	}
}

func TestCommandVQueryNotStripped(t *testing.T) {
	p := Compile("git *")
	if p.MatchSegment("command -v git") {
		t.Error("command -v git is a query form and must not match git *")
	}
}

func TestTimeoutWithOptionsNotMatched(t *testing.T) {
	p := Compile("npm test *")
	// 票面 AC：timeout -k 5 npm test 走审批——带选项时无法可靠区分
	// 选项参数与目标命令，整段不匹配（宁严勿松）。
	if p.MatchSegment("timeout -k 5 npm test") {
		t.Error("timeout with options must not match (walk approval)")
	}
	if p.MatchSegment("timeout 30") {
		t.Error("timeout 30 alone must not match npm test *")
	}
}
