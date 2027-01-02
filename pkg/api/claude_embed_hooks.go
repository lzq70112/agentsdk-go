package api

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

const (
	embeddedAgentHooksDir = ".agents/hooks"
)

func materializeEmbeddedClaudeHooks(projectRoot string, embedFS fs.FS) error {
	if embedFS == nil {
		return nil
	}

	root := strings.TrimSpace(projectRoot)
	if root == "" {
		root = "."
	}
	if abs, err := filepath.Abs(root); err == nil {
		root = abs
	}

	return materializeEmbeddedHooksDir(root, embedFS, embeddedAgentHooksDir)
}

func materializeEmbeddedHooksDir(projectRoot string, embedFS fs.FS, embedDir string) error {
	info, err := fs.Stat(embedFS, embedDir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("stat embedded %s: %w", embedDir, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("embedded %s is not a directory", embedDir)
	}

	return fs.WalkDir(embedFS, embedDir, func(embedPath string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}

		rel := path.Clean(embedPath)
		prefix := embedDir + "/"
		if rel != embedDir && !strings.HasPrefix(rel, prefix) {
			return nil
		}

		dest := filepath.Join(projectRoot, filepath.FromSlash(rel))

		data, err := fs.ReadFile(embedFS, embedPath)
		if err != nil {
			return fmt.Errorf("read embedded %s: %w", embedPath, err)
		}

		// 已存在的目标：内容一致跳过（不扰动用户文件），不一致视为过期副本
		// 重写（票 33 #88：原实现无条件跳过，嵌入更新后落盘副本永远停在旧版）。
		// 存在性用 Stat 判定——目标是目录等不可读形态时 ReadFile 报非
		// ErrNotExist 错误，此时按「不一致」走重写路径，由后续 rename 兜底。
		if _, statErr := os.Stat(dest); statErr == nil {
			if existing, readErr := os.ReadFile(dest); readErr == nil && string(existing) == string(data) {
				return nil
			}
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return fmt.Errorf("stat %s: %w", dest, statErr)
		}

		if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			return fmt.Errorf("mkdir %s: %w", filepath.Dir(dest), err)
		}

		// .tmp 带随机后缀（票 33 #88）：固定 .tmp 在并发物化时互踩。0o755：
		// hook 脚本需要可执行位（0o600 在 Unix 下 permission denied）。
		var suffix [4]byte
		if _, err := rand.Read(suffix[:]); err != nil {
			return fmt.Errorf("rand tmp suffix: %w", err)
		}
		tmp := dest + ".tmp-" + hex.EncodeToString(suffix[:])
		if err := os.WriteFile(tmp, data, 0o755); err != nil {
			return fmt.Errorf("write %s: %w", tmp, err)
		}
		if err := os.Rename(tmp, dest); err != nil {
			_ = os.Remove(tmp)
			if _, statErr := os.Stat(dest); statErr == nil {
				return nil
			}
			return fmt.Errorf("rename %s: %w", dest, err)
		}

		return nil
	})
}
