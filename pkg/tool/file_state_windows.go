//go:build windows

package tool

import (
	"os"
	"syscall"
	"time"
)

// fileFingerprintFromInfo 从 FileInfo 提取平台指纹。票 #32：仅 size+mtime 在
// FAT/exFAT/U 盘 2s 粒度上同刻同尺寸两改漏检；以 creation time 补充——NTFS
// 上原子替换（写临时文件后 rename 覆盖）或删除重建（避开文件隧道）得到的新
// 文件 creation time 必然不同。取不到 ctime 时为零值，与同为零的旧指纹相等，
// 不引入误报（退回 size+mtime）。
func fileFingerprintFromInfo(info os.FileInfo) FileFingerprint {
	return FileFingerprint{
		size:      info.Size(),
		mtimeNsec: mtimeNsec(info.ModTime()),
		ctimeNsec: mtimeNsec(fileCreationTime(info)),
	}
}

// fileCreationTime 取文件创建时刻（Win32FileAttributeData 随 stat 缓存返回）。
func fileCreationTime(info os.FileInfo) time.Time {
	if si, ok := info.Sys().(*syscall.Win32FileAttributeData); ok {
		return time.Unix(0, si.CreationTime.Nanoseconds())
	}
	return time.Time{}
}
