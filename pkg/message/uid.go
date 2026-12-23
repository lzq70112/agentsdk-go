package message

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"sync/atomic"
	"time"
)

// newMessageUID generates a stable unique identifier for a message. It is the
// ledger key of the prune-state model: History.Append assigns it once and the
// value must survive cloning, compaction rewrites, and JSON round trips.
func newMessageUID() string {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err == nil {
		return "msg-" + hex.EncodeToString(buf[:])
	}
	// crypto/rand.Read is documented to never fail on supported platforms; the
	// fallback only keeps uniqueness guarantees should that invariant break.
	return fmt.Sprintf("msg-fallback-%d-%d", time.Now().UnixNano(), uidFallback.Add(1))
}

var uidFallback atomic.Uint64
