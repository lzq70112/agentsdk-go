//go:build !windows

package sandbox

import "testing"

func TestOpenResolveComponentsSplitterUnix(t *testing.T) {
	parts := splitComponentsUnix("/a/b/c")
	if len(parts) != 3 || parts[0] != "a" || parts[2] != "c" {
		t.Fatalf("unix splitter: %v", parts)
	}
	if splitComponentsUnix("/a/../b") != nil {
		t.Fatal("traversal must yield nil")
	}
}
