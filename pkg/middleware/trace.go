package middleware

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html/template"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/lzq70112/agentsdk-go/pkg/runtime/skills"
)

// TraceMiddleware records middleware activity per session and renders a
// lightweight HTML viewer alongside JSONL logs.
type TraceMiddleware struct {
	outputDir   string
	sessions    map[string]*traceSession
	tmpl        *template.Template
	mu          sync.Mutex
	clock       func() time.Time
	traceSkills bool
	// 票 40 #101：会话上限与 LRU 淘汰次序（最近使用在尾）。上限兜底防长
	// 进程 sessions 无限增长；events 上限与渲染节流见 traceSessionLimits。
	sessionLimit int
	sessionEvict []string
	eventLimit   int
	renderEveryN int
}

type traceSession struct {
	id        string
	createdAt time.Time
	updatedAt time.Time
	timestamp string
	jsonPath  string
	htmlPath  string
	jsonFile  *os.File
	events    []TraceEvent
	mu        sync.Mutex
}

// 票 40 #101 防泄漏参数：单会话 events 封顶（超限丢最旧，JSONL 完整保留在
// 盘上不受影响）；每 renderEveryN 条事件才重渲一次 HTML（避免每条全量重渲
// 的 O(n²) CPU 恶化）。
const (
	defaultSessionLimit = 64
	defaultEventLimit   = 1000
	defaultRenderEveryN = 20
)

// TraceContextKey identifies values stored in a context for trace middleware consumers.
type TraceContextKey string

const (
	// TraceSessionIDContextKey stores the trace-specific session identifier.
	TraceSessionIDContextKey TraceContextKey = "trace.session_id"
	// SessionIDContextKey stores the generic session identifier fallback.
	SessionIDContextKey TraceContextKey = "session_id"

	traceSkillBeforeKey = "trace.skills.before"
	traceSkillNamesKey  = "trace.skills.names"
	skillsRegistryValue = "skills.registry"
	forceSkillsValue    = "request.force_skills"
)

// TraceOption customizes optional TraceMiddleware behavior.
type TraceOption func(*TraceMiddleware)

// WithSkillTracing enables ForceSkills body-size logging.
func WithSkillTracing(enabled bool) TraceOption {
	return func(tm *TraceMiddleware) {
		tm.traceSkills = enabled
	}
}

var parseTraceTemplate = func() (*template.Template, error) {
	return template.New("trace-viewer").Parse(traceHTMLTemplate)
}

// NewTraceMiddleware builds a TraceMiddleware that writes to outputDir
// (defaults to .trace when empty).
func NewTraceMiddleware(outputDir string, opts ...TraceOption) *TraceMiddleware {
	dir := strings.TrimSpace(outputDir)
	if dir == "" {
		dir = ".trace"
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		log.Printf("trace middleware: mkdir %s: %v", dir, err)
	}

	tmpl, err := parseTraceTemplate()
	if err != nil {
		log.Printf("trace middleware: template parse: %v", err)
	}

	mw := &TraceMiddleware{
		outputDir:    dir,
		sessions:     map[string]*traceSession{},
		tmpl:         tmpl,
		clock:        time.Now,
		sessionLimit: defaultSessionLimit,
		eventLimit:   defaultEventLimit,
		renderEveryN: defaultRenderEveryN,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(mw)
		}
	}
	return mw
}

func (m *TraceMiddleware) Name() string { return "trace" }

func (m *TraceMiddleware) BeforeAgent(ctx context.Context, st *State) error {
	m.traceSkillsSnapshot(ctx, st, true)
	m.record(ctx, StageBeforeAgent, st)
	return nil
}

func (m *TraceMiddleware) BeforeTool(ctx context.Context, st *State) error {
	m.record(ctx, StageBeforeTool, st)
	return nil
}

func (m *TraceMiddleware) AfterTool(ctx context.Context, st *State) error {
	m.record(ctx, StageAfterTool, st)
	return nil
}

func (m *TraceMiddleware) AfterAgent(ctx context.Context, st *State) error {
	m.traceSkillsSnapshot(ctx, st, false)
	m.record(ctx, StageAfterAgent, st)
	return nil
}

// Close releases all open file handles held by trace sessions.
func (m *TraceMiddleware) Close() {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, sess := range m.sessions {
		sess.mu.Lock()
		if sess.jsonFile != nil {
			sess.jsonFile.Close()
			sess.jsonFile = nil
		}
		sess.mu.Unlock()
	}
}

