package api

import "testing"

// TestCompileRulesUnenforceableMalformedPrefix 票 14 / GB-307：畸形前缀规则
// 在 deny/allow 编译面归 unenforceable 告警，不再静默编译为恒不匹配的规则
// （静默失效会制造「已配置=已防护/已放行」假象）。
func TestCompileRulesUnenforceableMalformedPrefix(t *testing.T) {
	malformed := `Bash( "ssh" :*)`

	compiledDeny, unenfDeny := compileDenyRules([]string{malformed})
	if len(compiledDeny) != 0 || len(unenfDeny) != 1 {
		t.Fatalf("deny: want 0 compiled 1 unenforceable, got %d/%d", len(compiledDeny), len(unenfDeny))
	}

	compiledAllow, unenfAllow := compileAllowRules([]string{malformed})
	if len(compiledAllow) != 0 || len(unenfAllow) != 1 {
		t.Fatalf("allow: want 0 compiled 1 unenforceable, got %d/%d", len(compiledAllow), len(unenfAllow))
	}

	// 正常规则不受影响。
	compiledDeny, unenfDeny = compileDenyRules([]string{"Bash(ssh:*)"})
	if len(compiledDeny) != 1 || len(unenfDeny) != 0 {
		t.Fatalf("deny normal: want 1 compiled 0 unenforceable, got %d/%d", len(compiledDeny), len(unenfDeny))
	}
	compiledAllow, unenfAllow = compileAllowRules([]string{"Bash(ssh:*)"})
	if len(compiledAllow) != 1 || len(unenfAllow) != 0 {
		t.Fatalf("allow normal: want 1 compiled 0 unenforceable, got %d/%d", len(compiledAllow), len(unenfAllow))
	}
}
