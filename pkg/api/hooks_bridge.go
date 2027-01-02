package api

import (
	"context"
	"strings"
	"time"

	"github.com/lzq70112/agentsdk-go/pkg/config"
	hooks "github.com/lzq70112/agentsdk-go/pkg/hooks"
	"github.com/lzq70112/agentsdk-go/pkg/model"
)

func newHookExecutor(opts Options, settings *config.Settings, subagent *subagentTool) *hooks.Executor {
	execOpts := []hooks.ExecutorOption{
		hooks.WithMiddleware(opts.HookMiddleware...),
		hooks.WithTimeout(opts.HookTimeout),
	}
	if opts.ProjectRoot != "" {
		execOpts = append(execOpts, hooks.WithWorkDir(opts.ProjectRoot))
	}
	// 票 01 三缺之一：prompt 型 hook 的模型执行器。以 hook prompt + 事件载荷
	// 发起一次轻量模型调用（无工具面，杜绝 hook 触发工具→再触发 hook 的递归），
	// 输出按 hook JSON 解析。宿主未配置 Model 时 prompt 型 hook 触发报可诊断
	// 错误（不再静默 skip）。
	if opts.Model != nil {
		mdl := opts.Model
		execOpts = append(execOpts, hooks.WithPromptRunner(func(ctx context.Context, hookPrompt, eventPayloadJSON, modelHint string) (string, error) {
			// 票 07 #24：hookDef.Model（settings hook 配置的模型提示）经
			// PromptRunner 的 modelHint 传入，落到请求 Model 字段——模型层
			// 据此选档（此前断在闭包未消费）。
			req := model.Request{
				Model:    modelHint,
				Messages: []model.Message{{
					Role:    "user",
					Content: hookPrompt + "\n\nEvent payload (JSON):\n" + eventPayloadJSON +
						"\n\nRespond with a single JSON object only. For PreToolUse decisions use {\"hookSpecificOutput\":{\"hookEventName\":\"PreToolUse\",\"permissionDecision\":\"allow|deny|ask\",\"permissionDecisionReason\":\"...\"}}. For context injection use {\"hookSpecificOutput\":{\"additionalContext\":\"...\"}}.",
				}},
			}
			resp, err := mdl.Complete(ctx, req)
			if err != nil {
				return "", err
			}
			return resp.Message.Content, nil
		}))
	}
	// 票 01 回炉项①：agent 型 hook 的子代理执行器——经 subagentTool 编程式
	// 派发一个真子代理（隔离上下文、孙派生硬阻断），hook prompt + 事件载荷
	// 作为任务指令，子代理输出按 hook JSON 解析进决议链。未启用 subagent
	// 工具时 dispatchHookAgent 返回可诊断错误（不静默退化为 prompt 型）。
	if subagent != nil {
		execOpts = append(execOpts, hooks.WithAgentRunner(func(ctx context.Context, hookPrompt, eventPayloadJSON string) (string, error) {
			return subagent.dispatchHookAgent(ctx, "agent-hook", hookPrompt+"\n\nEvent payload (JSON):\n"+eventPayloadJSON+
				"\n\nRespond with a single JSON object only. For PreToolUse decisions use {\"hookSpecificOutput\":{\"hookEventName\":\"PreToolUse\",\"permissionDecision\":\"allow|deny|ask\",\"permissionDecisionReason\":\"...\"}}. For context injection use {\"hookSpecificOutput\":{\"additionalContext\":\"...\"}}.")
		}))
	}
	exec := hooks.NewExecutor(execOpts...)
	if len(opts.TypedHooks) > 0 {
		exec.Register(opts.TypedHooks...)
	}
	if !hooksDisabled(settings) {
		settingsHooks := buildSettingsHooks(settings, opts.ProjectRoot)
		if len(settingsHooks) > 0 {
			exec.Register(settingsHooks...)
		}
	}
	return exec
}

func hooksDisabled(settings *config.Settings) bool {
	return settings != nil && settings.DisableAllHooks != nil && *settings.DisableAllHooks
}

