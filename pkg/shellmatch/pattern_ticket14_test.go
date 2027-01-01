package shellmatch

import "testing"

// TestPatternEnforceable 票 14 / GB-307：畸形前缀（引号内前缀）与正则编译
// 失败的规则 Enforceable()==false，调用方据此归 unenforceable 告警；正常
// 精确/前缀/通配模式不受影响。
func TestPatternEnforceable(t *testing.T) {
	cases := []struct {
		raw  string
		want bool
	}{
		{` "ssh" :*`, false},        // 引号内前缀（GB-307 主形态；Compile 收 target 不含 Tool() 包裹）
		{` "ssh" `, false},          // 引号内精确
		{"Bash(ssh:*)", true},       // 正常前缀
		{"Bash(docker ps)", true},   // 正常精确
		{"Bash(docker * ps)", true}, // 正常通配
	}
	for _, tc := range cases {
		if got := Compile(tc.raw).Enforceable(); got != tc.want {
			t.Errorf("Compile(%q).Enforceable()=%v, want %v", tc.raw, got, tc.want)
		}
	}
}
