package api

import (
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lzq70112/agentsdk-go/pkg/config"
	hooks "github.com/lzq70112/agentsdk-go/pkg/hooks"
	"github.com/lzq70112/agentsdk-go/pkg/message"
)

// 会话级项目指令注入（workdir AGENTS.md，对齐 zcode workspace instructions）：
// 宿主经 Options.SessionWorkdir 提供会话绑定的项目工作目录，该目录下存在
// AGENTS.md 时以合成 user 消息注入其内容。与进程根 AGENTS.md（system prompt
// 常驻段）是叠加关系——全局约定在前、项目细则在后，模型按「具体覆盖一般」裁决。
//
// KV cache 契约（C1-C4）：注入只追加 history 末尾，绝不改写/重排既有消息；
// 路径+内容 sha 去重，一致零注入。变更检测每回合现读（LoadAgentsMD 一次），
// 文件变更后追加 supersede 版本、旧消息留原位；全量压缩把旧注入折进摘要后，
// 历史扫描找不到记录会自然触发重注入（同 memory dir hint 的自愈闭环）。
const (
	// projectInstrOrigin 是注入消息的 origin 标记值（metadata "origin" 与
	// synthetic_type 同值）：去重扫描与 prune 按它识别同类注入。
	projectInstrOrigin = "project_instructions"
	// projectInstrPath / projectInstrSHA 记录注入时的文件路径与内容指纹：
	// 两者都一致才视为已注入（任一变化即补注入 supersede 版本）。
	projectInstrPath = "project_instructions_path"
	projectInstrSHA  = "project_instructions_sha"
	// projectInstructionsMaxBytes 是单次注入的内容预算（对齐 zcode「额外
	// root 的说明文件单独预算化加载」）：超出截断，防止大文件撑爆上下文。
	projectInstructionsMaxBytes = 8192
	// projectInstructionsFileName 是注入检测的说明文件名。
	projectInstructionsFileName = "AGENTS.md"
)

// injectProjectInstructions 在回合准备阶段检查会话 workdir 的 AGENTS.md 并按
// 需注入。无回调 / 未绑定 / 子代理 / 文件不存在 / 内容未变 → 零注入。
func (rt *Runtime) injectProjectInstructions(prep *preparedRun) {
	if rt == nil || rt.opts.SessionWorkdir == nil {
		return
	}
	if rt.opts.subagentDisabled {
		return
	}
	sessionID := strings.TrimSpace(prep.normalized.SessionID)
	if sessionID == "" {
		return
	}
	workdir := strings.TrimSpace(rt.opts.SessionWorkdir(sessionID))
	if workdir == "" {
		return
	}
	content, err := config.LoadAgentsMD(workdir, nil)
	if err != nil {
		runtimeLogger.warnf("[api:project-instructions] load %s failed session=%s: %v", workdir, sessionID, err)
		return
	}
	content = strings.TrimSpace(content)
	if content == "" {
		return
	}
	truncated := false
	if len(content) > projectInstructionsMaxBytes {
		content = truncateUTF8(content, projectInstructionsMaxBytes)
		truncated = true
	}
	sum := sha256.Sum256([]byte(content))
	sha := hex.EncodeToString(sum[:])[:16]
	path := filepath.ToSlash(filepath.Join(filepath.Clean(workdir), projectInstructionsFileName))

	// 去重扫描：历史已有同路径同指纹的注入 → 零注入；有同类记录但指纹不同
	// → 追加 supersede 版本（旧消息留原位，不破坏 KV cache 前缀）。
	stale := false
	for _, m := range prep.history.All() {
		if m.Metadata == nil {
			continue
		}
		if origin, _ := m.Metadata[memoryMetadataOrigin].(string); origin != projectInstrOrigin {
			continue
		}
		prevPath, _ := m.Metadata[projectInstrPath].(string)
		prevSHA, _ := m.Metadata[projectInstrSHA].(string)
		if prevPath == path && prevSHA == sha {
			return
		}
		stale = true
	}
	text := "<system-reminder>\nContents of " + path +
		" (project instructions, checked into the codebase):\n" + content
	if truncated {
		text += "\n[AGENTS.md truncated at " + strconv.Itoa(projectInstructionsMaxBytes) + " bytes]"
	}
	if stale {
		text += "\nThis supersedes any earlier project instructions in this conversation."
	}
	text += "\n</system-reminder>"
	prep.history.Append(message.Message{
		Role:    "user",
		Content: text,
		Metadata: map[string]any{
			metadataTimestamp:    time.Now().UnixMilli(),
			metadataSynthetic:    true,
			metadataSyntheticKey: projectInstrOrigin,
			memoryMetadataOrigin: projectInstrOrigin,
			projectInstrPath:     path,
			projectInstrSHA:      sha,
		},
	})
	// 票 05：注入成功 → InstructionsLoaded 事件（载荷携带路径、类型与注入
	// 字符数；旁路事件，失败仅记日志）。经 prep.recorder 直录——本函数无
	// hookAdapter 形参，录制的会话事件统一进响应载荷。
	if prep.recorder != nil {
		prep.recorder.Record(hooks.Event{Type: hooks.InstructionsLoaded, Payload: hooks.InstructionsLoadedPayload{
			Path:  path,
			Kind:  "agents_md",
			Chars: len([]rune(content)),
		}})
	}
	pruneSyntheticInjections(prep.history)
}

// truncateUTF8 按字节预算截断且不切断 UTF-8 序列：预算落在多字节字符中间时
// 回退到该字符起始处。
func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