// buildSettingsHooks converts settings.Hooks config to ShellHook structs.
func buildSettingsHooks(settings *config.Settings, projectRoot string) []hooks.ShellHook {
	if settings == nil || settings.Hooks == nil {
		return nil
	}

	var out []hooks.ShellHook
	env := map[string]string{}
	for k, v := range settings.Env {
		env[k] = v
	}
	if projectRoot != "" {
		env["CLAUDE_PROJECT_DIR"] = projectRoot
	}

	addEntries := func(event hooks.EventType, entries []config.HookMatcherEntry, prefix string) {
		for _, entry := range entries {
			normalizedMatcher := normalizeToolSelectorPattern(entry.Matcher)
			sel, err := hooks.NewSelector(normalizedMatcher, "")
			if err != nil {
				// 票 07 #24：非法 matcher 不再静默丢弃——整条 entry（含其下
				// 全部 hook 定义）都不会注册，必须可诊断。
				runtimeLogger.warnf("settings hook %q matcher %q invalid, entry dropped: %v", event, entry.Matcher, err)
				continue
			}
			for _, hookDef := range entry.Hooks {
				switch hookDef.Type {
				case "command", "":
					if hookDef.Command == "" {
						continue
					}
					timeout := time.Duration(0)
					if hookDef.Timeout > 0 {
						timeout = time.Duration(hookDef.Timeout) * time.Second
					}
					out = append(out, hooks.ShellHook{
						Event:         event,
						Command:       hookDef.Command,
						Selector:      sel,
						Timeout:       timeout,
						Env:           env,
						Name:          "settings:" + prefix + ":" + normalizedMatcher,
						Async:         hookDef.Async,
						Once:          hookDef.Once,
						StatusMessage: hookDef.StatusMessage,
					})
				case "prompt", "agent":
					if hookDef.Prompt == "" {
						continue
					}
					timeout := time.Duration(0)
					if hookDef.Timeout > 0 {
						timeout = time.Duration(hookDef.Timeout) * time.Second
					}
					out = append(out, hooks.ShellHook{
						Event:         event,
						HookType:      hookDef.Type,
						Prompt:        hookDef.Prompt,
						Model:         hookDef.Model,
						Selector:      sel,
						Timeout:       timeout,
						Env:           env,
						Name:          "settings:" + prefix + ":" + normalizedMatcher,
						Async:         hookDef.Async,
						Once:          hookDef.Once,
						StatusMessage: hookDef.StatusMessage,
					})
				}
			}
		}
	}

	addEntries(hooks.PreToolUse, settings.Hooks.PreToolUse, "pre")
	addEntries(hooks.PostToolUse, settings.Hooks.PostToolUse, "post")
	addEntries(hooks.SessionStart, settings.Hooks.SessionStart, "session_start")
	addEntries(hooks.SessionEnd, settings.Hooks.SessionEnd, "session_end")
	addEntries(hooks.SubagentStart, settings.Hooks.SubagentStart, "subagent_start")
	addEntries(hooks.SubagentStop, settings.Hooks.SubagentStop, "subagent_stop")
	addEntries(hooks.Stop, settings.Hooks.Stop, "stop")
	// 票 12 P2：hooks 高频事件族接入 settings 配置面。
	addEntries(hooks.PreCompact, settings.Hooks.PreCompact, "pre_compact")
	addEntries(hooks.PostCompact, settings.Hooks.PostCompact, "post_compact")
	addEntries(hooks.PreModelSwitch, settings.Hooks.PreModelSwitch, "pre_model_switch")
	addEntries(hooks.PostModelSwitch, settings.Hooks.PostModelSwitch, "post_model_switch")
	addEntries(hooks.FileChanged, settings.Hooks.FileChanged, "file_changed")
	addEntries(hooks.Notification, settings.Hooks.Notification, "notification")
	// 票 05：hooks 事件面扩展第二批的 settings 配置面。
	addEntries(hooks.UserPromptSubmit, settings.Hooks.UserPromptSubmit, "user_prompt_submit")
	addEntries(hooks.PostToolUseFailure, settings.Hooks.PostToolUseFailure, "post_tool_use_failure")
	addEntries(hooks.PostToolBatch, settings.Hooks.PostToolBatch, "post_tool_batch")
	addEntries(hooks.TaskCreated, settings.Hooks.TaskCreated, "task_created")
	addEntries(hooks.TaskCompleted, settings.Hooks.TaskCompleted, "task_completed")
	addEntries(hooks.Interrupt, settings.Hooks.Interrupt, "interrupt")
	addEntries(hooks.CwdChanged, settings.Hooks.CwdChanged, "cwd_changed")
	addEntries(hooks.StopFailure, settings.Hooks.StopFailure, "stop_failure")
	addEntries(hooks.PermissionRequest, settings.Hooks.PermissionRequest, "permission_request")
	addEntries(hooks.PermissionDenied, settings.Hooks.PermissionDenied, "permission_denied")
	addEntries(hooks.PreSkillShellCommand, settings.Hooks.PreSkillShellCommand, "pre_skill_shell_command")
	addEntries(hooks.Setup, settings.Hooks.Setup, "setup")
	addEntries(hooks.InstructionsLoaded, settings.Hooks.InstructionsLoaded, "instructions_loaded")
	addEntries(hooks.ConfigChange, settings.Hooks.ConfigChange, "config_change")
	addEntries(hooks.DirectoryAdded, settings.Hooks.DirectoryAdded, "directory_added")
	addEntries(hooks.WorktreeCreate, settings.Hooks.WorktreeCreate, "worktree_create")
	addEntries(hooks.WorktreeRemove, settings.Hooks.WorktreeRemove, "worktree_remove")

	return out
}

// normalizeToolSelectorPattern maps wildcard "*" to the selector wildcard (empty pattern).
func normalizeToolSelectorPattern(pattern string) string {
	if strings.TrimSpace(pattern) == "*" {
		return ""
	}
	return pattern
}
