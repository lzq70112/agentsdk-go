//go:build windows

package sandbox

import "testing"

func TestOpenResolveComponentsSplitterWindows(t *testing.T) {
	parts := splitComponentsWindows(`C:\a\b\c`, `C:\`)
	if len(parts) != 3 || parts[0] != "a" || parts[2] != "c" {
		t.Fatalf("win splitter: %v", parts)
	}
	if splitComponentsWindows(`C:\a\..\b`, `C:\`) != nil {
		t.Fatal("traversal must yield nil")
	}
}
