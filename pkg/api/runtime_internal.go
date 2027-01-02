package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/google/uuid"
	hooks "github.com/lzq70112/agentsdk-go/pkg/hooks"
	"github.com/lzq70112/agentsdk-go/pkg/message"
	"github.com/lzq70112/agentsdk-go/pkg/middleware"
	"github.com/lzq70112/agentsdk-go/pkg/model"
	"github.com/lzq70112/agentsdk-go/pkg/runtime/skills"
	"github.com/lzq70112/agentsdk-go/pkg/runtime/subagents"
)

type preparedRun struct {
	ctx            context.Context
	prompt         string
	contentBlocks  []model.ContentBlock
	history        *message.History
	normalized     Request
	recorder       *hookRecorder
	skillResults   []SkillExecution
	teamResult     *subagents.TeamResult
	subagentResult *subagents.Result
	mode           ModeContext
	toolWhitelist  map[string]struct{}
}

type runResult struct {
	response *model.Response
}

func (rt *Runtime) prepare(ctx context.Context, req Request) (preparedRun, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	mode := rt.opts.modeContext()
	fallbackSession := defaultSessionID(mode.EntryPoint)
	normalized := req.normalized(mode, fallbackSession)
	prompt := strings.TrimSpace(normalized.Prompt)
	if prompt == "" && len(normalized.ContentBlocks) == 0 {
		return preparedRun{}, errors.New("api: prompt is empty")
	}

	// Auto-generate RequestID if not provided (UUID tracking)
	if normalized.RequestID == "" {
		normalized.RequestID = uuid.New().String()
	}

	history, err := rt.histories.Get(normalized.SessionID)
	if err != nil {
		return preparedRun{}, err
	}
	recorder := defaultHookRecorder()

	activation := normalized.activationContext(prompt)

	skillRes, promptAfterSkills, err := rt.executeSkills(ctx, prompt, activation, &normalized)
	if err != nil {
		return preparedRun{}, err
	}
	prompt = promptAfterSkills
	activation.Prompt = prompt
	teamRes, promptAfterCollaborators, err := rt.executeCollaborators(ctx, prompt, activation, &normalized)
	if err != nil {
		return preparedRun{}, err
	}
	prompt = promptAfterCollaborators
	activation.Prompt = prompt
	subRes, promptAfterSubagent, err := rt.executeSubagent(ctx, prompt, activation, &normalized)
	if err != nil {
		return preparedRun{}, err
	}
	prompt = promptAfterSubagent
	activation.Prompt = prompt
	whitelist := combineToolWhitelists(normalized.ToolWhitelist, nil)
	return preparedRun{
		ctx:            ctx,
		prompt:         prompt,
		contentBlocks:  normalized.ContentBlocks,
		history:        history,
		normalized:     normalized,
		recorder:       recorder,
		skillResults:   skillRes,
		teamResult:     teamRes,
		subagentResult: subRes,
		mode:           normalized.Mode,
		toolWhitelist:  whitelist,
	}, nil
}

func (rt *Runtime) runAgent(prep preparedRun) (runResult, error) {
	return rt.runAgentWithMiddleware(prep)
}

