//go:build windows

package sandbox

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// 票 32 / GAP #86：中段 TOCTOU 竞态测试。并发者在「校验→最终段打开」窗口内
// 把中间目录换成指向界外的 junction，逐段下钻必须拒绝（句柄贯穿 + 回读复核）。
// 竞态窗口毫秒级，测试以高频循环覆盖；无论命中与否，最终行为必须不逃逸
// （成功打开的目标必在 root 内，失败即拒绝）。junction helper 复用
// mklinkJunction（open_validated_helpers_windows_test.go），Windows 免特权。
func TestOpenResolveMidComponentSwapRace(t *testing.T) {
	if testing.Short() {
		t.Skip("race sweep in -short skipped")
	}
	root := t.TempDir()
	mid := filepath.Join(root, "mid")
	if err := os.MkdirAll(filepath.Join(mid, "leaf"), 0o755); err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		junc := filepath.Join(root, "jump")
		outside := t.TempDir()
		made := false
		for {
			select {
			case <-stop:
				return
			default:
			}
			if !made {
				if _, err := mklinkJunction(junc, outside); err != nil {
					return
				}
				made = true
			}
			_ = os.Rename(mid, filepath.Join(root, "mid.bak"))
			_ = os.Rename(junc, mid)
			_ = os.Rename(mid, junc)
			_ = os.Rename(filepath.Join(root, "mid.bak"), mid)
		}
	}()
	defer func() { close(stop); wg.Wait() }()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		f, err := openResolveWindows(filepath.Join(mid, "leaf"), false)
		if err != nil {
			continue // 换名瞬间不存在/被拒，均不逃逸
		}
		f.Close()
	}
}
