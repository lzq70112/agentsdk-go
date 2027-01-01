package sandbox

import (
	"io"
	"os"
	"testing"
)

// readAllFile 从已打开句柄读全量（02-b 将把文件工具切换到此模式）。
func readAllFile(f *os.File) ([]byte, error) {
	return io.ReadAll(f)
}

// makeSymlinkForTest 创建 symlink；无特权/开发者模式时返回错误（调用方 Skip）。
func makeSymlinkForTest(t *testing.T, link, target string) error {
	t.Helper()
	if err := os.Remove(link); err != nil && !os.IsNotExist(err) {
		return err
	}
	return os.Symlink(target, link)
}
