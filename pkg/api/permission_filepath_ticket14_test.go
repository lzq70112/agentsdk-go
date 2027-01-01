package api

import "testing"

// TestParseFilePathPatternRejectsWorkdirEscape 票 14 / GB-302：路径模式含
// 折出 workdir 锚点的 `..` 时编译期拒绝（归 unenforceable 告警面），配置面
// 无法写出 out-of-root 匹配的规则。锚点内的合法 `..` 形态（"a/../b" 折回
// 锚点内）不受影响；绝对模式合法子树模式不受影响。
func TestParseFilePathPatternRejectsWorkdirEscape(t *testing.T) {
	cases := []struct {
		target string
		wantOK bool
	}{
		{"../.env", false},            // 相对模式折出 workdir（GB-302 主形态）
		{"a/../../etc/passwd", false}, // 深层折出
		{"..", false},                 // 整段锚点父级
		{"src/../.env", true},         // 折回锚点内（Clean 后 src 内），放行
		{".env", true},                // gitignore 语义 basename 模式
		{"src/**", true},              // 目录形态
		{"E:\\proj\\src\\**", true},   // Windows 绝对模式
		{"C:\\..\\x", false},          // 绝对模式根外 `..` 段：畸形拒绝
		{"C:\\..\\..\\x", false},      // 同上，多段
		{"/var/../log/**", false},     // POSIX 绝对模式根外 `..` 段：畸形拒绝
		{"/var/log/**", true},         // POSIX 绝对模式
	}
	for _, tc := range cases {
		if _, _, ok := parseFilePathPattern(tc.target); ok != tc.wantOK {
			t.Errorf("parseFilePathPattern(%q) ok=%v, want %v", tc.target, ok, tc.wantOK)
		}
	}
}