func (rt *Runtime) runAgentWithMiddleware(prep preparedRun, extras ...middleware.Middleware) (runResult, error) {
	// 选模：请求级命名/档位覆盖优先，其次子代理类型映射，最后默认模型
	//（见 selectTurnModel）。选中的模型名随回合 ctx 下传（WithTurnModelName），
	// 子代理派发据此继承会话所选模型。
	selectedModel, selectedTier, selectedName := rt.selectTurnModel(prep.normalized.TargetSubagent, prep.normalized.Model, prep.normalized.ModelName)
	_ = selectedTier
	if selectedName != "" {
		prep.ctx = WithTurnModelName(prep.ctx, selectedName)
	}

	// Determine cache enablement: request-level overrides global default
	enableCache := rt.opts.DefaultEnableCache
	if prep.normalized.EnablePromptCache != nil {
		enableCache = *prep.normalized.EnablePromptCache
	}

	hookAdapter := &runtimeHookAdapter{
		executor:          rt.hooks,
		recorder:          prep.recorder,
		disableSafetyHook: rt.opts.DisableSafetyHook,
	}
	// 票 12 遗留接线：会话内模型标识变化时在回合模型调用前发 PreModelSwitch。
	// 切换判定记账在会话模型表上（首次记录只建基线不触发）；PostModelSwitch
	// 在 runLoop 成功返回后发布（见 runLoop 尾部）。
	if switchFrom, switched := rt.modelSwitches.record(prep.normalized.SessionID, turnModelKey(selectedName, selectedTier)); switched {
		rt.emitPreModelSwitch(prep.ctx, hookAdapter, hooks.ModelSwitchPayload{
			SessionID: prep.normalized.SessionID,
			From:      switchFrom,
			To:        turnModelKey(selectedName, selectedTier),
		})
		prep.ctx = withModelSwitchPayload(prep.ctx, hooks.ModelSwitchPayload{
			SessionID: prep.normalized.SessionID,
			From:      switchFrom,
			To:        turnModelKey(selectedName, selectedTier),
		})
	}
	switch {
	case rt.memory != nil:
		hookAdapter.memoryGuard = rt.memory.guard
	case rt.opts.memoryExtractGuard != nil:
		// 抽取子代理：Memory 整链路禁用（防递归），但 write/edit 需要抽取
		// 专用的严格守卫（只准落记忆目录内主题 .md）。
		hookAdapter.memoryGuard = rt.opts.memoryExtractGuard
	}

	toolExec := &runtimeToolExecutor{
		executor:            rt.executor,
		hooks:               hookAdapter,
		history:             prep.history,
		allow:               prep.toolWhitelist,
		root:                rt.sbRoot,
		host:                "localhost",
		sessionID:           prep.normalized.SessionID,
		deferred:            rt.deferred,
		questions:           rt.questions,
		deny:                rt.opts.permissionDeny,
		allowRules:          rt.opts.permissionAllow,
		guardPaths:          rt.opts.guardPaths,
		toolGate:            rt.opts.SessionToolGate,
		sessionSandbox:      rt.opts.SessionSandboxPolicy,
		skillGate:           rt.opts.SessionSkillGate,
		fileState:           rt.fileStates.forSession(prep.normalized.SessionID),
		checkpoints:         rt.checkpoints,
		permMode:            rt.opts.permissionMode,
		sessionPermMode:     rt.opts.SessionPermMode,
		sessionAllowRulesFn: rt.opts.SessionAllowRulesResolver,
		sessionAllowOverride: func(sessionID string) string {
			if rt.opts.SessionAllowOverrideResolver == nil {
				return ""
			}
			return rt.opts.SessionAllowOverrideResolver(sessionID)
		},
		settingsAllowReload: rt.settingsAllowReload,
		registry:            rt.registry,
		approval:            rt.opts.ToolApprovalBridge,
		approvals:           rt.approvals,
		approvalDenials:     &rt.approvalDenials,
		approvalTimeout:     rt.opts.ToolApprovalTimeout,
		planModes:           rt.planModes,
		// 票 08：worktree 出入口状态面与宿主建树回调、会话 workdir 覆盖层。
		worktrees:        rt.worktrees,
		worktreeCreateFn: rt.opts.WorktreeCreateFunc,
		workdirOverrides: rt.workdirOverrides,
		// 多项目部署：EnterWorktree 建树基准落会话绑定的项目仓（非
		// Runtime 沙箱根），见 worktree.go handleEnterWorktree。
		sessionWorkdir: rt.opts.SessionWorkdir,
		bashTool:       rt.bash,
		sandboxPolicy:  rt.opts.sandboxFS,
	}
	// 票 09：settings 配置 plan 模式时每个 Run 以 plan 只读态起步；restoreMode
	// 存空串 = 批准退出后回到未拦截的执行模式（EnterPlanMode 进入的会话则
	// 恢复进入前的配置模式）。
	if rt.planModes != nil && rt.opts.permissionMode == "plan" {
		rt.planModes.enter(prep.normalized.SessionID, "")
	}
	// 激活状态投影重建：权威状态在会话历史（激活消息），每轮 Run 首轮模型
	// 调用前以历史投影重建内存集合（幂等）——重启/续跑经 HistoryLoader 重放
	// 恢复；同进程内历史被改写（CancelSession 回滚 / compaction 裁剪）移除
	// 激活消息后集合随之收缩，重复 ToolSearch 可重新注入。机制未启用时
	// 短路，避免无谓的全量历史快照克隆。
	if rt.deferred != nil {
		rt.deferred.rebuildFromHistory(prep.normalized.SessionID, prep.history.All())
	}
	if rt.memory != nil {
		// 主 runtime 才记账防双写标志；抽取子代理的 Memory 为 nil 不记账。
		toolExec.memoryWrites = rt.memory
	}

	chainItems := make([]middleware.Middleware, 0, len(rt.opts.Middleware)+len(extras))
	if len(rt.opts.Middleware) > 0 {
		chainItems = append(chainItems, rt.opts.Middleware...)
	}
	if len(extras) > 0 {
		chainItems = append(chainItems, extras...)
	}
	chain := middleware.NewChain(chainItems, middleware.WithTimeout(rt.opts.MiddlewareTimeout))

	resp, err := rt.runLoop(prep, selectedModel, hookAdapter, toolExec, chain, enableCache)
	if err != nil {
		return runResult{response: resp}, err
	}
	return runResult{response: resp}, nil
}

