package api

import (
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
)

// 票 10：会话 fork/branch——从既有会话历史复制出独立新会话（新 ID）分叉执行，
// 分叉试错不污染主线（user story 9）。历史是内存唯一事实源、转写追加式，fork
// 走 historyStore.Fork 的历史副本路线（gocode export/import 思路的改写：不做
// 文件导出导入，直接在内存账本里克隆新 ID）。宿主持久化职责不变：fork 出的
// 会话 ID 是宿主存储里的全新标识，宿主须按既有保存链路落盘它，会话列表与
// 重启恢复才可见。

// forkSessionIDPrefix 是 fork 会话 ID 的中缀：{源会话 ID}-fork-{uuid}。后缀
// 结构与 subagent 子会话（-sub-）同风格，宿主可按前缀识别派生来源。
const forkSessionIDInfix = "-fork-"

// ForkSession 从源会话当前完整历史复制出独立新会话（新 ID），返回新会话 ID。
// 新会话历史是副本而非引用：之后两边各自演化互不影响。源会话不存在（内存与
// 宿主 HistoryLoader 都拿不到）时报错。
func (rt *Runtime) ForkSession(sourceSessionID string) (string, error) {
	return rt.ForkSessionAt(sourceSessionID, 0)
}

// ForkSessionAt 同 ForkSession，但只保留源历史开头 keepMessages 条消息作为
// 分叉点（从任意中间状态分叉试错）；keepMessages<=0 表示全部历史。
func (rt *Runtime) ForkSessionAt(sourceSessionID string, keepMessages int) (string, error) {
	if rt == nil || rt.histories == nil {
		return "", errors.New("api: runtime is not initialized")
	}
	source := strings.TrimSpace(sourceSessionID)
	if source == "" {
		return "", errors.New("api: fork 需要非空的源会话 ID")
	}
	if keepMessages < 0 {
		keepMessages = 0
	}
	newID := source + forkSessionIDInfix + uuid.New().String()
	n, ok, err := rt.histories.Fork(source, newID, keepMessages)
	if err != nil {
		return "", fmt.Errorf("api: fork session %q: %w", source, err)
	}
	if !ok {
		return "", fmt.Errorf("api: 源会话 %q 不存在，无法 fork", source)
	}
	// 修剪账本随历史一并复制：修剪决策按 UID 记账，克隆历史保留 UID，
	// 不同步账本的话被裁剪过的工具结果会在新会话里复活（上下文口径漂移）。
	rt.prunes.fork(source, newID)
	runtimeLogger.printf("[api:fork] session %s -> %s (messages=%d, keep=%d)", source, newID, n, keepMessages)
	return newID, nil
}
