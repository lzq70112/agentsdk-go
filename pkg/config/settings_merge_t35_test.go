package config

import (
	"testing"
)

// T35 #118: cloneSettings 后改副本指针字段不得影响源（深拷贝防御缺口）。
// 覆盖 Settings 上的指针族字段：Permissions/Hooks/Sandbox/BashOutput/
// ToolOutput/MCP/StreamStall 与切片/Map。
func TestCloneSettingsDeepCopiesPointers(t *testing.T) {
	src := GetDefaultSettings()
	src.Env = map[string]string{"A": "1"}
	src.StreamStall = &StreamStallConfig{Timeout: "60s", FallbackEnabled: boolPtr(true)}
	src.ToolOutput = &ToolOutputConfig{PerToolThresholdBytes: map[string]int{"Bash": 100}}
	clone := cloneSettings(&src)

	clone.Permissions.Deny = append(clone.Permissions.Deny, "Bash(*):deny-cloned")
	if len(src.Permissions.Deny) != 0 {
		t.Fatalf("clone must not alias Permissions.Deny, src=%v", src.Permissions.Deny)
	}

	clone.Sandbox.Enabled = boolPtr(true)
	if *src.Sandbox.Enabled != false {
		t.Fatal("clone must not alias Sandbox.Enabled pointer")
	}

	clone.BashOutput.SyncThresholdBytes = intPtr(999)
	if *src.BashOutput.SyncThresholdBytes == 999 {
		t.Fatal("clone must not alias BashOutput.SyncThresholdBytes pointer")
	}

	clone.Env["T35-KEY"] = "cloned"
	if _, ok := src.Env["T35-KEY"]; ok {
		t.Fatal("clone must not alias Env map")
	}

	clone.StreamStall.Timeout = "9s"
	if src.StreamStall.Timeout == "9s" {
		t.Fatal("clone must not alias StreamStall pointer struct")
	}
	if *clone.StreamStall.FallbackEnabled != true {
		t.Fatal("clone must carry StreamStall values")
	}

	clone.ToolOutput.PerToolThresholdBytes["X"] = 1
	if src.ToolOutput.PerToolThresholdBytes["X"] != 0 {
		t.Fatal("clone must not alias ToolOutput map")
	}

	clone.UnknownKeys = append(clone.UnknownKeys, "x")
	if len(src.UnknownKeys) != 0 {
		t.Fatal("clone must not alias UnknownKeys slice")
	}
}