func (rt *Runtime) runLoop(prep preparedRun, mdl model.Model, hookAdapter *runtimeHookAdapter, tools *runtimeToolExecutor, chain *middleware.Chain, enableCache bool) (*model.Response, error) {
	if prep.history == nil {
		return nil, errors.New("api: history is nil")
	}
	if mdl == nil {
		return nil, errors.New("api: model is nil")
	}
	if chain == nil {
		return nil, errors.New("api: middleware chain is nil")
	}

	ctx := prep.ctx
	if ctx == nil {
		ctx = context.Background()
	}

	// 票 06 #20：回合起点快照。MaxIterations（无 final assistant 的半回合）
	// 失败时回滚到此处，避免本轮 user/tool 消息污染下一轮上下文。
	turnStartSnapshot := prep.history.All()
	if strings.TrimSpace(prep.prompt) != "" || len(prep.contentBlocks) > 0 {
		userMsg := message.Message{
			Role:     "user",
			Content:  strings.TrimSpace(prep.prompt),
			Metadata: map[string]any{metadataTimestamp: time.Now().UnixMilli()},
		}
		// 宿主随请求提供的用户级元数据（如附件摘要）合并进 user 消息，
		// 随历史序列化自动落盘；键冲突时以宿主为准。
		for k, v := range prep.normalized.UserMetadata {
			userMsg.Metadata[k] = v
		}
		if len(prep.contentBlocks) > 0 {
			userMsg.ContentBlocks = convertAPIContentBlocks(prep.contentBlocks)
		}
		prep.history.Append(userMsg)
		rt.observeReminderTick(prep.normalized.SessionID, ClockUserTurns)
		// auto memory 召回：用户消息落盘后启动（keyword 同步注入；llm 异步
		// 预取，消费点在本回合首次模型调用前）。
		rt.beginMemoryRecall(&prep)
		// PerSession 会话桶路径提示（历史去重，每会话仅注入一条）。
		rt.injectMemoryDirHint(&prep)
		// 会话 workdir 的 AGENTS.md 项目指令（路径+sha 去重，变更追加 supersede）。
		rt.injectProjectInstructions(&prep)
		// 票 05：UserPromptSubmit（回合入口，用户消息落盘后）+ Setup（会话
		// 首回合一次性）。旁路事件，失败仅记日志。
		rt.emitTurnEntryHooks(ctx, hookAdapter, prep)
	}

	state := &middleware.State{Values: map[string]any{}}
	if sessionID := strings.TrimSpace(prep.normalized.SessionID); sessionID != "" {
		state.Values["session_id"] = sessionID
	}
	if requestID := strings.TrimSpace(prep.normalized.RequestID); requestID != "" {
		state.Values["request_id"] = requestID
	}
	if len(prep.normalized.ForceSkills) > 0 {
		state.Values["request.force_skills"] = append([]string(nil), prep.normalized.ForceSkills...)
	}
	if rt.opts.skReg != nil {
		state.Values["skills.registry"] = rt.opts.skReg
	}

	ctx = context.WithValue(ctx, model.MiddlewareStateKey, state)
	// 回合档位注入 ctx：工具执行 ctx 由本 ctx 派生，子代理派发（dispatch）据此
	// 继承父回合档位，无需改动工具与派发的函数签名。
	if effort := strings.TrimSpace(prep.normalized.ReasoningEffort); effort != "" {
		ctx = WithTurnReasoningEffort(ctx, effort)
	}

	systemPrompt := rt.systemPromptForSession(prep.normalized.SessionID, prep.toolWhitelist)

	trimmer := rt.newTrimmer()
	budgetTracker := newTokenBudgetTracker(rt.opts.TokenBudget)

	tracer := rt.opts.tracer
	agentSpan := SpanContext(nil)
	if tracer != nil {
		agentSpan = tracer.StartAgentSpan(prep.normalized.SessionID, prep.normalized.RequestID, 0)
	}
	var iterations int
	var runErr error
	defer func() {
		if tracer == nil {
			return
		}
		tracer.EndSpan(agentSpan, map[string]any{
			"session_id":  strings.TrimSpace(prep.normalized.SessionID),
			"request_id":  strings.TrimSpace(prep.normalized.RequestID),
			"iterations":  iterations,
			"entry_point": string(prep.normalized.Mode.EntryPoint),
		}, runErr)
	}()

	var last *model.Response
	stopReinjections := 0
	// 会话活动时刻（空闲修剪起算点）：回合结束（含错误/取消路径）时 touch，
	// 下一轮开始前据此判断空闲时长。
	if rt.compactor != nil {
		sessionID := strings.TrimSpace(prep.normalized.SessionID)
		defer rt.compactor.idles.touch(sessionID)
	}
	for iteration := 0; ; iteration++ {
		iterations = iteration + 1
		if iteration == 0 {
			// llm 召回预取的消费点：本回合首次模型调用（含压缩调用）之前
			// try-consume，未就绪则本回合放弃注入。
			rt.consumeMemoryRecall(&prep)
		}
		if err := ctx.Err(); err != nil {
			runErr = err
			return last, err
		}
		if rt.opts.MaxIterations > 0 && iteration >= rt.opts.MaxIterations {
			// ErrMaxIterations 静默返回会让调用方无从排查（事件流里只有一个 error），
			// 这里显式记录上限值与当前会话。
			runtimeLogger.printf("[api:runLoop] session=%s request=%s max iterations reached: limit=%d",
				strings.TrimSpace(prep.normalized.SessionID), strings.TrimSpace(prep.normalized.RequestID), rt.opts.MaxIterations)
			runErr = ErrMaxIterations
	// 票 06 #20：MaxIterations 路径没有 final assistant，剥离本轮写入的
	// assistant tool_use 与 tool 结果（无收尾的半回合），但保留本轮 user
	// 消息——子会话 delegation 消息（[Subtask] 指令）在其中，max_turns
	// 到限后凭 sub_session_id 续跑正依赖它（subagent_tool 缓存的
	// SessionHistory 快照同步生效）；整回合回滚会把续跑凭据一并清掉。
	turnStart := len(turnStartSnapshot)
	msgs := prep.history.All()
	trimmed := make([]message.Message, 0, len(msgs))
	for _, m := range msgs {
		if turnStart > 0 && m.Role != "user" {
			turnStart--
			trimmed = append(trimmed, m)
			continue
		}
		if turnStart == 0 && (m.Role == "tool" || (m.Role == "assistant" && len(m.ToolCalls) > 0)) {
			continue
		}
		trimmed = append(trimmed, m)
	}
	prep.history.Replace(trimmed)
			return last, ErrMaxIterations
		}

		state.Iteration = iteration
		// steer 轮间 fold：上一轮工具批次已全部落盘，此刻把运行中收到的用户
		// 插话并入 history，下一轮模型调用即可见。必须先于 maybeCompact 与
		// snapshot，保证消息永远在 tool results 之后（协议序列合法）。
		rt.drainSteerQueue(strings.TrimSpace(prep.normalized.SessionID))
		if iteration == 0 && rt.compactor != nil {
			// 空闲修剪边界事件（票 04）：会话空闲 ≥ 阈值之后的下一轮开始前、
			// 先于压缩预检，一次性记账式修剪旧回合材料；热缓存期间（回合进行
			// 中）绝不修剪。失败仅记日志：修剪是旁路优化，缺失的决策由下一次
			// 空闲事件补记。
			if pruned, err := rt.compactor.maybeIdlePrune(strings.TrimSpace(prep.normalized.SessionID), prep.history); err != nil {
				runtimeLogger.warnf("[api:runLoop] idle prune record failed: session=%s err=%v",
					strings.TrimSpace(prep.normalized.SessionID), err)
			} else if pruned {
				runtimeLogger.printf("[api:runLoop] idle prune recorded: session=%s", strings.TrimSpace(prep.normalized.SessionID))
			}
		}
		toolDefs := availableToolsForSession(rt.registry, prep.toolWhitelist, rt.deferred)
		if rt.opts.ToolFilter != nil {
			toolDefs = rt.opts.ToolFilter(ctx, toolDefs)
		}

		if rt.compactor != nil {
			if _, err := rt.compactor.maybeCompact(ctx, prep.history, mdl, systemPrompt, toolDefs, strings.TrimSpace(prep.normalized.SessionID)); err != nil {
				runErr = err
				return last, err
			}
		}

		// 请求组装层（唯一组装点）：模型可见上下文 = [压缩摘要消息] + [全量
		// 压缩水位线后的消息按修剪状态过滤] + [自上次组装后的增量]。阈值/反应
		// 式/微压缩三条路径的产物都经此处生效；触发轮（压缩刚刚发生）整段
		// 重置豁免，非触发轮天然「前缀稳定 + 尾部追加/尾部裁剪」。
		assembled := rt.assembler.assemble(strings.TrimSpace(prep.normalized.SessionID), prep.history)
		if trimmer != nil {
			assembled = trimmer.Trim(assembled)
		}

		req := model.Request{
			Messages:          convertMessages(assembled),
			Tools:             toolDefs,
			System:            systemPrompt,
			EnablePromptCache: enableCache,
			ReasoningEffort:   strings.TrimSpace(prep.normalized.ReasoningEffort),
		}
		inputChars := 0
		for _, m := range req.Messages {
			inputChars += len(m.Content) + len(m.ReasoningContent)
			for _, b := range m.ContentBlocks {
				inputChars += len(b.Text)
			}
			for _, tc := range m.ToolCalls {
				inputChars += len(tc.Name)
				if args, err := json.Marshal(tc.Arguments); err == nil {
					inputChars += len(args)
				}
			}
		}
		runtimeLogger.printf("[api:runLoop] session=%s request=%s iteration=%d messages=%d tools=%d inputChars=%d estTokens=%d",
			strings.TrimSpace(prep.normalized.SessionID), strings.TrimSpace(prep.normalized.RequestID),
			iteration, len(req.Messages), len(req.Tools), inputChars, inputChars/3)
		state.ModelInput = &req
		state.Values["model.request"] = req
		if err := chain.Execute(ctx, middleware.StageBeforeAgent, state); err != nil {
			runErr = err
			return last, err
		}

		resp, err := rt.completeWithRecovery(ctx, mdl, req, prep.history, tracer, agentSpan, prep.normalized)
		if err != nil {
			runErr = err
			return last, err
		}
		if resp == nil {
			if tracer != nil {
				tracer.EndSpan(nil, map[string]any{
					"session_id": strings.TrimSpace(prep.normalized.SessionID),
					"request_id": strings.TrimSpace(prep.normalized.RequestID),
				}, errors.New("api: model returned no final response"))
			}
			runErr = errors.New("api: model returned no final response")
			return last, errors.New("api: model returned no final response")
		}
		last = resp
		state.ModelOutput = resp
		state.Values["model.response"] = resp
		state.Values["model.usage"] = resp.Usage
		state.Values["model.stop_reason"] = resp.StopReason
		runtimeLogger.printf("[api:runLoop] session=%s request=%s iteration=%d outputTokens=%d inputTokens=%d stopReason=%s outputChars=%d",
			strings.TrimSpace(prep.normalized.SessionID), strings.TrimSpace(prep.normalized.RequestID),
			iteration, resp.Usage.OutputTokens, resp.Usage.InputTokens, resp.StopReason,
			len(strings.TrimSpace(resp.Message.Content))+len(resp.Message.ReasoningContent))
		stopErr := budgetTracker.Observe(resp.Usage)

		assistant := message.Message{
			Role:             resp.Message.Role,
			Content:          strings.TrimSpace(resp.Message.Content),
			ReasoningContent: resp.Message.ReasoningContent,
			Metadata:         map[string]any{metadataTimestamp: time.Now().UnixMilli()},
		}
		if len(resp.Message.ToolCalls) > 0 {
			assistant.ToolCalls = make([]message.ToolCall, len(resp.Message.ToolCalls))
			for i, call := range resp.Message.ToolCalls {
				assistant.ToolCalls[i] = message.ToolCall{ID: call.ID, Name: call.Name, Arguments: call.Arguments}
			}
		}
		prep.history.Append(assistant)
		rt.observeReminderTick(prep.normalized.SessionID, ClockRounds)

		if err := chain.Execute(ctx, middleware.StageAfterAgent, state); err != nil {
			runErr = err
			return last, err
		}
		if len(resp.Message.ToolCalls) > 0 {
			endTurn, err := rt.executeToolCalls(ctx, resp.Message.ToolCalls, tools, chain, state, tracer, agentSpan, prep.normalized)
			if err != nil {
				runErr = err
				return last, err
			}
			if stopErr != nil {
				runErr = stopErr
				return resp, stopErr
			}
			if endTurn {
				// 工具请求收尾（如提问超时需等待用户指示）：不再进行下一轮
				// 模型迭代，以当前响应干净结束回合。
				runErr = nil
				rt.emitTurnCompletedNotification(ctx, hookAdapter, prep.normalized.SessionID)
				rt.emitPendingPostModelSwitch(ctx, hookAdapter)
				return resp, nil
			}
		}
		if len(resp.Message.ToolCalls) == 0 {
			if stopErr != nil {
				runErr = stopErr
				return resp, stopErr
			}
			if hookAdapter != nil {
				blockingError, err := hookAdapter.evaluateStop(ctx, resp.StopReason)
				if err != nil {
					runErr = err
					return resp, err
				}
				if blockingError != "" {
					stopReinjections++
					if stopReinjections > rt.opts.StopReinjectionLimit {
						// 票 05：重注入预算耗尽 → StopFailure 事件（旁路，失败
						// 仅记日志），错误原样返回。
						if err := hookAdapter.publish(hooks.Event{Type: hooks.StopFailure, Payload: hooks.StopFailurePayload{
							Reason:        "reinjection_exhausted",
							BlockingError: blockingError,
							Reinjections:  stopReinjections,
						}}); err != nil {
							runtimeLogger.warnf("[api:runLoop] StopFailure hook failed: session=%s err=%v", prep.normalized.SessionID, err)
						}
						runErr = fmt.Errorf("hooks: stop blocked: %s", blockingError)
						return resp, runErr
					}
					prep.history.Append(message.Message{
						Role:    "user",
						Content: fmt.Sprintf("[System] Stop blocked: %s. Please address this issue.", blockingError),
					})
					continue
				}
			}
			runErr = nil
			rt.emitTurnCompletedNotification(ctx, hookAdapter, prep.normalized.SessionID)
			rt.emitPendingPostModelSwitch(ctx, hookAdapter)
			return resp, nil
		}
	}
}

