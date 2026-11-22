//go:build windows

package tool

import "os"

// fileFingerprintFromInfo 从 FileInfo 提取平台指纹；Windows 无 inode，
// 以 size+mtime 区分（NTFS mtime 精度 100ns）。
func fileFingerprintFromInfo(info os.FileInfo) FileFingerprint {
	return FileFingerprint{
		size:      info.Size(),
		mtimeNsec: mtimeNsec(info.ModTime()),
	}
}
