package tool

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const defaultToolOutputThresholdBytes = 64 * 1024

// OutputPersister stores large ToolResult.Output payloads on disk and replaces
// the inline output with a reference string plus OutputRef metadata.
//
// The persisted file layout is:
//
//	{os.TempDir()}/agentsdk/tool-output/{session_id}/{tool_name}/{timestamp}.output
//
// Windows 上 os.TempDir() 即 %TEMP%（此前注释误写为 /tmp 布局）；Unix 上为
// $TMPDIR（缺省 /tmp）。票 26 / GAP #72：写盘为原子发布——先写同目录
// {timestamp}.output.tmp，写完 close 后 rename 到最终名，崩溃不留半成品、
// 不损坏旧文件。
//
// Callers may override BaseDir and thresholds for tests or custom deployments.
type OutputPersister struct {
	BaseDir               string
	DefaultThresholdBytes int
	PerToolThresholdBytes map[string]int
}

func NewOutputPersister() *OutputPersister {
	return &OutputPersister{
		BaseDir:               toolOutputBaseDir(),
		DefaultThresholdBytes: defaultToolOutputThresholdBytes,
	}
}

func (p *OutputPersister) MaybePersist(call Call, result *ToolResult) error {
	if p == nil || result == nil {
		return nil
	}
	if result.OutputRef != nil {
		return nil
	}
	output := result.Output
	if output == "" {
		return nil
	}

	threshold := p.thresholdFor(call.Name)
	if threshold <= 0 || len(output) <= threshold {
		return nil
	}

	base := strings.TrimSpace(p.BaseDir)
	if base == "" {
		return errors.New("tool output base directory is empty")
	}

	sessionDir := sanitizePathComponent(call.SessionID)
	toolDir := sanitizePathComponent(call.Name)
	dir := filepath.Join(base, sessionDir, toolDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}

	f, tmpPath, err := createToolOutputFile(dir)
	if err != nil {
		return err
	}
	finalPath, err := finalizeToolOutputFile(f, tmpPath, output)
	if err != nil {
		return err
	}

	result.Output = formatToolOutputReference(finalPath)
	result.OutputRef = &OutputRef{
		Path:      finalPath,
		SizeBytes: int64(len(output)),
		Truncated: false,
	}
	return nil
}

func (p *OutputPersister) thresholdFor(toolName string) int {
	if p == nil {
		return 0
	}
	canon := strings.ToLower(strings.TrimSpace(toolName))
	if canon != "" && len(p.PerToolThresholdBytes) > 0 {
		if threshold, ok := p.PerToolThresholdBytes[canon]; ok && threshold > 0 {
			return threshold
		}
	}
	if p.DefaultThresholdBytes > 0 {
		return p.DefaultThresholdBytes
	}
	return defaultToolOutputThresholdBytes
}

func createToolOutputFile(dir string) (*os.File, string, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, "", errors.New("output directory is empty")
	}

	return createToolOutputFileWithTimestamp(dir, time.Now().UnixNano())
}

func createToolOutputFileWithTimestamp(dir string, ts int64) (*os.File, string, error) {
	for attempts := 0; attempts < 16; attempts++ {
		// 票 26 / GAP #72：先写 .tmp 侧文件，close 后由调用方 rename 到最终
		// 名——原子发布，写中途失败不损坏同名旧文件、成功路径无 .tmp 残留。
		// 0o600 在 Windows 无 ACL 一一对应（只影响只读位），语义差异见
		// persister_windows.go 注释。
		filename := strconv.FormatInt(ts, 10) + ".output.tmp"
		path := filepath.Join(dir, filename)
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			if errors.Is(err, os.ErrExist) {
				ts++
				continue
			}
			return nil, "", err
		}
		return f, path, nil
	}
	return nil, "", fmt.Errorf("output file collision under %s", dir)
}

type toolOutputFile interface {
	WriteString(string) (int, error)
	Close() error
}

// finalizeToolOutputFile 写入全部内容并关闭；成功后把 .tmp 侧文件原子
// rename 到最终 .output 名并返回最终路径（票 26 / GAP #72）。
func finalizeToolOutputFile(f toolOutputFile, path string, output string) (string, error) {
	_, writeErr := f.WriteString(output)
	closeErr := f.Close()
	if writeErr != nil || closeErr != nil {
		_ = os.Remove(path)
		return "", errors.Join(writeErr, closeErr)
	}
	final := strings.TrimSuffix(path, ".tmp")
	if final == path {
		return path, nil
	}
	if err := os.Rename(path, final); err != nil {
		_ = os.Remove(path)
		return "", err
	}
	return final, nil
}

func formatToolOutputReference(path string) string {
	return fmt.Sprintf("[Output saved to: %s]", path)
}

func sanitizePathComponent(value string) string {
	const fallback = "default"
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return fallback
	}
	var b strings.Builder
	b.Grow(len(trimmed))
	for _, r := range trimmed {
		switch {
		case r >= 'a' && r <= 'z',
			r >= 'A' && r <= 'Z',
			r >= '0' && r <= '9',
			r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	sanitized := strings.Trim(b.String(), "-")
	if sanitized == "" {
		return fallback
	}
	return sanitized
}