func (rt *Runtime) buildResponse(prep preparedRun, result runResult) *Response {
	events := []hooks.Event(nil)
	if prep.recorder != nil {
		events = prep.recorder.Drain()
	}
	resp := &Response{
		Mode:            prep.mode,
		RequestID:       prep.normalized.RequestID,
		Result:          convertRunResult(result),
		SkillResults:    prep.skillResults,
		Team:            prep.teamResult,
		Subagent:        prep.subagentResult,
		HookEvents:      events,
		ProjectConfig:   rt.Settings(),
		Settings:        rt.Settings(),
		SandboxSnapshot: rt.sandboxReport(),
		Tags:            maps.Clone(prep.normalized.Tags),
	}
	return resp
}

func (rt *Runtime) sandboxReport() SandboxReport {
	report := snapshotSandbox(rt.Sandbox())

	var roots []string
	if root := strings.TrimSpace(rt.sbRoot); root != "" {
		roots = append(roots, root)
	}
	report.Roots = cloneStrings(roots)

	allowed := make([]string, 0, len(rt.opts.Sandbox.AllowedPaths))
	for _, path := range rt.opts.Sandbox.AllowedPaths {
		if clean := strings.TrimSpace(path); clean != "" {
			allowed = append(allowed, clean)
		}
	}
	rt.mu.RLock()
	settingsSnapshot := rt.opts.settingsSnapshot
	rt.mu.RUnlock()
	for _, path := range additionalSandboxPaths(settingsSnapshot) {
		if clean := strings.TrimSpace(path); clean != "" {
			allowed = append(allowed, clean)
		}
	}
	report.AllowedPaths = cloneStrings(allowed)

	domains := rt.opts.Sandbox.NetworkAllow
	if len(domains) == 0 {
		domains = defaultNetworkAllowList(rt.opts.EntryPoint)
	}
	var cleanedDomains []string
	for _, domain := range domains {
		if host := strings.TrimSpace(domain); host != "" {
			cleanedDomains = append(cleanedDomains, host)
		}
	}
	report.AllowedDomains = cloneStrings(cleanedDomains)
	return report
}