func (m *TraceMiddleware) record(ctx context.Context, stage Stage, st *State) {
	if m == nil || st == nil {
		return
	}
	ensureStateValues(st)
	sessionID := m.resolveSessionID(ctx, st)
	now := m.now()
	evt := TraceEvent{
		Timestamp: now,
		Stage:     stageName(stage),
		Iteration: st.Iteration,
		SessionID: sessionID,
	}
	evt.Input, evt.Output = stageIO(stage, st)
	evt.Input = sanitizePayload(evt.Input)
	evt.Output = sanitizePayload(evt.Output)
	evt.ModelRequest = captureModelRequest(stage, st)
	evt.ModelResponse = captureModelResponse(stage, st)
	evt.ToolCall = captureToolCall(stage, st)
	evt.ToolResult = captureToolResult(stage, st, evt.ToolCall)
	evt.Error = captureTraceError(stage, st, evt.ToolResult)
	evt.DurationMS = m.trackDuration(stage, st, now)

	sess := m.sessionFor(sessionID)
	if sess == nil {
		return
	}
	sess.append(evt, m)
}

func (m *TraceMiddleware) sessionFor(id string) *traceSession {
	if id == "" {
		id = "session"
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	if sess, ok := m.sessions[id]; ok {
		// 票 40 #101：LRU——命中即移到队尾。
		m.touchSessionLocked(id)
		return sess
	}

	sess, err := m.newSessionLocked(id)
	if err != nil {
		m.logf("create session %s: %v", id, err)
		return nil
	}
	m.sessions[id] = sess
	m.sessionEvict = append(m.sessionEvict, id)
	// 超上限时淘汰最久未用会话（关文件防句柄泄漏）。
	for len(m.sessions) > m.sessionLimit && len(m.sessionEvict) > 0 {
		oldest := m.sessionEvict[0]
		m.sessionEvict = m.sessionEvict[1:]
		if victim, ok := m.sessions[oldest]; ok && oldest != id {
			if victim.jsonFile != nil {
				victim.mu.Lock()
				victim.jsonFile.Close()
				victim.jsonFile = nil
				victim.mu.Unlock()
			}
			delete(m.sessions, oldest)
		}
	}
	return sess
}

func (m *TraceMiddleware) touchSessionLocked(id string) {
	for i, key := range m.sessionEvict {
		if key == id {
			m.sessionEvict = append(m.sessionEvict[:i], m.sessionEvict[i+1:]...)
			break
		}
	}
	m.sessionEvict = append(m.sessionEvict, id)
}

func (m *TraceMiddleware) newSessionLocked(id string) (*traceSession, error) {
	if err := os.MkdirAll(m.outputDir, 0o755); err != nil {
		return nil, err
	}
	timestamp := m.now().UTC().Format(time.RFC3339)
	safeID := sanitizeSessionComponent(id)
	base := fmt.Sprintf("log-%s", safeID)
	jsonPath := filepath.Join(m.outputDir, base+".jsonl")
	htmlPath := filepath.Join(m.outputDir, base+".html")
	file, err := os.OpenFile(jsonPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	now := m.now()
	return &traceSession{
		id:        id,
		timestamp: timestamp,
		jsonPath:  jsonPath,
		htmlPath:  htmlPath,
		jsonFile:  file,
		createdAt: now,
		updatedAt: now,
		events:    []TraceEvent{},
	}, nil
}

func sanitizeSessionComponent(id string) string {
	const fallback = "session"
	if strings.TrimSpace(id) == "" {
		return fallback
	}
	var b strings.Builder
	b.Grow(len(id))
	for _, r := range id {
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

func (sess *traceSession) append(evt TraceEvent, owner *TraceMiddleware) {
	if sess == nil || owner == nil {
		return
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()

	sess.events = append(sess.events, evt)
	// 票 40 #101：events 封顶，超限丢最旧（JSONL 落盘不受影响）。
	if owner.eventLimit > 0 && len(sess.events) > owner.eventLimit {
		drop := len(sess.events) - owner.eventLimit
		sess.events = append(sess.events[:0], sess.events[drop:]...)
	}
	if sess.jsonFile != nil {
		if err := writeJSONLine(sess.jsonFile, evt); err != nil {
			owner.logf("write jsonl %s: %v", sess.jsonPath, err)
		}
	} else {
		owner.logf("json file handle missing for %s", sess.id)
	}

	sess.updatedAt = owner.now()
	// 票 40 #101：渲染节流——每 renderEveryN 条渲一次，避免每条事件全量
	// 重渲 HTML 的 O(n²) CPU 恶化（最新 events 数仍随下次渲染落盘）。
	if owner.renderEveryN > 0 && len(sess.events)%owner.renderEveryN != 0 && len(sess.events) != 1 {
		return
	}
	if err := owner.renderHTML(sess); err != nil {
		owner.logf("render html %s: %v", sess.htmlPath, err)
	}
}

func writeJSONLine(f *os.File, evt TraceEvent) error {
	if f == nil {
		return nil
	}
	line, err := json.Marshal(evt)
	if err != nil {
		return err
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		return err
	}
	return nil
}

func (m *TraceMiddleware) renderHTML(sess *traceSession) error {
	if sess == nil {
		return nil
	}
	data := traceTemplateData{
		SessionID:  sess.id,
		CreatedAt:  sess.createdAt.UTC().Format(time.RFC3339),
		UpdatedAt:  sess.updatedAt.UTC().Format(time.RFC3339),
		EventCount: len(sess.events),
		JSONLog:    filepath.Base(sess.jsonPath),
	}
	tokens, duration := aggregateStats(sess.events)
	data.TotalTokens = tokens
	data.TotalDuration = duration
	raw, err := json.Marshal(sess.events)
	if err != nil {
		sanitized := make([]TraceEvent, 0, len(sess.events))
		for _, evt := range sess.events {
			sanitized = append(sanitized, TraceEvent{
				Timestamp: evt.Timestamp,
				Stage:     evt.Stage,
				Iteration: evt.Iteration,
				SessionID: evt.SessionID,
			})
		}
		raw, err = json.Marshal(sanitized)
		if err != nil {
			raw = []byte("[]")
		}
	}
	// 票 40 #111：json.Marshal 不转义 </script>，事件里若含 "</script>"
	// 字面量会提前闭合查看器的 <script> 形成存储型 XSS。注入前把 "</" 统一
	// 改写为 "<\/"（JSON 语义等价、JS 解析一致），消除 script 闭合序列。
	escaped := bytes.ReplaceAll(raw, []byte("</"), []byte(`<\/`))
	// EventsJSON is json.Marshal output with "</" escaped to "<\/" (see above),
	// so it cannot close the embedding <script> element.
	// #nosec G203 -- Trusted, server-generated JSON with script-closing sequences escaped.
	data.EventsJSON = template.JS(string(escaped))

	var buf bytes.Buffer
	if m.tmpl != nil {
		if err := m.tmpl.Execute(&buf, data); err != nil {
			return err
		}
	} else {
		buf.WriteString("<html><body><pre>")
		template.HTMLEscape(&buf, raw)
		buf.WriteString("</pre></body></html>")
	}

	if err := writeAtomic(sess.htmlPath, buf.Bytes()); err != nil {
		return err
	}
	return nil
}

func writeAtomic(path string, data []byte) error {
	return writeAtomicWith(path, data, os.MkdirAll, func(dir, pattern string) (tempFile, error) {
		return os.CreateTemp(dir, pattern)
	}, os.Rename, os.Remove)
}

type tempFile interface {
	Write([]byte) (int, error)
	Close() error
	Name() string
}

func writeAtomicWith(
	path string,
	data []byte,
	mkdirAll func(string, os.FileMode) error,
	createTemp func(string, string) (tempFile, error),
	rename func(string, string) error,
	remove func(string) error,
) error {
	dir := filepath.Dir(path)
	if err := mkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := createTemp(dir, "trace-*.html")
	if err != nil {
		return err
	}
	defer func() {
		if err := remove(tmp.Name()); err != nil {
			// Best-effort cleanup: temp file may already be renamed/removed.
			_ = err
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		if closeErr := tmp.Close(); closeErr != nil {
			// Best-effort close: preserve the original write error.
			_ = closeErr
		}
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return rename(tmp.Name(), path)
}

func (m *TraceMiddleware) resolveSessionID(ctx context.Context, st *State) string {
	if st != nil {
		if id := firstString(st.Values, "trace.session_id", "session_id", "sessionID", "session"); id != "" {
			return id
		}
	}
	if id := contextString(ctx, TraceSessionIDContextKey); id != "" {
		return id
	}
	if id := contextString(ctx, SessionIDContextKey); id != "" {
		return id
	}
	if id := contextString(ctx, "trace.session_id"); id != "" {
		return id
	}
	if id := contextString(ctx, "session_id"); id != "" {
		return id
	}
	if st != nil {
		return fmt.Sprintf("session-%p", st)
	}
	return fmt.Sprintf("session-%d", m.now().UnixNano())
}

func contextString(ctx context.Context, key any) string {
	if ctx == nil || key == nil {
		return ""
	}
	return anyToString(ctx.Value(key))
}

func firstString(values map[string]any, keys ...string) string {
	if len(keys) == 0 || len(values) == 0 {
		return ""
	}
	for _, key := range keys {
		if val, ok := values[key]; ok {
			if s := anyToString(val); s != "" {
				return s
			}
		}
	}
	return ""
}

func anyToString(v any) string {
	switch val := v.(type) {
	case string:
		return strings.TrimSpace(val)
	case fmt.Stringer:
		return strings.TrimSpace(val.String())
	case []byte:
		return strings.TrimSpace(string(val))
	}
	return ""
}

func stageIO(stage Stage, st *State) (any, any) {
	if st == nil {
		return nil, nil
	}
	switch stage {
	case StageBeforeAgent:
		if st.ModelInput != nil {
			return st.ModelInput, nil
		}
		return st.Agent, nil
	case StageBeforeTool:
		return st.ToolCall, nil
	case StageAfterTool:
		return st.ToolCall, st.ToolResult
	case StageAfterAgent:
		return st.ModelInput, st.ModelOutput
	default:
		return nil, nil
	}
}

func stageName(stage Stage) string {
	switch stage {
	case StageBeforeAgent:
		return "before_agent"
	case StageBeforeTool:
		return "before_tool"
	case StageAfterTool:
		return "after_tool"
	case StageAfterAgent:
		return "after_agent"
	default:
		return fmt.Sprintf("stage_%d", stage)
	}
}

func (m *TraceMiddleware) now() time.Time {
	if m == nil || m.clock == nil {
		return time.Now()
	}
	return m.clock()
}

func (m *TraceMiddleware) logf(format string, args ...any) {
	log.Printf("trace middleware: "+format, args...)
}

func (m *TraceMiddleware) traceSkillsSnapshot(ctx context.Context, st *State, before bool) {
	if m == nil || !m.traceSkills || st == nil {
		return
	}
	ensureStateValues(st)
	names := forceSkillsFromState(st.Values)
	if len(names) == 0 {
		return
	}
	registry := registryFromState(st.Values)
	if registry == nil {
		return
	}
	snapshot := skillBodies(registry, names)
	if before {
		st.Values[traceSkillNamesKey] = names
		st.Values[traceSkillBeforeKey] = snapshot
		return
	}

	beforeSnapshot, ok := st.Values[traceSkillBeforeKey].(map[string]int)
	if !ok || len(beforeSnapshot) == 0 {
		return
	}

	ordered := orderedSkillNames(names, beforeSnapshot, snapshot)
	for _, name := range ordered {
		m.logf("skill=%s body_before=%d body_after=%d", name, beforeSnapshot[name], snapshot[name])
	}
}

func forceSkillsFromState(values map[string]any) []string {
	if len(values) == 0 {
		return nil
	}
	if names := stringList(values[forceSkillsValue]); len(names) > 0 {
		return names
	}
	return stringList(values[traceSkillNamesKey])
}

func registryFromState(values map[string]any) *skills.Registry {
	if len(values) == 0 {
		return nil
	}
	if reg, ok := values[skillsRegistryValue].(*skills.Registry); ok {
		return reg
	}
	return nil
}

func skillBodies(reg *skills.Registry, names []string) map[string]int {
	if reg == nil || len(names) == 0 {
		return nil
	}
	out := make(map[string]int, len(names))
	seen := map[string]struct{}{}
	for _, name := range names {
		key := strings.ToLower(strings.TrimSpace(name))
		if key == "" {
			continue
		}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}

		skill, ok := reg.Get(key)
		if !ok {
			continue
		}
		out[skill.Definition().Name] = skillBodySize(skill.Handler())
	}
	return out
}

type bodySizer interface {
	BodyLength() (int, bool)
}

func skillBodySize(handler skills.Handler) int {
	if handler == nil {
		return 0
	}
	if sizer, ok := handler.(bodySizer); ok && sizer != nil {
		if size, loaded := sizer.BodyLength(); loaded {
			return size
		}
		return 0
	}
	return 0
}

func stringList(value any) []string {
	switch v := value.(type) {
	case []string:
		return dedupeStrings(v)
	case []any:
		out := make([]string, 0, len(v))
		for _, val := range v {
			if s := anyToString(val); s != "" {
				out = append(out, s)
			}
		}
		return dedupeStrings(out)
	default:
		if s := anyToString(v); s != "" {
			return []string{s}
		}
	}
	return nil
}

func dedupeStrings(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	seen := map[string]struct{}{}
	result := make([]string, 0, len(values))
	for _, value := range values {
		val := strings.ToLower(strings.TrimSpace(value))
		if val == "" {
			continue
		}
		if _, ok := seen[val]; ok {
			continue
		}
		seen[val] = struct{}{}
		result = append(result, val)
	}
	return result
}

func orderedSkillNames(names []string, before, after map[string]int) []string {
	seen := map[string]struct{}{}
	order := make([]string, 0, len(names))
	for _, name := range names {
		norm := strings.TrimSpace(name)
		if norm == "" {
			continue
		}
		if _, ok := seen[norm]; ok {
			continue
		}
		seen[norm] = struct{}{}
		order = append(order, norm)
	}

	var extras []string
	for key := range before {
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		extras = append(extras, key)
	}
	for key := range after {
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		extras = append(extras, key)
	}
	if len(extras) > 0 {
		sort.Strings(extras)
		order = append(order, extras...)
	}
	return order
}
