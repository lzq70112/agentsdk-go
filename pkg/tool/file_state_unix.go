//go:build !windows

package tool

import (
	"os"
	"syscall"
)

// fileFingerprintFromInfo 从 FileInfo 提取平台指纹；非 Windows 平台补充
// dev/ino，让别名路径（symlink/hardlink）与真实路径共享同一份状态记录。
func fileFingerprintFromInfo(info os.FileInfo) FileFingerprint {
	fp := FileFingerprint{
		size:      info.Size(),
		mtimeNsec: mtimeNsec(info.ModTime()),
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		fp.dev = uint64(stat.Dev)
		fp.ino = uint64(stat.Ino)
	}
	return fp
}