func convertRunResult(res runResult) *Result {
	if res.response == nil {
		return nil
	}
	return &Result{
		Output:     strings.TrimSpace(res.response.Message.Content),
		StopReason: res.response.StopReason,
		Usage:      res.response.Usage,
		ToolCalls:  append([]model.ToolCall(nil), res.response.Message.ToolCalls...),
	}
}

func (rt *Runtime) executeSkills(ctx context.Context, prompt string, activation skills.ActivationContext, req *Request) ([]SkillExecution, string, error) {
	if rt.opts.skReg == nil {
		return nil, prompt, nil
	}
	matches := rt.opts.skReg.Match(activation)
	// 会话 skill 清单（子票 A）：绑定 agent 资源的会话只允许清单内技能自动
	// 激活（nil = 未绑定，全量保留）。forced 清单同受约束（见下方统一过滤）。
	var sessionSkillAllowed map[string]struct{}
	if rt.opts.SessionSkillGate != nil {
		sessionSkillAllowed = rt.opts.SessionSkillGate(req.SessionID)
	}
	matches = filterSkillMatches(matches, sessionSkillAllowed)
	forced := orderedForcedSkills(rt.opts.skReg, req.ForceSkills)
	matches = append(matches, forced...)
	matches = filterSkillMatches(matches, sessionSkillAllowed)
	if len(matches) == 0 {
		return nil, prompt, nil
	}
	prefix := ""
	injectBudget := skillInjectTotalLimit
	activated := make([]string, 0, len(matches))
	execs := make([]SkillExecution, 0, len(matches))
	seen := map[string]struct{}{}
	for _, match := range matches {
		skill := match.Skill
		if skill == nil {
			continue
		}
		name := skill.Definition().Name
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		activated = append(activated, name)
		res, err := skill.Execute(ctx, activation)
		execs = append(execs, SkillExecution{Definition: skill.Definition(), Result: res, Err: err})
		if err != nil {
			runtimeLogger.warnf("[api:executeSkills] skill=%s failed: %v", name, err)
			return execs, "", err
		}
		if isSkillBodyOutput(res.Output) {
			// 渐进披露（票 skill-progressive-disclosure）：SKILL.md 正文不进
			// 预加载段，全文只经 skill 工具按需加载（tool result）。
		} else if text, ok := skillOutputText(res.Output); ok {
			var injected string
			injected, injectBudget = clipSkillInjection(name, text, injectBudget)
			prefix = combinePrompt(prefix, injected)
		}
		activation.Metadata = mergeMetadata(activation.Metadata, res.Metadata)
		mergeTags(req, res.Metadata)
		applyCommandMetadata(req, res.Metadata)
	}
	if len(activated) > 0 {
		prefix = prependPrompt(prefix, skillActivationNotice(activated))
	}
	prompt = prependPrompt(prompt, prefix)
	if len(activation.Metadata) > 0 {
		if metaJSON, err := json.Marshal(activation.Metadata); err == nil {
			runtimeLogger.printf("[api:executeSkills] metadata %s", summarize("metadata", string(metaJSON), 200))
		}
	}
	prompt = applyPromptMetadata(prompt, activation.Metadata)
	return execs, prompt, nil
}

