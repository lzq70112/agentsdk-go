//go:build windows

package sandbox

import (
	"os/exec"
	"strings"
)

// mklinkJunction 用 cmd mklink /J 建目录联接（无需特权）。
func mklinkJunction(link, target string) (string, error) {
	out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}
