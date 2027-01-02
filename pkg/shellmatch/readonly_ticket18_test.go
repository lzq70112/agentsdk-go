package shellmatch

import "testing"

// 票 T18/#49：readonly 判定 `cd ..` 一律置 sawNonLocalCd（宁严勿松——父目录
// 更在工作目录之外，豁免与设计注释矛盾）。
func TestReadOnlyCdDotDotNotExempt(t *testing.T) {
	cases := []struct {
		name string
		cmd  string
		want ReadOnlyVerdict
	}{
		{"cd .. then git", "cd .. && git status", ReadOnlyDangerous},
		{"cd .. then redirect", "cd ..; ls > out.txt", ReadOnlyDangerous},
		// cd 无参/cd . 不切目录：与只读命令组合不触发。
		{"cd bare then ls", "cd && ls", ReadOnlyYes},
		{"cd dot then ls", "cd . && ls", ReadOnlyYes},
		// cd .. 单独无写副作用：无 git/重定向组合时仍只读（与 cd /tmp/other
		// 单独出现不拦的既有口径一致——仅组合命令触发）。
		{"cd dotdot alone", "cd ..", ReadOnlyYes},
	}
	for _, tc := range cases {
		if got := ClassifyReadOnly(tc.cmd); got != tc.want {
			t.Errorf("%s: ClassifyReadOnly(%q) = %v want %v", tc.name, tc.cmd, got, tc.want)
		}
	}
}