func (rt *Runtime) executeCollaborators(ctx context.Context, prompt string, activation skills.ActivationContext, req *Request) (*subagents.TeamResult, string, error) {
	if req == nil || rt.opts.subMgr == nil {
		return nil, prompt, nil
	}
	meta := map[string]any{
		"entrypoint": req.Mode.EntryPoint,
	}
	if len(req.Metadata) > 0 {
		for k, v := range req.Metadata {
			meta[k] = v
		}
	}
	if session := strings.TrimSpace(req.SessionID); session != "" {
		meta["session_id"] = session
	}
	dispatchCtx := ctx
	if dispatchCtx == nil {
		dispatchCtx = context.Background()
	}
	switch {
	case len(req.TeamMembers) > 0 || req.TeamMaxAgents > 0:
		res, err := rt.opts.subMgr.DispatchTeam(dispatchCtx, subagents.TeamRequest{
			Instruction:    prompt,
			Members:        cloneTeamMembers(req.TeamMembers),
			Activation:     activation,
			Metadata:       meta,
			ToolWhitelist:  cloneStrings(req.ToolWhitelist),
			MaxAgents:      req.TeamMaxAgents,
			MaxConcurrency: req.TeamMaxConcurrency,
		})
		if err != nil {
			runtimeLogger.warnf("[api:executeCollaborators] team dispatch failed: %v", err)
			return nil, "", err
		}
		prompt = combineCollaboratorPrompt(prompt, res.Members)
		return &res, prompt, nil
	default:
		return nil, prompt, nil
	}
}

