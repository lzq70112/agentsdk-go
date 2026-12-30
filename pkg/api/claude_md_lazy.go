package api

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/lzq70112/agentsdk-go/pkg/config"
)

// lazyClaudeMDResolver 返回 ReadTool 的 CLAUDE.md 子目录懒加载钩子（票 08）：
// read 命中某目录下的文件时，若该目录（向上到项目根为止）存在启动期家族
// 拼接未覆盖的 CLAUDE.md，把其内容（@import 已展开、8KB 预算截断）附带进
// 输出。返回 nil 回调时工具侧不附加。
//
// "未覆盖"口径：目录链上（文件目录 → 项目根）最近一份 CLAUDE.md 即懒加载
// 目标——启动期家族只拼项目根及以上的层，项目根之下的子目录 CLAUDE.md 均
// 属按需范围。
func lazyClaudeMDResolver(projectRoot string) func(dir string) (note string, ok bool) {
	root := strings.TrimSpace(projectRoot)
	if root == "" {
		return nil
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		absRoot = filepath.Clean(root)
	}
	return func(dir string) (string, bool) {
		if strings.TrimSpace(dir) == "" {
			return "", false
		}
		absDir, err := filepath.Abs(dir)
		if err != nil {
			absDir = filepath.Clean(dir)
		}
		// 项目根之下才有懒加载语义；根本身及以上由启动期家族覆盖。
		if !withinDir(absRoot, absDir) || sameDirPaths(absDir, absRoot) {
			return "", false
		}
		// 从文件目录向上找到项目根之前最近的 CLAUDE.md。
		cur := absDir
		for {
			p := filepath.Join(cur, "CLAUDE.md")
			if info, statErr := os.Stat(p); statErr == nil && info.Mode().IsRegular() {
				// 只取该文件自身（@import 已展开）：祖先层已由启动期家族注入，
				// 沿链拼接会把根级 CLAUDE.md 重复注入 note。
				content, loadErr := config.LoadClaudeMdFile(p)
				if loadErr != nil || strings.TrimSpace(content) == "" {
					return "", false
				}
				note := "<system-reminder>\nContents of " + filepath.ToSlash(p) +
					" (subdirectory project instructions, loaded on demand):\n" + content
				if len(note) > projectInstructionsMaxBytes {
					note = note[:projectInstructionsMaxBytes] + "\n[truncated]"
				}
				note += "\n</system-reminder>"
				return note, true
			}
			parent := filepath.Dir(cur)
			if !withinDir(absRoot, parent) {
				break
			}
			cur = parent
		}
		return "", false
	}
}

func sameDirPaths(a, b string) bool {
	return filepath.Clean(a) == filepath.Clean(b)
}
