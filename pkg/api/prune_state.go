package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
)

// PruneAction is one irreversible pruning decision recorded for a message,
// identified by its Message UID. Decisions are pure functions of the UID:
// once made they are fixed, only ever extend monotonically over time, and
// never rebound — the state-layer guarantee behind the KV-cache rule that
// prune rounds must not rewrite the same prefix twice.
type PruneAction string

const (
	// PruneActionImageBlocks marks that the image content blocks of a message
	// have been stripped from the assembled model context.
	PruneActionImageBlocks PruneAction = "image_blocks_stripped"
	// PruneActionToolResult marks that an oversized tool result has been
	// truncated (full text persisted on the transcript side).
	PruneActionToolResult PruneAction = "tool_result_truncated"
	// PruneActionReasoning marks that the reasoning content of a message has
	// been cleared from the assembled context. Recorded by idle pruning (see
	// micro_compact.go idlePruneMessageGain, only when reasoning is non-empty)
	// and applied by the assembler (context_assembler.go); the transcript body
	// is never touched.
	PruneActionReasoning PruneAction = "reasoning_cleared"
)

// knownPruneActions closes the Record entry point: unknown actions are only
// allowed to enter via RestorePruneState so that decisions written by newer
// versions survive downgrade/upgrade round trips instead of rebounding.
var knownPruneActions = map[PruneAction]struct{}{
	PruneActionImageBlocks: {},
	PruneActionToolResult:  {},
	PruneActionReasoning:   {},
}

// ErrPruneUIDRequired is returned when a pruning decision is attempted for a
// message without a UID. Messages loaded from legacy histories stay UID-less
// and must remain exempt from pruning (conservative compatibility).
var ErrPruneUIDRequired = errors.New("prune state: message UID is required")

// ErrPruneUnknownAction is returned by Record for actions outside the known
// set defined in this version.
var ErrPruneUnknownAction = errors.New("prune state: unknown prune action")

// PruneState is the monotonic ledger mapping message UIDs to the pruning
// decisions already made for them. It is safe for concurrent use and holds no
// persistence: the host persists snapshots via Snapshot/RestorePruneState.
type PruneState struct {
	mu      sync.RWMutex
	entries map[string]map[PruneAction]struct{}
}

// NewPruneState constructs an empty prune-state ledger.
func NewPruneState() *PruneState {
	return &PruneState{entries: make(map[string]map[PruneAction]struct{})}
}

// Record commits a pruning decision for uid. It is idempotent (recording the
// same action twice keeps a single entry) and monotonic (there is no removal
// path). Messages without a UID are never prunable.
func (p *PruneState) Record(uid string, action PruneAction) error {
	key := strings.TrimSpace(uid)
	if key == "" {
		return ErrPruneUIDRequired
	}
	if _, ok := knownPruneActions[action]; !ok {
		return fmt.Errorf("%w: %q", ErrPruneUnknownAction, action)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	actions, ok := p.entries[key]
	if !ok {
		actions = make(map[PruneAction]struct{})
		p.entries[key] = actions
	}
	actions[action] = struct{}{}
	return nil
}

// Has reports whether the given action has been recorded for uid. Messages
// without a UID always report false: they are exempt from pruning.
func (p *PruneState) Has(uid string, action PruneAction) bool {
	key := strings.TrimSpace(uid)
	if key == "" {
		return false
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	actions, ok := p.entries[key]
	if !ok {
		return false
	}
	_, ok = actions[action]
	return ok
}

// Actions returns a sorted copy of all decisions recorded for uid, or nil for
// messages without a UID or with no recorded decisions.
func (p *PruneState) Actions(uid string) []PruneAction {
	key := strings.TrimSpace(uid)
	if key == "" {
		return nil
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	actions, ok := p.entries[key]
	if !ok {
		return nil
	}
	out := make([]PruneAction, 0, len(actions))
	for action := range actions {
		out = append(out, action)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// Len reports the number of messages with at least one recorded decision.
func (p *PruneState) Len() int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return len(p.entries)
}

// pruneStateSnapshot is the serializable shape of a PruneState. Entry actions
// are sorted and Go marshals map keys in sorted order, so identical states
// produce byte-identical snapshots.
type pruneStateSnapshot struct {
	Version int                      `json:"version"`
	Entries map[string][]PruneAction `json:"entries"`
}

const pruneStateSnapshotVersion = 1

// Snapshot serializes the in-memory ledger. This is the export half of the
// snapshot/restore seam: the SDK stays in memory, persistence belongs to the
// host (sidecar file next to history.json).
func (p *PruneState) Snapshot() ([]byte, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	snap := pruneStateSnapshot{
		Version: pruneStateSnapshotVersion,
		Entries: make(map[string][]PruneAction, len(p.entries)),
	}
	for uid, actions := range p.entries {
		list := make([]PruneAction, 0, len(actions))
		for action := range actions {
			list = append(list, action)
		}
		sort.Slice(list, func(i, j int) bool { return list[i] < list[j] })
		snap.Entries[uid] = list
	}
	return json.Marshal(snap)
}

// RestorePruneState rebuilds a PruneState from a Snapshot payload. Decisions
// written by newer versions (unknown actions) are preserved; entries without
// a UID violate the prune-exemption contract and are skipped.
func RestorePruneState(data []byte) (*PruneState, error) {
	var snap pruneStateSnapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		return nil, fmt.Errorf("prune state: restore: %w", err)
	}
	if snap.Version != pruneStateSnapshotVersion {
		return nil, fmt.Errorf("prune state: restore: unsupported snapshot version %d", snap.Version)
	}
	ps := NewPruneState()
	for uid, actions := range snap.Entries {
		key := strings.TrimSpace(uid)
		if key == "" {
			continue
		}
		set := make(map[PruneAction]struct{}, len(actions))
		for _, action := range actions {
			if action == "" {
				continue
			}
			set[action] = struct{}{}
		}
		if len(set) == 0 {
			continue
		}
		ps.entries[key] = set
	}
	return ps, nil
}