func (rt *Runtime) executeSubagent(ctx context.Context, prompt string, activation skills.ActivationContext, req *Request) (*subagents.Result, string, error) {
	if req == nil {
		return nil, prompt, nil
	}
	if len(req.TeamMembers) > 0 || req.TeamMaxAgents > 0 {
		return nil, prompt, nil
	}

	def, builtin := applySubagentTarget(req)
	if rt.opts.subMgr == nil {
		return nil, prompt, nil
	}
	meta := map[string]any{
		"entrypoint": req.Mode.EntryPoint,
	}
	if len(req.Metadata) > 0 {
		for k, v := range req.Metadata {
			meta[k] = v
		}
	}
	if session := strings.TrimSpace(req.SessionID); session != "" {
		meta["session_id"] = session
	}
	request := subagents.Request{
		Target:        req.TargetSubagent,
		Instruction:   prompt,
		Activation:    activation,
		ToolWhitelist: cloneStrings(req.ToolWhitelist),
		Metadata:      meta,
	}
	dispatchCtx := ctx
	if dispatchCtx == nil {
		dispatchCtx = context.Background()
	}
	if subCtx, ok := buildSubagentContext(*req, def, builtin); ok {
		dispatchCtx = subagents.WithContext(dispatchCtx, subCtx)
	}
	res, err := rt.opts.subMgr.Dispatch(dispatchCtx, request)
	if err != nil {
		if errors.Is(err, subagents.ErrNoMatchingSubagent) && req.TargetSubagent == "" {
			return nil, prompt, nil
		}
		runtimeLogger.warnf("[api:executeSubagent] target=%s dispatch failed: %v", req.TargetSubagent, err)
		return nil, "", err
	}
	text := fmt.Sprint(res.Output)
	if strings.TrimSpace(text) != "" {
		prompt = strings.TrimSpace(text)
	}
	if len(res.Metadata) > 0 {
		if metaJSON, err := json.Marshal(res.Metadata); err == nil {
			runtimeLogger.printf("[api:executeSubagent] metadata %s", summarize("metadata", string(metaJSON), 200))
		}
	}
	prompt = applyPromptMetadata(prompt, res.Metadata)
	mergeTags(req, res.Metadata)
	applyCommandMetadata(req, res.Metadata)
	return &res, prompt, nil
}

