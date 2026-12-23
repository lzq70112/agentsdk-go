package message

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"
)

// 票 01（Transcript/Context 分离）地基：Message UID 是修剪状态模型的记账主键。
// History.Append 分配、已有则保留；Replace 承接落盘加载与压缩回写，只保留不分配——
// 旧历史无 UID 的消息必须保持无 UID（保守口径：一律豁免修剪，行为等价于现状全量保留）。

func TestHistoryAppendAssignsUniqueUID(t *testing.T) {
	h := NewHistory()
	h.Append(Message{Role: "user", Content: "a"})
	h.Append(Message{Role: "assistant", Content: "b"})

	snapshot := h.All()
	for i, msg := range snapshot {
		if msg.UID == "" {
			t.Fatalf("message %d appended without UID", i)
		}
		if !strings.HasPrefix(msg.UID, "msg-") {
			t.Fatalf("message %d UID %q lacks msg- prefix", i, msg.UID)
		}
	}
	if snapshot[0].UID == snapshot[1].UID {
		t.Fatalf("distinct appends share UID %q", snapshot[0].UID)
	}
}

func TestHistoryAppendPreservesExistingUID(t *testing.T) {
	// 序列化回读路径：主仓从 history.json 反序列化后再 Append 回 History，
	// 已有 UID 必须原样保留，否则修剪记账跨重启断链。
	h := NewHistory()
	h.Append(Message{UID: "msg-fixed", Role: "user", Content: "a"})

	snapshot := h.All()
	if len(snapshot) != 1 || snapshot[0].UID != "msg-fixed" {
		t.Fatalf("existing UID lost: %+v", snapshot)
	}
}

func TestHistoryUIDSurvivesJSONRoundTrip(t *testing.T) {
	// 主仓序列化为直接 json.Marshal([]message.Message)（无 DTO），UID 字段必须
	// 零改动带出：marshal 写入、unmarshal 回读后保持稳定。
	h := NewHistory()
	h.Append(Message{Role: "user", Content: "a"})
	h.Append(Message{UID: "msg-fixed", Role: "assistant", Content: "b"})
	original := h.All()

	data, err := json.Marshal(original)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(data), `"UID":"msg-`) {
		t.Fatalf("marshaled history lacks UID field: %s", data)
	}

	var back []Message
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(back) != len(original) {
		t.Fatalf("round trip length changed: %d -> %d", len(original), len(back))
	}
	for i := range original {
		if back[i].UID != original[i].UID {
			t.Fatalf("message %d UID not stable across round trip: %q -> %q", i, original[i].UID, back[i].UID)
		}
	}
}

func TestHistoryLegacyMessagesWithoutUIDStayPruneExempt(t *testing.T) {
	// 保守口径：旧 history.json 无 UID 键，加载（Replace）与序列化往返后消息
	// 依旧无 UID——修剪机制据此将其豁免，存量会话行为等价于全量保留。
	legacy := `[{"Role":"user","Content":"old"},{"Role":"assistant","Content":"old-reply"}]`
	var msgs []Message
	if err := json.Unmarshal([]byte(legacy), &msgs); err != nil {
		t.Fatalf("unmarshal legacy history: %v", err)
	}
	for i, msg := range msgs {
		if msg.UID != "" {
			t.Fatalf("legacy message %d unexpectedly got UID %q", i, msg.UID)
		}
	}

	h := NewHistory()
	h.Replace(msgs)
	for i, msg := range h.All() {
		if msg.UID != "" {
			t.Fatalf("Replace assigned UID %q to legacy message %d; legacy messages must stay prune-exempt", msg.UID, i)
		}
	}
}

func TestHistoryConcurrentAppendUIDsUnique(t *testing.T) {
	h := NewHistory()
	const perGoroutine, goroutines = 20, 4
	var wg sync.WaitGroup
	wg.Add(goroutines)
	for g := 0; g < goroutines; g++ {
		go func() {
			defer wg.Done()
			for i := 0; i < perGoroutine; i++ {
				h.Append(Message{Role: "user", Content: "msg"})
			}
		}()
	}
	wg.Wait()

	seen := make(map[string]struct{}, perGoroutine*goroutines)
	for _, msg := range h.All() {
		if msg.UID == "" {
			t.Fatal("concurrent append produced empty UID")
		}
		if _, dup := seen[msg.UID]; dup {
			t.Fatalf("duplicate UID %q across concurrent appends", msg.UID)
		}
		seen[msg.UID] = struct{}{}
	}
}