// selectTurnModel 返回本回合应使用的模型实例（主对话回合与子代理回合共用）。
// 优先级：1) Request.ModelName 命名覆盖（会话级模型选择的机制基础，名字来自
// Options.NamedModels），2) Request.Model 档位覆盖，3) SubagentModelMapping
// 按子代理类型映射，4) 默认 Model。返回选中的模型、档位与名字——名字仅在
// 命名路径命中时非空，供回合 ctx 传递、子代理派发继承。
func (rt *Runtime) selectTurnModel(subagentType string, requestTier ModelTier, requestName string) (model.Model, ModelTier, string) {
	rt.mu.RLock()
	defer rt.mu.RUnlock()

	// Priority 1: 命名模型覆盖（会话级模型选择）。名字未注册时告警回落，
	// 不让配置漂移（模型被删/改名）炸掉在途会话的回合。
	if name := strings.TrimSpace(requestName); name != "" {
		if m, ok := rt.opts.NamedModels[name]; ok && m != nil {
			return m, "", name
		}
		runtimeLogger.warnf("[api] 请求模型 %q 未在 NamedModels 注册，回落默认选模 (subagent=%q tier=%q)", name, subagentType, requestTier)
	}

	// Priority 2: Request-level tier override (方案 C)
	if requestTier != "" {
		if m, ok := rt.opts.ModelPool[requestTier]; ok && m != nil {
			return m, requestTier, ""
		}
	}

	// Priority 3: Subagent type mapping (方案 A)
	if rt.opts.SubagentModelMapping != nil {
		canonical := strings.ToLower(strings.TrimSpace(subagentType))
		if tier, ok := rt.opts.SubagentModelMapping[canonical]; ok {
			if rt.opts.ModelPool != nil {
				if m, ok := rt.opts.ModelPool[tier]; ok && m != nil {
					return m, tier, ""
				}
			}
		}
	}

	// Priority 4: Default model
	return rt.opts.Model, "", ""
}

func (rt *Runtime) newTrimmer() *message.Trimmer {
	if rt.opts.TokenLimit <= 0 {
		return nil
	}
	return message.NewTrimmer(rt.opts.TokenLimit, nil)
}

func skillOutputText(output any) (string, bool) {
	if output == nil {
		return "", false
	}
	if m, ok := output.(map[string]any); ok {
		if body, ok := m["body"].(string); ok {
			return strings.TrimSpace(body), true
		}
	}
	return anyToString(output)
}

const (
	// skillInjectPerSkillLimit 单个 skill 非正文输出的注入字符（rune）上限，
	// 超限截断并附告警行（票 skill-progressive-disclosure 兜底护栏）。SKILL.md
	// 正文已不进预加载段，该上限只约束程序化 handler 的残留注入路径。
	skillInjectPerSkillLimit = 8 << 10
	// skillInjectTotalLimit 单回合 skill 注入总量硬上限（字节）：即使全部
	// 输出超限，预加载段也不越过该预算（锚定生产案例 449,721 字符的 5%
	// 红线 22,486 字符之下，留余量）。
	skillInjectTotalLimit = 16 << 10
	// skillTruncationMarkerReserve 截断告警行的预算预留（字节）：截断后文本
	// 连同告警行不越过剩余预算。
	skillTruncationMarkerReserve = 128
)

// skillActivationNotice 渲染本轮激活提示（渐进披露）：只带激活名单与按需
// 加载指引。name+description 全量清单已由 system prompt 的
// "# Available skills" 段承载（buildSkillsListing），此处不重复第二份清单。
func skillActivationNotice(names []string) string {
	return fmt.Sprintf("<skill-activation>\nAuto-activated skills this turn: %s. Full SKILL.md text is not preloaded; load it on demand with the skill tool ({\"command\":\"<name>\"}) before following the skill.\n</skill-activation>", strings.Join(names, ", "))
}

// isSkillBodyOutput 判定 handler 输出是否为 SKILL.md 正文形态（loader
// loadSkillContent 产出的 body map）。该形态一律不进预加载段；程序化
// handler 的其余输出保留注入，但受 clipSkillInjection 上限约束。
func isSkillBodyOutput(output any) bool {
	m, ok := output.(map[string]any)
	if !ok {
		return false
	}
	switch m["body"].(type) {
	case string, []byte:
		return true
	}
	return false
}

// clipSkillInjection 施加单条与总量上限：返回注入文本与剩余预算。降级语义
// 是截断而非弃置：单条超 8K rune 先截；rune 上限内仍超字节预算的（CJK 重度
// 输出 rune 少而字节多）按字节再截到预算内——两者都附告警行。只有预算真耗
// 尽（剩余连告警行都放不下）才整条弃置，只走日志不进 prompt。截断按 rune
// 边界切（byte 切会把多字节字符切出无效 UTF-8）。
func clipSkillInjection(name, text string, budget int) (string, int) {
	drop := func() (string, int) {
		runtimeLogger.warnf("[api:executeSkills] skill=%s output dropped: skill injection budget exhausted", name)
		return "", budget
	}
	if budget <= 0 {
		return drop()
	}
	usable := budget - skillTruncationMarkerReserve
	limit := skillInjectPerSkillLimit
	if usable < limit {
		limit = usable
	}
	if limit <= 0 {
		return drop()
	}
	truncated := false
	if stringLen(text) > limit {
		text = truncateRunes(text, limit)
		truncated = true
	}
	if len(text) > usable {
		text = truncateUTF8(text, usable)
		truncated = true
	}
	if truncated {
		text += fmt.Sprintf("\n[skill %s: output truncated at %d bytes]", name, len(text))
	}
	if len(text) > budget {
		// 防御性兜底：截断后文本 ≤ usable + 预留 = budget，正常不会走到。
		return drop()
	}
	return text, budget - len(text)
}

// truncateRunes rune 边界安全截断（按 rune 数）。
func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}
