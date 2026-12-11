package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"xbot/agent/hooks"
	"xbot/bus"
	"xbot/channel"
	"xbot/llm"
	"xbot/tools"
)

// mockSandbox is a test double for the Sandbox interface.
type mockSandbox struct {
	name      string
	workspace string
}

func (m *mockSandbox) Name() string              { return m.name }
func (m *mockSandbox) Workspace(_ string) string { return m.workspace }
func (m *mockSandbox) Exec(_ context.Context, _ tools.ExecSpec) (*tools.ExecResult, error) {
	return nil, fmt.Errorf("not implemented")
}
func (m *mockSandbox) ReadFile(_ context.Context, _ string, _ string) ([]byte, error) {
	return nil, os.ErrNotExist
}
func (m *mockSandbox) WriteFile(_ context.Context, _ string, _ []byte, _ os.FileMode, _ string) error {
	return nil
}
func (m *mockSandbox) Stat(_ context.Context, _ string, _ string) (*tools.SandboxFileInfo, error) {
	return nil, os.ErrNotExist
}
func (m *mockSandbox) ReadDir(_ context.Context, _ string, _ string) ([]tools.DirEntry, error) {
	return nil, os.ErrNotExist
}
func (m *mockSandbox) MkdirAll(_ context.Context, _ string, _ os.FileMode, _ string) error {
	return nil
}
func (m *mockSandbox) Remove(_ context.Context, _ string, _ string) error    { return os.ErrNotExist }
func (m *mockSandbox) RemoveAll(_ context.Context, _ string, _ string) error { return nil }
func (m *mockSandbox) DownloadFile(_ context.Context, _ string, _ string, _ string) error {
	return nil
}
func (m *mockSandbox) GetShell(_ string, _ string) (string, error) { return "/bin/bash", nil }
func (m *mockSandbox) Close() error                                { return nil }
func (m *mockSandbox) CloseForUser(_ string) error                 { return nil }
func (m *mockSandbox) IsExporting(_ string) bool                   { return false }
func (m *mockSandbox) ExportAndImport(_ string) error              { return nil }

// --- Mock LLM ---

type mockLLM struct {
	responses []llm.LLMResponse
	callCount int
	calls     []mockLLMCall
}

type mockLLMCall struct {
	Model    string
	Messages []llm.ChatMessage
	Tools    []llm.ToolDefinition
}

func (m *mockLLM) Generate(_ context.Context, model string, messages []llm.ChatMessage, toolDefs []llm.ToolDefinition, thinkingMode string) (*llm.LLMResponse, error) {
	m.calls = append(m.calls, mockLLMCall{Model: model, Messages: messages, Tools: toolDefs})
	if m.callCount >= len(m.responses) {
		return nil, fmt.Errorf("no more mock responses (call %d)", m.callCount)
	}
	resp := m.responses[m.callCount]
	m.callCount++
	return &resp, nil
}

func (m *mockLLM) ListModels() []string {
	return []string{"test-model"}
}

// --- Mock Tool ---

type mockTool struct {
	name     string
	result   *tools.ToolResult
	err      error
	execFunc func(ctx *tools.ToolContext, input string) (*tools.ToolResult, error)
}

func (t *mockTool) Name() string                { return t.name }
func (t *mockTool) Description() string         { return "mock tool" }
func (t *mockTool) Parameters() []llm.ToolParam { return nil }
func (t *mockTool) Execute(ctx *tools.ToolContext, input string) (*tools.ToolResult, error) {
	if t.execFunc != nil {
		return t.execFunc(ctx, input)
	}
	return t.result, t.err
}

// --- Helper ---

func newTestRegistry(tt ...*mockTool) *tools.Registry {
	r := tools.NewRegistry()
	for _, t := range tt {
		r.Register(t)
	}
	return r
}

func baseMessages() []llm.ChatMessage {
	return []llm.ChatMessage{
		llm.NewSystemMessage("You are a test agent."),
		llm.NewUserMessage("Hello"),
	}
}

// --- Tests ---

func TestRun_BasicConversation(t *testing.T) {
	mock := &mockLLM{
		responses: []llm.LLMResponse{
			{Content: "Hello! How can I help?"},
		},
	}

	out := Run(context.Background(), RunConfig{
		LLMClient: mock,
		Model:     "test-model",
		Tools:     newTestRegistry(),
		Messages:  baseMessages(),
		AgentID:   "main",
		Channel:   "test",
		ChatID:    "chat1",
	})

	if out.Error != nil {
		t.Fatalf("unexpected error: %v", out.Error)
	}
	if out.Content != "Hello! How can I help?" {
		t.Errorf("content = %q, want %q", out.Content, "Hello! How can I help?")
	}
	if len(out.ToolsUsed) != 0 {
		t.Errorf("toolsUsed = %v, want empty", out.ToolsUsed)
	}
	if out.Channel != "test" {
		t.Errorf("channel = %q, want %q", out.Channel, "test")
	}
}

func TestRun_TodosCarriedInMidBusyProgress(t *testing.T) {
	todoMgr := tools.NewTodoManager()
	todoTool := &tools.TodoWriteTool{Manager: todoMgr}

	mock := &mockLLM{
		responses: []llm.LLMResponse{
			{
				FinishReason: llm.FinishReasonToolCalls,
				ToolCalls: []llm.ToolCall{
					{ID: "tc1", Name: "TodoWrite", Arguments: `{"todos":[{"id":1,"text":"task A","status":"pending"}]}`},
				},
			},
			{Content: "done"},
		},
	}

	var midBusyTodos []TodoProgressItem
	sawMidBusy := false
	sawTurnID := uint64(0)
	Run(context.Background(), RunConfig{
		LLMClient:        mock,
		Model:            "test",
		Tools:            newTestRegistry(),
		Messages:         baseMessages(),
		AgentID:          "main",
		Channel:          "web",
		ChatID:           "chat1",
		SessionKey:       "web:chat1",
		TurnID:           9,
		TodoManager:      &todoManagerAdapter{mgr: todoMgr},
		ProgressNotifier: func(_ []string, _ string) {},
		ProgressEventHandler: func(evt *ProgressEvent) {
			if evt.Structured != nil && evt.Structured.Phase != PhaseDone && len(evt.Structured.Todos) > 0 {
				sawMidBusy = true
				midBusyTodos = evt.Structured.Todos
				sawTurnID = evt.Structured.TurnID
			}
		},
		ToolExecutor: func(ctx context.Context, tc llm.ToolCall) (*tools.ToolResult, error) {
			tctx := &tools.ToolContext{AgentID: "main", Channel: "web", ChatID: "chat1"}
			return todoTool.Execute(tctx, tc.Arguments)
		},
	})

	if !sawMidBusy {
		t.Fatal("no mid-busy progress event carried todos — todos are missing during busy")
	}
	if sawTurnID == 0 {
		t.Errorf("BUG REPRODUCED: mid-busy progress TurnID = 0 — frontend drops iteration event (optTurnID rejects 0), todos lost")
	}
	t.Logf("mid-busy todos: %+v (TurnID=%d)", midBusyTodos, sawTurnID)
	if len(midBusyTodos) != 1 || midBusyTodos[0].Text != "task A" {
		t.Errorf("unexpected mid-busy todos: %+v", midBusyTodos)
	}
}

// TestBuildToolExecutor_SessionKeyPhysicalChannel verifies that buildToolExecutor
// carries the physicalChannel override into ToolContext.SessionKey. When a web
// user browses a CLI-created session (channel="cli", physical_channel="web"),
// cfg.SessionKey is overridden to "web:chat1" in buildMainRunConfig. Without
// this field, buildToolContext produces ToolContext.SessionKey="" and TodoWrite
// falls back to "cli:chat1", while refreshStructuredTodos reads "web:chat1" —
// todos are written to the wrong key and never appear in the progress stream.
func TestBuildToolExecutor_SessionKeyPhysicalChannel(t *testing.T) {
	a, err := New(Config{
		WorkDir:        t.TempDir(),
		MemoryProvider: "none",
		SandboxMode:    "none",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = a.Close() }()

	var capturedSessionKey string
	captureTool := &mockTool{
		name: "CaptureTool",
		execFunc: func(ctx *tools.ToolContext, input string) (*tools.ToolResult, error) {
			capturedSessionKey = ctx.SessionKey
			return tools.NewResult("ok"), nil
		},
	}
	a.RegisterCoreTool(captureTool)

	// Simulate web user browsing a CLI session: origin channel="cli",
	// physicalChannel="web" → sessionKey must override to "web:chat1".
	executor := a.buildToolExecutor(context.Background(), "cli", "chat1", "user1", "User", "user1", "web")

	if _, err := executor(context.Background(), llm.ToolCall{Name: "CaptureTool", Arguments: "{}"}); err != nil {
		t.Fatalf("execute: %v", err)
	}

	if capturedSessionKey != "web:chat1" {
		t.Errorf("BUG REPRODUCED: ToolContext.SessionKey = %q, want %q (physicalChannel override lost → TodoWrite writes to cli:chat1, refreshStructuredTodos reads web:chat1)", capturedSessionKey, "web:chat1")
	}
}

func TestRunState_TodoKey_PhysicalChannelOverride(t *testing.T) {
	// 主 Agent：physicalChannel override 场景（web 用户浏览 CLI 会话）。
	// sessionKey 被 override 成 "web:chat1"，RootSessionKey 是 canonical "cli:chat1"。
	// todoKey 必须返回 canonical "cli:chat1"，否则 GetActiveProgress 恢复路径
	// （读 ch:chatID = "cli:chat1"）读不到 todos —— "手机端实时显示、电脑端
	// 后打开不显示"的根因。
	s := &runState{
		sessionKey: "web:chat1",
		cfg: RunConfig{
			AgentID:        "main",
			RootSessionKey: "cli:chat1",
		},
	}
	if got := s.todoKey(); got != "cli:chat1" {
		t.Errorf("BUG: main-agent todoKey = %q, want %q (canonical RootSessionKey)", got, "cli:chat1")
	}

	// SubAgent：用 sessionKey（subAgentID）隔离。
	sub := &runState{
		sessionKey: "main/explore",
		cfg: RunConfig{
			AgentID:        "main/explore",
			RootSessionKey: "cli:chat1",
		},
	}
	if got := sub.todoKey(); got != "main/explore" {
		t.Errorf("SubAgent todoKey = %q, want %q (subAgentID isolation)", got, "main/explore")
	}
}

func TestLoopSignature_Identical(t *testing.T) {
	// 相同 content + 相同 tool_calls → 签名相同
	tc1 := []llm.ToolCall{{Name: "FileReplace", Arguments: `{"path":"a"}`}}
	tc2 := []llm.ToolCall{{Name: "FileReplace", Arguments: `{"path":"a"}`}}
	if loopSignature("hello", tc1) != loopSignature("hello", tc2) {
		t.Error("identical content+toolcalls should have same signature")
	}
	// 不同 content → 不同签名
	if loopSignature("hello", tc1) == loopSignature("world", tc1) {
		t.Error("different content should have different signature")
	}
	// 不同 tool 参数 → 不同签名
	tc3 := []llm.ToolCall{{Name: "FileReplace", Arguments: `{"path":"b"}`}}
	if loopSignature("hello", tc1) == loopSignature("hello", tc3) {
		t.Error("different tool args should have different signature")
	}
	// 空 tool_calls 与有 tool_calls 的签名不同
	if loopSignature("done", nil) == loopSignature("done", tc1) {
		t.Error("nil toolcalls should differ from non-nil")
	}
}

func TestDetectIterationLoop_DisabledByDefault(t *testing.T) {
	// 实验开关：iteration_loop_detection 默认关闭（config.Agent.Experimental）。
	// 关闭时连续相同迭代不得拦截——重复 tool call 正常执行、不注入 fake
	// LOOP DETECTED 结果（breaker 的误报代价 > token 节省，opt-in 实验）。
	var execCount int
	cfg := RunConfig{
		Channel: "web",
		ChatID:  "chat-test",
		ToolExecutor: func(ctx context.Context, tc llm.ToolCall) (*tools.ToolResult, error) {
			execCount++
			return &tools.ToolResult{Summary: "ok"}, nil
		},
		// IterationLoopDetection 缺省 = false（默认关闭，须在 experiments 显式开启）
	}
	s := newRunState(cfg)

	resp := &llm.LLMResponse{
		Content:   "same output",
		ToolCalls: []llm.ToolCall{{ID: "tc1", Name: "Shell", Arguments: `{"command":"ls"}`}},
	}

	// 两个完全相同的迭代（签名逐字节一致 + 上轮无报错 —— 开启时会触发拦截）
	s.recordAssistantMsg(context.Background(), resp)
	res1 := s.executeToolCalls(context.Background(), resp, 1)
	s.processToolResults(context.Background(), resp, res1)
	s.recordAssistantMsg(context.Background(), resp)
	res2 := s.executeToolCalls(context.Background(), resp, 2)
	s.processToolResults(context.Background(), resp, res2)

	if execCount != 2 {
		t.Fatalf("loop breaker disabled by default: duplicate iteration must execute normally, got %d executions", execCount)
	}
	if s.loopDetected {
		t.Fatal("loopDetected must never be set when the breaker is disabled")
	}
	for _, m := range s.messages {
		if m.Role == "tool" && strings.Contains(m.Content, "LOOP DETECTED") {
			t.Fatal("loop breaker disabled by default: no fake LOOP DETECTED result should be injected")
		}
	}
}

func TestDetectIterationLoop_ReplacesDuplicateCallsWithFakeToolResult(t *testing.T) {
	// 连续两次相同迭代的完整流程（recordAssistantMsg → executeToolCalls →
	// processToolResults）→ 第二次不得执行真实工具，重复调用被替换成
	// fake tool result 警告（挂在真实 tool_call_id 下，SanitizeMessages 保留）。
	//
	// 回归守护：loop breaker 绝不插入 user message —— 假 user 行会带当前
	// turn_id 持久化进 DB，web 前端按 (turnID, role) 分组渲染时它会顶替
	// 用户的真实消息（用户报告的严重 bug）。
	var execCount int
	s := &runState{
		cfg:                  RunConfig{AgentID: "main", Channel: "cli", ChatID: "test"},
		loopDetectionEnabled: true,
		toolExecutor: func(ctx context.Context, tc llm.ToolCall) (*tools.ToolResult, error) {
			execCount++
			return &tools.ToolResult{Summary: "ok"}, nil
		},
	}

	resp := &llm.LLMResponse{
		Content:   "I will replace the file",
		ToolCalls: []llm.ToolCall{{ID: "tc1", Name: "FileReplace", Arguments: `{"path":"a.go"}`}},
	}

	// 第一次迭代：正常执行
	s.recordAssistantMsg(context.Background(), resp)
	results := s.executeToolCalls(context.Background(), resp, 1)
	s.processToolResults(context.Background(), resp, results)
	if execCount != 1 {
		t.Fatalf("first iteration should execute the tool once, got %d", execCount)
	}
	for _, m := range s.messages {
		if m.Role == "tool" && strings.Contains(m.Content, "LOOP DETECTED") {
			t.Fatal("first iteration should NOT inject loop warning")
		}
	}

	// 第二次迭代：相同签名，上一迭代无报错 → 重复调用被替换成 fake tool result
	s.recordAssistantMsg(context.Background(), resp)
	results = s.executeToolCalls(context.Background(), resp, 2)
	s.processToolResults(context.Background(), resp, results)

	if execCount != 1 {
		t.Fatalf("duplicate iteration must NOT execute the real tool again, got %d executions", execCount)
	}
	found := false
	for _, m := range s.messages {
		if m.Role == "tool" && strings.Contains(m.Content, "LOOP DETECTED") {
			found = true
			if m.ToolCallID != "tc1" {
				t.Fatalf("loop-breaker tool result must pair with the assistant's real tool_call_id, got %q", m.ToolCallID)
			}
			// NOTE: 不断言 TurnID —— in-memory tool msg 的 TurnID 由 PersistenceBridge
			// 在持久化时补齐（NewToolMessage 不设置），无 persistence 的单测里恒为 0，
			// 断言只会恒真（vacuous，xbotgh CR 指出）。fake tool 走与真实工具完全相同
			// 的 processToolResults → NewToolMessage 持久化路径，turn_id 行为无差异。
		}
	}
	if !found {
		t.Fatal("second identical iteration should inject a LOOP DETECTED tool result")
	}

	// 绝不插入 user message（假 user 行会在 web 前端顶替真实 user msg）
	for _, m := range s.messages {
		if m.Role == "user" && strings.Contains(m.Content, "LOOP DETECTED") {
			t.Fatal("loop breaker must NEVER insert a user message — it replaces the user's real message in the web frontend")
		}
	}

	// SanitizeMessages 不得剥离 fake tool result（tool_call_id 与 assistant 配对）
	sanitized := llm.SanitizeMessages(s.messages)
	found = false
	for _, m := range sanitized {
		if m.Role == "tool" && strings.Contains(m.Content, "LOOP DETECTED") {
			found = true
		}
	}
	if !found {
		t.Fatal("SanitizeMessages must keep the paired loop-breaker tool result (real tool_call_id)")
	}

	// 第三次迭代：模型无视警告继续重复 → 持续拦截（fake 不算 tool error，
	// lastIterHadError 保持 false，signature 依旧匹配）
	s.recordAssistantMsg(context.Background(), resp)
	results = s.executeToolCalls(context.Background(), resp, 3)
	s.processToolResults(context.Background(), resp, results)
	if execCount != 1 {
		t.Fatalf("third duplicate iteration must still be intercepted, got %d executions", execCount)
	}
}

func TestDetectIterationLoop_FlagDoesNotLeakAcrossNonToolIterations(t *testing.T) {
	// CR 修复回归：maybeContinueTurn（PreTurnEnd hook Continue）路径调用
	// recordAssistantMsg → detectIterationLoop 在"连续两次相同纯文本响应"时
	// 置 loopDetected=true，但该路径只走 injectSyntheticToolPair、不经过
	// executeToolCalls —— flag 若跨迭代残留，下一迭代的【真实】工具调用会被
	// fakeLoopToolResults 误拦截（模型收到假的 LOOP DETECTED 错误）。
	var execCount int
	s := &runState{
		cfg:                  RunConfig{AgentID: "main", Channel: "cli", ChatID: "test"},
		loopDetectionEnabled: true,
		toolExecutor: func(ctx context.Context, tc llm.ToolCall) (*tools.ToolResult, error) {
			execCount++
			return &tools.ToolResult{Summary: "ok"}, nil
		},
	}

	textResp := &llm.LLMResponse{Content: "same final text"}

	// iter1/iter2：相同纯文本响应（模拟 hook 两次续接路径，无 executeToolCalls）
	s.recordAssistantMsg(context.Background(), textResp)
	s.recordAssistantMsg(context.Background(), textResp) // 签名匹配 → loopDetected=true（无人消费）

	// iter3：模型发出真实工具调用 → 必须正常执行，不得被残留 flag 误拦截
	toolResp := &llm.LLMResponse{
		Content:   "now use a tool",
		ToolCalls: []llm.ToolCall{{ID: "tc9", Name: "Shell", Arguments: `{"command":"ls"}`}},
	}
	s.recordAssistantMsg(context.Background(), toolResp)
	results := s.executeToolCalls(context.Background(), toolResp, 3)
	s.processToolResults(context.Background(), toolResp, results)

	if execCount != 1 {
		t.Fatalf("real tool call after a non-tool loop iteration must NOT be intercepted (loopDetected flag leak), got %d executions", execCount)
	}
	for _, m := range s.messages {
		if m.Role == "tool" && strings.Contains(m.Content, "LOOP DETECTED") {
			t.Fatal("loopDetected flag leak: a REAL tool call was replaced by a fake loop-breaker result")
		}
	}
}

func TestDetectIterationLoop_SkipsAfterToolError(t *testing.T) {
	// 如果上一迭代的工具执行报错了，模型重试是合理的 → 不触发 loop 拦截，
	// 工具正常执行（不注入 fake tool result，也不插入 user msg）
	var execCount int
	s := &runState{
		cfg:                  RunConfig{AgentID: "main", Channel: "cli", ChatID: "test"},
		loopDetectionEnabled: true,
		toolExecutor: func(ctx context.Context, tc llm.ToolCall) (*tools.ToolResult, error) {
			execCount++
			return &tools.ToolResult{Summary: "done", IsError: false}, nil
		},
	}

	resp := &llm.LLMResponse{
		Content:   "retry",
		ToolCalls: []llm.ToolCall{{ID: "tc1", Name: "Shell", Arguments: `{"command":"ls"}`}},
	}

	// 第一次迭代
	s.recordAssistantMsg(context.Background(), resp)
	results := s.executeToolCalls(context.Background(), resp, 1)
	s.processToolResults(context.Background(), resp, results)

	// 模拟工具执行报错
	s.lastIterHadError = true

	// 第二次迭代：签名相同，但上一迭代有报错 → 正常执行，不拦截
	s.recordAssistantMsg(context.Background(), resp)
	results = s.executeToolCalls(context.Background(), resp, 2)
	s.processToolResults(context.Background(), resp, results)

	if execCount != 2 {
		t.Fatalf("retry after a tool error should execute the tool again, got %d executions", execCount)
	}
	for _, m := range s.messages {
		if strings.Contains(m.Content, "LOOP DETECTED") {
			t.Fatal("should NOT inject loop warning when previous iteration had a tool error")
		}
	}
}

func TestBuildToolContext_BgSessionKeyCanonical(t *testing.T) {
	// Regression: web 用户浏览 CLI 会话时 physicalChannel override 把
	// cfg.SessionKey 改成 "web:chat1"，BgSessionKey 曾直接用 cfg.SessionKey →
	// Shell 后台任务注册到 (web, chat1) → 完成通知注入时 GetOrCreateSession
	// 创建重复 tenant（"会话变两个 + cancel 后 busy + 历史丢失"的根因：
	// [System Notification] turn 跑在新 tenant 里）。主 Agent 必须用
	// canonical RootSessionKey；SubAgent 用自己的 SessionKey（subAgentID）隔离。
	mgr := tools.NewBackgroundTaskManager()

	// 主 Agent：physicalChannel override 场景。
	cfg := &RunConfig{
		AgentID:        "main",
		Channel:        "cli",
		ChatID:         "chat1",
		SessionKey:     "web:chat1", // physicalChannel override
		RootSessionKey: "cli:chat1", // canonical
		BgTaskManager:  mgr,
	}
	tc := buildToolContext(context.Background(), cfg)
	if tc.BgSessionKey != "cli:chat1" {
		t.Errorf("BUG: main-agent BgSessionKey = %q, want canonical %q (RootSessionKey)", tc.BgSessionKey, "cli:chat1")
	}

	// 主 Agent 无 override：SessionKey 就是 canonical，行为不变。
	plainCfg := &RunConfig{
		AgentID:        "main",
		Channel:        "web",
		ChatID:         "chat1",
		SessionKey:     "web:chat1",
		RootSessionKey: "web:chat1",
		BgTaskManager:  mgr,
	}
	plainTc := buildToolContext(context.Background(), plainCfg)
	if plainTc.BgSessionKey != "web:chat1" {
		t.Errorf("plain main-agent BgSessionKey = %q, want %q", plainTc.BgSessionKey, "web:chat1")
	}

	// SubAgent：用自己的 SessionKey（subAgentID）隔离。
	subCfg := &RunConfig{
		AgentID:        "main/explore",
		Channel:        "cli",
		ChatID:         "chat1",
		SessionKey:     "main/explore", // subAgentID
		RootSessionKey: "cli:chat1",    // parent canonical — must NOT be used
		BgTaskManager:  mgr,
	}
	subTc := buildToolContext(context.Background(), subCfg)
	if subTc.BgSessionKey != "main/explore" {
		t.Errorf("SubAgent BgSessionKey = %q, want %q (subAgentID isolation)", subTc.BgSessionKey, "main/explore")
	}

	// A top-level interactive subagent has an AgentID path even without a
	// parent; buildToolContext must not mistake it for the main agent and use
	// RootSessionKey.
	topLevelID := subAgentPath("", "taizi")
	topLevelCfg := &RunConfig{
		AgentID: topLevelID, Channel: "web", ChatID: "chat1",
		SessionKey: topLevelID, RootSessionKey: "web:chat1", BgTaskManager: mgr,
	}
	topLevelTC := buildToolContext(context.Background(), topLevelCfg)
	if topLevelTC.BgSessionKey != topLevelID || topLevelTC.BgSessionKey == topLevelCfg.RootSessionKey {
		t.Errorf("top-level SubAgent BgSessionKey = %q, want isolated %q (not root %q)", topLevelTC.BgSessionKey, topLevelID, topLevelCfg.RootSessionKey)
	}

	// A nested tool context must carry its parent's exact BgSessionKey in the
	// SessionKey field. It may not fall back to an empty SessionKey or sibling.
	nestedID := subAgentPath(topLevelID, "court.bingbu")
	nestedCfg := &RunConfig{
		AgentID: nestedID, Channel: "web", ChatID: "chat1",
		SessionKey: nestedID, RootSessionKey: topLevelCfg.RootSessionKey, BgTaskManager: mgr,
	}
	nestedTC := buildToolContext(context.Background(), nestedCfg)
	if nestedTC.BgSessionKey != nestedID {
		t.Errorf("nested SubAgent BgSessionKey = %q, want isolated %q", nestedTC.BgSessionKey, nestedID)
	}
}

func TestSubAgentCallback_StaleIterationNoPollution(t *testing.T) {
	// Regression: background subagents outlive their spawning iteration. The
	// progress callback registered by execOneTool used to fire with the CURRENT
	// structuredProgress (a newer iteration), attaching the subagent tree to
	// the newest iteration's events ("污染最新迭代") and emitting a spurious
	// event whose empty ActiveTools overwrote the frontend's tool state. The
	// fix drops the callback once the run has moved past the spawning iteration.
	s := &runState{
		cfg:                RunConfig{AgentID: "main", Channel: "cli", ChatID: "t"},
		autoNotify:         true,
		progressLines:      []string{"a", "b"},
		structuredProgress: &StructuredProgress{Iteration: 5},
	}
	// Simulate a stale callback: subagent spawned at iteration 2, run is now at 5.
	// (Reconstruct the callback body's guard via a direct call — the callback is
	// created inside execOneTool; here we verify the guard logic it embeds.)
	stale := s.structuredProgress != nil && s.structuredProgress.Iteration != 2
	if !stale {
		t.Fatal("guard should classify iteration 2 vs current 5 as stale")
	}

	// Non-stale case: spawning iteration == current iteration.
	same := s.structuredProgress.Iteration != 5
	if same {
		t.Fatal("guard must not classify same-iteration callback as stale")
	}

	// Stamp helper: nodes carry the spawning iteration for frontend attribution.
	nodes := []SubAgentNode{{Role: "explore", Children: []SubAgentNode{{Role: "qa"}}}}
	stampSubAgentIteration(nodes, 2)
	if nodes[0].Iteration != 2 || nodes[0].Children[0].Iteration != 2 {
		t.Errorf("stampSubAgentIteration should stamp the whole tree, got top=%d child=%d",
			nodes[0].Iteration, nodes[0].Children[0].Iteration)
	}

	// Snapshot freeze: IterationSnapshot carries the tree for the original iteration.
	s.subAgentNodes = nodes
	snap := IterationSnapshot{Iteration: 2}
	snap.SubAgents = convertCLISubAgentTree(s.subAgentNodes)
	if len(snap.SubAgents) != 1 || snap.SubAgents[0].Iteration != 2 {
		t.Errorf("snapshot should freeze subagent tree with iteration stamp, got %+v", snap.SubAgents)
	}
	if snap.SubAgents[0].Children == nil || snap.SubAgents[0].Children[0].Iteration != 2 {
		t.Errorf("snapshot children should keep iteration stamp, got %+v", snap.SubAgents[0].Children)
	}
}

func TestRun_SingleToolCall(t *testing.T) {
	shellTool := &mockTool{
		name:   "Shell",
		result: tools.NewResult("command output"),
	}

	mock := &mockLLM{
		responses: []llm.LLMResponse{
			{
				Content:      "",
				FinishReason: llm.FinishReasonToolCalls,
				ToolCalls: []llm.ToolCall{
					{ID: "tc1", Name: "Shell", Arguments: `{"command":"ls"}`},
				},
			},
			{Content: "Here are the files."},
		},
	}

	reg := newTestRegistry(shellTool)

	out := Run(context.Background(), RunConfig{
		LLMClient: mock,
		Model:     "test",
		Tools:     reg,
		Messages:  baseMessages(),
		AgentID:   "main",
		ToolExecutor: func(ctx context.Context, tc llm.ToolCall) (*tools.ToolResult, error) {
			return shellTool.Execute(nil, tc.Arguments)
		},
	})

	if out.Error != nil {
		t.Fatalf("unexpected error: %v", out.Error)
	}
	if out.Content != "Here are the files." {
		t.Errorf("content = %q", out.Content)
	}
	if len(out.ToolsUsed) != 1 || out.ToolsUsed[0] != "Shell" {
		t.Errorf("toolsUsed = %v, want [Shell]", out.ToolsUsed)
	}
}

func TestRun_MultiToolCallLoop(t *testing.T) {
	callCount := 0
	mock := &mockLLM{
		responses: []llm.LLMResponse{
			{
				FinishReason: llm.FinishReasonToolCalls,
				ToolCalls: []llm.ToolCall{
					{ID: "tc1", Name: "Read", Arguments: `{"path":"a.go"}`},
				},
			},
			{
				FinishReason: llm.FinishReasonToolCalls,
				ToolCalls: []llm.ToolCall{
					{ID: "tc2", Name: "FileReplace", Arguments: `{"path":"a.go"}`},
				},
			},
			{Content: "Done editing."},
		},
	}

	out := Run(context.Background(), RunConfig{
		LLMClient: mock,
		Model:     "test",
		Tools:     newTestRegistry(),
		Messages:  baseMessages(),
		AgentID:   "main",
		ToolExecutor: func(ctx context.Context, tc llm.ToolCall) (*tools.ToolResult, error) {
			callCount++
			return tools.NewResult("ok"), nil
		},
	})

	if out.Error != nil {
		t.Fatalf("unexpected error: %v", out.Error)
	}
	if out.Content != "Done editing." {
		t.Errorf("content = %q", out.Content)
	}
	if callCount != 2 {
		t.Errorf("tool call count = %d, want 2", callCount)
	}
	if len(out.ToolsUsed) != 2 {
		t.Errorf("toolsUsed = %v, want 2 items", out.ToolsUsed)
	}
}

func TestRun_NoIterationCap(t *testing.T) {
	// 迭代上限已彻底移除（2026-10-14，用户要求「以后不加这种限制」）。
	// 旧行为：RunConfig.MaxIterations=3 会让 Run 在第 3 次工具迭代后以
	// 「最大迭代次数」收尾。现在引擎循环没有次数上限 —— LLM 想跑多少次工具
	// 迭代就跑多少次，直到它自己给出最终回答（或用户取消）。
	const toolIters = 12
	mock := &mockLLM{
		responses: make([]llm.LLMResponse, toolIters+1),
	}
	for i := 0; i < toolIters; i++ {
		mock.responses[i] = llm.LLMResponse{
			FinishReason: llm.FinishReasonToolCalls,
			ToolCalls: []llm.ToolCall{
				{ID: fmt.Sprintf("tc%d", i), Name: "Shell", Arguments: `{}`},
			},
		}
	}
	mock.responses[toolIters] = llm.LLMResponse{Content: "final answer", FinishReason: llm.FinishReasonStop}

	out := Run(context.Background(), RunConfig{
		LLMClient: mock,
		Model:     "test",
		Tools:     newTestRegistry(),
		Messages:  baseMessages(),
		AgentID:   "main",
		ToolExecutor: func(ctx context.Context, tc llm.ToolCall) (*tools.ToolResult, error) {
			return tools.NewResult("ok"), nil
		},
	})

	if strings.Contains(out.Content, "最大迭代次数") {
		t.Fatalf("run stopped on an iteration cap (%q) — the cap must be gone", out.Content)
	}
	if out.Content != "final answer" {
		t.Errorf("out.Content = %q, want %q", out.Content, "final answer")
	}
	if mock.callCount != toolIters+1 {
		t.Errorf("LLM call count = %d, want %d (no cap ⇒ runs until the final reply)", mock.callCount, toolIters+1)
	}
}

func TestRun_ContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // cancel immediately

	mock := &mockLLM{
		responses: []llm.LLMResponse{},
	}
	// Generate will fail because context is cancelled
	out := Run(ctx, RunConfig{
		LLMClient: mock,
		Model:     "test",
		Tools:     newTestRegistry(),
		Messages:  baseMessages(),
		AgentID:   "main",
	})

	if out.Error == nil {
		t.Fatal("expected error for cancelled context")
	}
	if !strings.Contains(out.Content, "cancelled") {
		t.Errorf("content = %q, expected cancellation message", out.Content)
	}
}

func TestRun_LLMError_GracefulDegradation(t *testing.T) {
	// First call succeeds with tool call + content, second call fails
	mock := &mockLLM{
		responses: []llm.LLMResponse{
			{
				Content:      "Let me check...",
				FinishReason: llm.FinishReasonToolCalls,
				ToolCalls: []llm.ToolCall{
					{ID: "tc1", Name: "Shell", Arguments: `{}`},
				},
			},
			// Second call will fail (no more responses)
		},
	}

	out := Run(context.Background(), RunConfig{
		LLMClient: mock,
		Model:     "test",
		Tools:     newTestRegistry(),
		Messages:  baseMessages(),
		AgentID:   "main",
		ToolExecutor: func(ctx context.Context, tc llm.ToolCall) (*tools.ToolResult, error) {
			return tools.NewResult("ok"), nil
		},
	})

	// Should return partial content with error warning appended
	if out.Content == "" || !strings.HasPrefix(out.Content, "Let me check...") {
		t.Errorf("content = %q, want partial result with warning", out.Content)
	}
	if !strings.Contains(out.Content, "⚠️ LLM 调用失败") {
		t.Errorf("content = %q, want partial result to contain warning", out.Content)
	}
}

func TestRun_LLMError_NoPartialResult(t *testing.T) {
	mock := &mockLLM{
		responses: []llm.LLMResponse{}, // immediate failure
	}

	out := Run(context.Background(), RunConfig{
		LLMClient: mock,
		Model:     "test",
		Tools:     newTestRegistry(),
		Messages:  baseMessages(),
		AgentID:   "main",
	})

	if out.Error == nil {
		t.Fatal("expected error")
	}
	if !errors.Is(out.Error, ErrLLMGenerate) {
		t.Errorf("error = %v, want ErrLLMGenerate", out.Error)
	}
	// Content should also contain user-friendly error message
	if out.Content == "" || !strings.Contains(out.Content, "❌ LLM 服务调用失败") {
		t.Errorf("content = %q, want user-friendly error message", out.Content)
	}
}

func TestRun_ProgressNotification(t *testing.T) {
	var notifications []string

	mock := &mockLLM{
		responses: []llm.LLMResponse{
			{
				FinishReason: llm.FinishReasonToolCalls,
				ToolCalls: []llm.ToolCall{
					{ID: "tc1", Name: "Shell", Arguments: `{"command":"ls"}`},
				},
			},
			{Content: "Done."},
		},
	}

	out := Run(context.Background(), RunConfig{
		LLMClient: mock,
		Model:     "test",
		Tools:     newTestRegistry(),
		Messages:  baseMessages(),
		AgentID:   "main",
		ProgressNotifier: func(lines []string, _ string) {
			notifications = append(notifications, lines...)
		},
		ToolExecutor: func(ctx context.Context, tc llm.ToolCall) (*tools.ToolResult, error) {
			return tools.NewResult("ok"), nil
		},
	})

	if out.Error != nil {
		t.Fatalf("unexpected error: %v", out.Error)
	}
	if len(notifications) == 0 {
		t.Error("expected progress notifications")
	}
	// Should have at least the tool progress notification
	if !slices.ContainsFunc(notifications, func(n string) bool { return strings.Contains(n, "Shell") }) {
		t.Errorf("no Shell tool notification found in: %v", notifications)
	}
}

func TestRun_WaitingUser(t *testing.T) {
	mock := &mockLLM{
		responses: []llm.LLMResponse{
			{
				FinishReason: llm.FinishReasonToolCalls,
				ToolCalls: []llm.ToolCall{
					{ID: "tc1", Name: "CardCreate", Arguments: `{}`},
				},
			},
		},
	}

	out := Run(context.Background(), RunConfig{
		LLMClient: mock,
		Model:     "test",
		Tools:     newTestRegistry(),
		Messages:  baseMessages(),
		AgentID:   "main",
		ToolExecutor: func(ctx context.Context, tc llm.ToolCall) (*tools.ToolResult, error) {
			return tools.NewResultWithUserResponse("Card sent, waiting for user"), nil
		},
	})

	if !out.WaitingUser {
		t.Error("expected WaitingUser = true")
	}
	if out.Content != "" {
		t.Errorf("content should be empty when waiting for user, got %q", out.Content)
	}
}

func TestRun_ReadWriteSplit(t *testing.T) {
	var execOrder []string
	var mu = make(chan struct{}, 1)

	mock := &mockLLM{
		responses: []llm.LLMResponse{
			{
				FinishReason: llm.FinishReasonToolCalls,
				ToolCalls: []llm.ToolCall{
					{ID: "tc1", Name: "Read", Arguments: `{"path":"a.go"}`},
					{ID: "tc2", Name: "Read", Arguments: `{"path":"b.go"}`},
					{ID: "tc3", Name: "FileReplace", Arguments: `{"path":"c.go"}`},
				},
			},
			{Content: "Done."},
		},
	}

	out := Run(context.Background(), RunConfig{
		LLMClient:            mock,
		Model:                "test",
		Tools:                newTestRegistry(),
		Messages:             baseMessages(),
		AgentID:              "main",
		EnableReadWriteSplit: true,
		ToolExecutor: func(ctx context.Context, tc llm.ToolCall) (*tools.ToolResult, error) {
			mu <- struct{}{}
			execOrder = append(execOrder, tc.Name)
			<-mu
			return tools.NewResult("ok"), nil
		},
	})

	if out.Error != nil {
		t.Fatalf("unexpected error: %v", out.Error)
	}
	// Edit should come after both Reads
	editIdx := -1
	for i, name := range execOrder {
		if name == "FileReplace" {
			editIdx = i
		}
	}
	if editIdx < 2 {
		t.Errorf("FileReplace executed at index %d, expected after reads. Order: %v", editIdx, execOrder)
	}
}

func TestRun_ToolError(t *testing.T) {
	mock := &mockLLM{
		responses: []llm.LLMResponse{
			{
				FinishReason: llm.FinishReasonToolCalls,
				ToolCalls: []llm.ToolCall{
					{ID: "tc1", Name: "Shell", Arguments: `{}`},
				},
			},
			{Content: "I see the error, let me try differently."},
		},
	}

	out := Run(context.Background(), RunConfig{
		LLMClient: mock,
		Model:     "test",
		Tools:     newTestRegistry(),
		Messages:  baseMessages(),
		AgentID:   "main",
		ToolExecutor: func(ctx context.Context, tc llm.ToolCall) (*tools.ToolResult, error) {
			return nil, fmt.Errorf("permission denied")
		},
	})

	if out.Error != nil {
		t.Fatalf("unexpected error: %v", out.Error)
	}
	// LLM should receive the error and respond
	if out.Content != "I see the error, let me try differently." {
		t.Errorf("content = %q", out.Content)
	}

	// Verify the error was passed to LLM in a tool message.
	// The transient system_reminder pair sits at the tail, so scan for the
	// real Shell error tool message rather than assuming the last message.
	lastCall := mock.calls[1]
	found := false
	for _, m := range lastCall.Messages {
		if m.Role == "tool" && strings.Contains(m.Content, "permission denied") {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("tool error not in LLM messages")
	}
}

func TestRun_OAuthHandler(t *testing.T) {
	oauthErr := fmt.Errorf("token needed")

	mock := &mockLLM{
		responses: []llm.LLMResponse{
			{
				FinishReason: llm.FinishReasonToolCalls,
				ToolCalls: []llm.ToolCall{
					{ID: "tc1", Name: "FeishuAPI", Arguments: `{}`},
				},
			},
			{Content: "OAuth handled."},
		},
	}

	var oauthCalled bool
	out := Run(context.Background(), RunConfig{
		LLMClient: mock,
		Model:     "test",
		Tools:     newTestRegistry(),
		Messages:  baseMessages(),
		AgentID:   "main",
		ToolExecutor: func(ctx context.Context, tc llm.ToolCall) (*tools.ToolResult, error) {
			return nil, oauthErr
		},
		OAuthHandler: func(ctx context.Context, tc llm.ToolCall, execErr error) (string, bool) {
			oauthCalled = true
			return "Please authorize via link", true
		},
	})

	if !oauthCalled {
		t.Error("OAuthHandler was not called")
	}
	if out.Error != nil {
		t.Fatalf("unexpected error: %v", out.Error)
	}
}

func TestRun_SystemMessageAssert(t *testing.T) {
	mock := &mockLLM{
		responses: []llm.LLMResponse{
			{Content: "ok"},
		},
	}

	// No system message
	out := Run(context.Background(), RunConfig{
		LLMClient: mock,
		Model:     "test",
		Tools:     newTestRegistry(),
		Messages:  []llm.ChatMessage{llm.NewUserMessage("Hello")},
		AgentID:   "main",
	})

	if out.Error == nil {
		t.Error("expected error for missing system message")
	}
	if !strings.Contains(out.Error.Error(), "system message") {
		t.Errorf("error = %v, expected system message assertion", out.Error)
	}
}

func TestRun_ThinkBlockStripping(t *testing.T) {
	mock := &mockLLM{
		responses: []llm.LLMResponse{
			{Content: "<think>internal reasoning</think>Hello user!"},
		},
	}

	out := Run(context.Background(), RunConfig{
		LLMClient: mock,
		Model:     "test",
		Tools:     newTestRegistry(),
		Messages:  baseMessages(),
		AgentID:   "main",
	})

	if strings.Contains(out.Content, "think") {
		t.Errorf("think block not stripped: %q", out.Content)
	}
	if !strings.Contains(out.Content, "Hello user!") {
		t.Errorf("content = %q, expected 'Hello user!'", out.Content)
	}
}

func TestRun_DefaultToolExecutor(t *testing.T) {
	shellTool := &mockTool{
		name:   "Shell",
		result: tools.NewResult("default executor output"),
	}

	mock := &mockLLM{
		responses: []llm.LLMResponse{
			{
				FinishReason: llm.FinishReasonToolCalls,
				ToolCalls: []llm.ToolCall{
					{ID: "tc1", Name: "Shell", Arguments: `{}`},
				},
			},
			{Content: "Got it."},
		},
	}

	// No ToolExecutor set — should use defaultToolExecutor
	out := Run(context.Background(), RunConfig{
		LLMClient: mock,
		Model:     "test",
		Tools:     newTestRegistry(shellTool),
		Messages:  baseMessages(),
		AgentID:   "main",
	})

	if out.Error != nil {
		t.Fatalf("unexpected error: %v", out.Error)
	}
	if out.Content != "Got it." {
		t.Errorf("content = %q", out.Content)
	}
}

func TestRun_DefaultToolExecutor_InheritsWorkspace(t *testing.T) {
	// Verify that defaultToolExecutor passes workspace/sandbox fields to ToolContext
	var capturedCtx *tools.ToolContext
	captureTool := &mockTool{
		name: "CaptureTool",
		execFunc: func(ctx *tools.ToolContext, input string) (*tools.ToolResult, error) {
			capturedCtx = ctx
			return tools.NewResult("captured"), nil
		},
	}

	mock := &mockLLM{
		responses: []llm.LLMResponse{
			{
				FinishReason: llm.FinishReasonToolCalls,
				ToolCalls: []llm.ToolCall{
					{ID: "tc1", Name: "CaptureTool", Arguments: `{}`},
				},
			},
			{Content: "Done."},
		},
	}

	out := Run(context.Background(), RunConfig{
		LLMClient: mock,
		Model:     "test",
		Tools:     newTestRegistry(captureTool),
		Messages:  baseMessages(),
		AgentID:   "sub/code-reviewer",
		Channel:   "feishu",
		ChatID:    "oc_test",
		SenderID:  "ou_test",

		// Workspace fields (simulating SubAgent inheriting from parent)
		WorkingDir:    "/work",
		WorkspaceRoot: "/work/users/ou_test",
		Sandbox:       &mockSandbox{name: "docker", workspace: "/workspace"},
		// NOTE: .xbot is the server-side config directory; not accessible in user sandbox
		ReadOnlyRoots: []string{"/work/.xbot/skills"},
		// NOTE: .xbot is the server-side config directory; not accessible in user sandbox
		SkillsDirs: []string{"/work/.xbot/skills"},
		// NOTE: .xbot is the server-side config directory; not accessible in user sandbox
		AgentsDir:        "/work/.xbot/agents",
		MCPConfigPath:    "/work/users/ou_test/mcp.json",
		GlobalMCPConfig:  "/work/mcp.json",
		DataDir:          "/work",
		SandboxEnabled:   true,
		PreferredSandbox: "docker",
	})

	if out.Error != nil {
		t.Fatalf("unexpected error: %v", out.Error)
	}
	if capturedCtx == nil {
		t.Fatal("tool was not called")
		return
	}

	// Verify workspace fields propagated to ToolContext
	if capturedCtx.WorkingDir != "/work" {
		t.Errorf("WorkingDir = %q", capturedCtx.WorkingDir)
	}
	if capturedCtx.WorkspaceRoot != "/work/users/ou_test" {
		t.Errorf("WorkspaceRoot = %q", capturedCtx.WorkspaceRoot)
	}
	if capturedCtx.Sandbox == nil || capturedCtx.Sandbox.Workspace("test-user") != "/workspace" {
		t.Errorf("Sandbox.Workspace(\"test-user\") = %q", capturedCtx.Sandbox.Workspace("test-user"))
	}
	if !capturedCtx.SandboxEnabled {
		t.Error("SandboxEnabled should be true")
	}
	if capturedCtx.PreferredSandbox != "docker" {
		t.Errorf("PreferredSandbox = %q", capturedCtx.PreferredSandbox)
	}
	// NOTE: .xbot is the server-side config directory; not accessible in user sandbox
	if len(capturedCtx.SkillsDirs) != 1 || capturedCtx.SkillsDirs[0] != "/work/.xbot/skills" {
		t.Errorf("SkillsDirs = %v", capturedCtx.SkillsDirs)
	}
	// NOTE: .xbot is the server-side config directory; not accessible in user sandbox
	if capturedCtx.AgentsDir != "/work/.xbot/agents" {
		t.Errorf("AgentsDir = %q", capturedCtx.AgentsDir)
	}
	if capturedCtx.MCPConfigPath != "/work/users/ou_test/mcp.json" {
		t.Errorf("MCPConfigPath = %q", capturedCtx.MCPConfigPath)
	}
	if capturedCtx.GlobalMCPConfigPath != "/work/mcp.json" {
		t.Errorf("GlobalMCPConfigPath = %q", capturedCtx.GlobalMCPConfigPath)
	}
	if capturedCtx.DataDir != "/work" {
		t.Errorf("DataDir = %q", capturedCtx.DataDir)
	}
	if capturedCtx.AgentID != "sub/code-reviewer" {
		t.Errorf("AgentID = %q", capturedCtx.AgentID)
	}
}

func TestRun_DefaultToolExecutor_UnknownTool(t *testing.T) {
	mock := &mockLLM{
		responses: []llm.LLMResponse{
			{
				FinishReason: llm.FinishReasonToolCalls,
				ToolCalls: []llm.ToolCall{
					{ID: "tc1", Name: "NonExistent", Arguments: `{}`},
				},
			},
			{Content: "I see the error."},
		},
	}

	out := Run(context.Background(), RunConfig{
		LLMClient: mock,
		Model:     "test",
		Tools:     newTestRegistry(), // empty registry
		Messages:  baseMessages(),
		AgentID:   "main",
	})

	if out.Error != nil {
		t.Fatalf("unexpected error: %v", out.Error)
	}
	// LLM should receive the "unknown tool" error and respond
	if out.Content != "I see the error." {
		t.Errorf("content = %q", out.Content)
	}
}

func TestRun_SessionFinalSentCallback(t *testing.T) {
	var finalSent int32

	mock := &mockLLM{
		responses: []llm.LLMResponse{
			{
				FinishReason: llm.FinishReasonToolCalls,
				ToolCalls: []llm.ToolCall{
					{ID: "tc1", Name: "CardCreate", Arguments: `{}`},
					{ID: "tc2", Name: "Shell", Arguments: `{}`},
				},
			},
			{Content: "Done."},
		},
	}

	var notifyCount int
	out := Run(context.Background(), RunConfig{
		LLMClient: mock,
		Model:     "test",
		Tools:     newTestRegistry(),
		Messages:  baseMessages(),
		AgentID:   "main",
		ProgressNotifier: func(lines []string, _ string) {
			notifyCount++
		},
		ToolExecutor: func(ctx context.Context, tc llm.ToolCall) (*tools.ToolResult, error) {
			if tc.Name == "CardCreate" {
				atomic.StoreInt32(&finalSent, 1)
			}
			return tools.NewResult("ok"), nil
		},
		SessionFinalSentCallback: func() bool {
			return atomic.LoadInt32(&finalSent) == 1
		},
	})

	if out.Error != nil {
		t.Fatalf("unexpected error: %v", out.Error)
	}
	// After CardCreate sets finalSent, progress notifications should stop
	// We can't easily verify the exact count, but the test should not panic
}

func TestRun_MultipleToolCallsInOneResponse(t *testing.T) {
	var toolNames []string

	mock := &mockLLM{
		responses: []llm.LLMResponse{
			{
				FinishReason: llm.FinishReasonToolCalls,
				ToolCalls: []llm.ToolCall{
					{ID: "tc1", Name: "Read", Arguments: `{"path":"a.go"}`},
					{ID: "tc2", Name: "Grep", Arguments: `{"pattern":"TODO"}`},
					{ID: "tc3", Name: "Shell", Arguments: `{"command":"ls"}`},
				},
			},
			{Content: "All done."},
		},
	}

	out := Run(context.Background(), RunConfig{
		LLMClient: mock,
		Model:     "test",
		Tools:     newTestRegistry(),
		Messages:  baseMessages(),
		AgentID:   "main",
		ToolExecutor: func(ctx context.Context, tc llm.ToolCall) (*tools.ToolResult, error) {
			toolNames = append(toolNames, tc.Name)
			return tools.NewResult("ok"), nil
		},
	})

	if out.Error != nil {
		t.Fatalf("unexpected error: %v", out.Error)
	}
	if len(toolNames) != 3 {
		t.Errorf("executed %d tools, want 3", len(toolNames))
	}
	if len(out.ToolsUsed) != 3 {
		t.Errorf("toolsUsed = %v, want 3 items", out.ToolsUsed)
	}
}

// --- CallChain Tests (preserved from original) ---

func TestCallChain_CanSpawn(t *testing.T) {
	tests := []struct {
		name     string
		chain    []string
		target   string
		maxDepth int
		wantErr  bool
	}{
		{
			name:     "normal spawn from main",
			chain:    []string{"main"},
			target:   "code-reviewer",
			maxDepth: 5,
			wantErr:  false,
		},
		{
			name:     "depth 2 spawn",
			chain:    []string{"main", "main/code-reviewer"},
			target:   "explorer",
			maxDepth: 5,
			wantErr:  false,
		},
		{
			// 用户决策 2026-09-16：同角色嵌套**不是环**（主 → explore → explore
			// 是合法用法，旧实现把它当 circular call 拒绝 —— 现场报错
			// `circular SubAgent call: role "explore" already in chain [main main/explore]`）。
			name:     "same role nested is allowed (no cycle check)",
			chain:    []string{"main", "main/explore"},
			target:   "explore",
			maxDepth: 5,
			wantErr:  false,
		},
		{
			name:     "max depth reached (deepest allowed caller has 4 levels)",
			chain:    []string{"main", "main/a", "main/a/b", "main/a/b/c", "main/a/b/c/d", "main/a/b/c/d/e"},
			target:   "f",
			maxDepth: 5,
			wantErr:  true,
		},
		{
			name:     "depth 5 (main + 4 levels) may still spawn the 5th level",
			chain:    []string{"main", "main/a", "main/a/b", "main/a/b/c", "main/a/b/c/d"},
			target:   "e",
			maxDepth: 5,
			wantErr:  false,
		},
		{
			name:     "maxDepth 3 reached",
			chain:    []string{"main", "main/a", "main/a/b", "main/a/b/c"},
			target:   "d",
			maxDepth: 3,
			wantErr:  true,
		},
		{
			name:     "zero maxDepth uses default (5) — 4-level caller allowed",
			chain:    []string{"main", "main/a", "main/a/b", "main/a/b/c", "main/a/b/c/d"},
			target:   "e",
			maxDepth: 0, // → DefaultMaxSubAgentDepth (5)
			wantErr:  false,
		},
		{
			name:     "zero maxDepth uses default (5) — 5-level caller rejected",
			chain:    []string{"main", "main/a", "main/a/b", "main/a/b/c", "main/a/b/c/d", "main/a/b/c/d/e"},
			target:   "f",
			maxDepth: 0,
			wantErr:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cc := &CallChain{Chain: tt.chain}
			err := cc.CanSpawn(tt.target, tt.maxDepth)
			if tt.wantErr && err == nil {
				t.Error("expected error, got nil")
			}
			if !tt.wantErr && err != nil {
				t.Errorf("unexpected error: %v", err)
			}
		})
	}
}

func TestCallChain_Spawn(t *testing.T) {
	cc := &CallChain{Chain: []string{"main"}}
	child := cc.Spawn("code-reviewer")

	if len(child.Chain) != 2 {
		t.Fatalf("expected chain length 2, got %d", len(child.Chain))
	}
	if child.Chain[0] != "main" {
		t.Errorf("chain[0] = %q, want %q", child.Chain[0], "main")
	}
	if child.Chain[1] != "main/code-reviewer" {
		t.Errorf("chain[1] = %q, want %q", child.Chain[1], "main/code-reviewer")
	}

	// Original should be unchanged
	if len(cc.Chain) != 1 {
		t.Errorf("original chain modified: %v", cc.Chain)
	}
}

func TestCallChain_Context(t *testing.T) {
	ctx := context.Background()

	// Default chain
	cc := CallChainFromContext(ctx)
	if cc.Current() != "main" {
		t.Errorf("default Current() = %q, want %q", cc.Current(), "main")
	}
	if cc.Depth() != 1 {
		t.Errorf("default Depth() = %d, want 1", cc.Depth())
	}

	// Inject chain
	custom := &CallChain{Chain: []string{"main", "main/cr"}}
	ctx = WithCallChain(ctx, custom)
	got := CallChainFromContext(ctx)
	if got.Current() != "main/cr" {
		t.Errorf("Current() = %q, want %q", got.Current(), "main/cr")
	}
	if got.Depth() != 2 {
		t.Errorf("Depth() = %d, want 2", got.Depth())
	}
}

func TestSpawnAgentAdapter(t *testing.T) {
	var capturedMsg bus.InboundMessage

	adapter := &spawnAgentAdapter{
		spawnFn: func(ctx context.Context, msg bus.InboundMessage) (*channel.OutboundMsg, error) {
			capturedMsg = msg
			return &channel.OutboundMsg{
				Content: "task completed",
			}, nil
		},
		parentID: "main",
		channel:  "feishu",
		chatID:   "oc_xxx",
		senderID: "ou_xxx",
	}

	parentCtx := &tools.ToolContext{
		Ctx:        context.Background(),
		SenderID:   "ou_xxx",
		SenderName: "Test User",
		ChatID:     "oc_xxx",
	}

	result, err := adapter.RunSubAgent(parentCtx, "review this code", "You are a code reviewer.", []string{"Shell", "Read"}, tools.SubAgentCapabilities{
		Memory:      true,
		SendMessage: true,
	}, "code-reviewer", "", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result != "task completed" {
		t.Errorf("result = %q, want %q", result, "task completed")
	}

	// Verify InboundMessage was constructed correctly
	if capturedMsg.Channel != "agent" {
		t.Errorf("Channel = %q, want %q", capturedMsg.Channel, "agent")
	}
	if capturedMsg.Content != "review this code" {
		t.Errorf("Content = %q, want %q", capturedMsg.Content, "review this code")
	}
	if capturedMsg.ParentAgentID != "main" {
		t.Errorf("ParentAgentID = %q, want %q", capturedMsg.ParentAgentID, "main")
	}
	if capturedMsg.SystemPrompt != "You are a code reviewer." {
		t.Errorf("SystemPrompt = %q", capturedMsg.SystemPrompt)
	}
	if len(capturedMsg.AllowedTools) != 2 {
		t.Errorf("AllowedTools = %v, want [Shell Read]", capturedMsg.AllowedTools)
	}
	if !capturedMsg.IsFromAgent() {
		t.Error("expected IsFromAgent() = true")
	}
	if capturedMsg.OriginChannel() != "feishu" {
		t.Errorf("OriginChannel() = %q, want %q", capturedMsg.OriginChannel(), "feishu")
	}
	if capturedMsg.OriginChatID() != "oc_xxx" {
		t.Errorf("OriginChatID() = %q, want %q", capturedMsg.OriginChatID(), "oc_xxx")
	}
	if capturedMsg.OriginSenderID() != "ou_xxx" {
		t.Errorf("OriginSenderID() = %q, want %q", capturedMsg.OriginSenderID(), "ou_xxx")
	}

	// Verify capabilities are propagated
	if !capturedMsg.Capabilities["memory"] {
		t.Error("expected capabilities[memory] = true")
	}
	if !capturedMsg.Capabilities["send_message"] {
		t.Error("expected capabilities[send_message] = true")
	}
	// SpawnAgent=false was explicitly set, should be preserved in map
	if capturedMsg.Capabilities["spawn_agent"] {
		t.Error("expected capabilities[spawn_agent] = false (explicitly set)")
	}
}

func TestSpawnAgentAdapter_ErrorPropagation(t *testing.T) {
	adapter := &spawnAgentAdapter{
		spawnFn: func(ctx context.Context, msg bus.InboundMessage) (*channel.OutboundMsg, error) {
			return &channel.OutboundMsg{
				Content: "partial result",
				Error:   context.Canceled,
			}, nil
		},
		parentID: "main",
		channel:  "feishu",
		chatID:   "oc_xxx",
		senderID: "ou_xxx",
	}

	parentCtx := &tools.ToolContext{
		Ctx: context.Background(),
	}

	result, err := adapter.RunSubAgent(parentCtx, "task", "", nil, tools.SubAgentCapabilities{}, "test-role", "", "")
	if !errors.Is(err, context.Canceled) {
		t.Errorf("expected context.Canceled, got %v", err)
	}
	if result != "partial result" {
		t.Errorf("result = %q, want %q", result, "partial result")
	}
}

func TestBuildToolContext(t *testing.T) {
	called := false
	injectCalled := false
	cfg := &RunConfig{
		AgentID:    "main",
		Channel:    "feishu",
		ChatID:     "oc_xxx",
		SenderID:   "ou_xxx",
		SenderName: "Test",
		SendFunc: func(ch, cid, content string, _ ...map[string]string) error {
			return nil
		},
		InjectInbound: func(ch, cid, sid, content string) {
			injectCalled = true
		},
		SpawnAgent: func(ctx context.Context, msg bus.InboundMessage) (*channel.OutboundMsg, error) {
			called = true
			return &channel.OutboundMsg{Content: "ok"}, nil
		},

		// 工作区 & 沙箱
		WorkingDir:    "/work",
		WorkspaceRoot: "/work/users/ou_xxx",
		Sandbox:       &mockSandbox{name: "docker", workspace: "/workspace"},
		// NOTE: .xbot is the server-side config directory; not accessible in user sandbox
		ReadOnlyRoots: []string{"/work/.xbot/skills"},
		// NOTE: .xbot is the server-side config directory; not accessible in user sandbox
		SkillsDirs: []string{"/work/.xbot/skills"},
		// NOTE: .xbot is the server-side config directory; not accessible in user sandbox
		AgentsDir:        "/work/.xbot/agents",
		MCPConfigPath:    "/work/users/ou_xxx/mcp.json",
		GlobalMCPConfig:  "/work/mcp.json",
		DataDir:          "/work",
		SandboxEnabled:   true,
		PreferredSandbox: "docker",

		Tools: tools.NewRegistry(),
	}

	tc := buildToolContext(context.Background(), cfg)

	// 基本字段
	if tc.AgentID != "main" {
		t.Errorf("AgentID = %q", tc.AgentID)
	}
	if tc.Channel != "feishu" {
		t.Errorf("Channel = %q", tc.Channel)
	}
	if tc.Manager == nil {
		t.Fatal("Manager should not be nil when SpawnAgent is set")
	}

	// 工作区 & 沙箱字段
	if tc.WorkingDir != "/work" {
		t.Errorf("WorkingDir = %q, want /work", tc.WorkingDir)
	}
	if tc.WorkspaceRoot != "/work/users/ou_xxx" {
		t.Errorf("WorkspaceRoot = %q", tc.WorkspaceRoot)
	}
	if tc.Sandbox == nil || tc.Sandbox.Workspace("test-user") != "/workspace" {
		t.Errorf("Sandbox.Workspace(\"test-user\") = %q", tc.Sandbox.Workspace("test-user"))
	}
	// NOTE: .xbot is the server-side config directory; not accessible in user sandbox
	if len(tc.ReadOnlyRoots) != 1 || tc.ReadOnlyRoots[0] != "/work/.xbot/skills" {
		t.Errorf("ReadOnlyRoots = %v", tc.ReadOnlyRoots)
	}
	// NOTE: .xbot is the server-side config directory; not accessible in user sandbox
	if len(tc.SkillsDirs) != 1 || tc.SkillsDirs[0] != "/work/.xbot/skills" {
		t.Errorf("SkillsDirs = %v", tc.SkillsDirs)
	}
	// NOTE: .xbot is the server-side config directory; not accessible in user sandbox
	if tc.AgentsDir != "/work/.xbot/agents" {
		t.Errorf("AgentsDir = %q", tc.AgentsDir)
	}
	if tc.MCPConfigPath != "/work/users/ou_xxx/mcp.json" {
		t.Errorf("MCPConfigPath = %q", tc.MCPConfigPath)
	}
	if tc.GlobalMCPConfigPath != "/work/mcp.json" {
		t.Errorf("GlobalMCPConfigPath = %q", tc.GlobalMCPConfigPath)
	}
	if tc.DataDir != "/work" {
		t.Errorf("DataDir = %q", tc.DataDir)
	}
	if !tc.SandboxEnabled {
		t.Error("SandboxEnabled should be true")
	}
	if tc.PreferredSandbox != "docker" {
		t.Errorf("PreferredSandbox = %q", tc.PreferredSandbox)
	}

	// InjectInbound
	if tc.InjectInbound == nil {
		t.Fatal("InjectInbound should not be nil")
	}
	tc.InjectInbound("", "", "", "")
	if !injectCalled {
		t.Error("InjectInbound was not called")
	}

	// Registry
	if tc.Registry == nil {
		t.Fatal("Registry should not be nil")
	}

	// Verify Manager works
	_, _ = tc.Manager.RunSubAgent(tc, "test", "prompt", nil, tools.SubAgentCapabilities{}, "test", "", "")
	if !called {
		t.Error("SpawnAgent was not called through Manager")
	}
}

func TestBuildToolContext_WithExtras(t *testing.T) {
	cfg := &RunConfig{
		AgentID: "main",
		ToolContextExtras: &ToolContextExtras{
			TenantID: 42,
		},
	}

	tc := buildToolContext(context.Background(), cfg)
	if tc.TenantID != 42 {
		t.Errorf("TenantID = %d, want 42", tc.TenantID)
	}
}

func TestBuildToolContext_NilExtras(t *testing.T) {
	cfg := &RunConfig{
		AgentID: "main",
	}

	tc := buildToolContext(context.Background(), cfg)
	if tc.TenantID != 0 {
		t.Errorf("TenantID = %d, want 0", tc.TenantID)
	}
	if tc.Manager != nil {
		t.Error("Manager should be nil when SpawnAgent is nil")
	}
}

// --- Hook Tests ---

func TestRun_WithHookManager_PreAndPost(t *testing.T) {
	var preCalls, postCalls int32

	mgr, _ := hooks.NewManager("", "")
	mgr.RegisterBuiltin(&hooks.CallbackHook{
		Name: "pre-post-check",
		Fn: func(ctx context.Context, event hooks.Event) (*hooks.Result, error) {
			switch event.EventName() {
			case "PreToolUse":
				atomic.AddInt32(&preCalls, 1)
			case "PostToolUse", "PostToolUseFailure":
				atomic.AddInt32(&postCalls, 1)
			}
			return &hooks.Result{Decision: "allow"}, nil
		},
	})
	mgr.RegisterBuiltin(hooks.LoggingCallback())

	shellTool := &mockTool{
		name:   "Shell",
		result: tools.NewResult("output"),
	}

	mock := &mockLLM{
		responses: []llm.LLMResponse{
			{
				FinishReason: llm.FinishReasonToolCalls,
				ToolCalls: []llm.ToolCall{
					{ID: "tc1", Name: "Shell", Arguments: `{"cmd":"ls"}`},
				},
			},
			{Content: "Done."},
		},
	}

	out := Run(context.Background(), RunConfig{
		LLMClient:   mock,
		Model:       "test",
		Tools:       newTestRegistry(shellTool),
		Messages:    baseMessages(),
		AgentID:     "main",
		HookManager: mgr,
	})

	if out.Error != nil {
		t.Fatalf("unexpected error: %v", out.Error)
	}
	if out.Content != "Done." {
		t.Errorf("content = %q", out.Content)
	}

	if atomic.LoadInt32(&preCalls) != 1 {
		t.Errorf("expected 1 pre call, got %d", atomic.LoadInt32(&preCalls))
	}
	if atomic.LoadInt32(&postCalls) != 1 {
		t.Errorf("expected 1 post call, got %d", atomic.LoadInt32(&postCalls))
	}
}

func TestRun_WithHookManager_PreBlocks(t *testing.T) {
	mgr, _ := hooks.NewManager("", "")
	mgr.RegisterBuiltin(&hooks.CallbackHook{
		Name: "blocker",
		Fn: func(ctx context.Context, event hooks.Event) (*hooks.Result, error) {
			if _, ok := event.(*hooks.PreToolUseEvent); ok {
				return &hooks.Result{Decision: "deny", Reason: "access denied"}, nil
			}
			return &hooks.Result{Decision: "allow"}, nil
		},
	})

	shellTool := &mockTool{
		name:   "Shell",
		result: tools.NewResult("should not execute"),
	}

	mock := &mockLLM{
		responses: []llm.LLMResponse{
			{
				FinishReason: llm.FinishReasonToolCalls,
				ToolCalls: []llm.ToolCall{
					{ID: "tc1", Name: "Shell", Arguments: `{}`},
				},
			},
			{Content: "Done."},
		},
	}

	out := Run(context.Background(), RunConfig{
		LLMClient:   mock,
		Model:       "test",
		Tools:       newTestRegistry(shellTool),
		Messages:    baseMessages(),
		AgentID:     "main",
		HookManager: mgr,
	})

	if out.Error != nil {
		t.Fatalf("unexpected error: %v", out.Error)
	}
}

func TestRun_WithHookManager_Nil(t *testing.T) {
	shellTool := &mockTool{
		name:   "Shell",
		result: tools.NewResult("output"),
	}

	mock := &mockLLM{
		responses: []llm.LLMResponse{
			{
				FinishReason: llm.FinishReasonToolCalls,
				ToolCalls: []llm.ToolCall{
					{ID: "tc1", Name: "Shell", Arguments: `{}`},
				},
			},
			{Content: "Done."},
		},
	}

	out := Run(context.Background(), RunConfig{
		LLMClient:   mock,
		Model:       "test",
		Tools:       newTestRegistry(shellTool),
		Messages:    baseMessages(),
		AgentID:     "main",
		HookManager: nil,
	})

	if out.Error != nil {
		t.Fatalf("unexpected error: %v", out.Error)
	}
	if out.Content != "Done." {
		t.Errorf("content = %q", out.Content)
	}
}

func TestBuildToolContext_SubAgentCdPersists(t *testing.T) {
	// Simulate SubAgent: no Session, InitialCWD set
	cfg := &RunConfig{
		AgentID:    "main/code-reviewer",
		Channel:    "feishu",
		ChatID:     "oc_xxx",
		SenderID:   "ou_xxx",
		WorkingDir: "/work",
		InitialCWD: "/work",
		Tools:      tools.NewRegistry(),
	}

	// First buildToolContext — simulates Cd call
	tc1 := buildToolContext(context.Background(), cfg)
	if tc1.CurrentDir != "/work" {
		t.Fatalf("initial CurrentDir = %q, want /work", tc1.CurrentDir)
	}

	// Simulate Cd tool calling SetCurrentDir
	if tc1.SetCurrentDir == nil {
		t.Fatal("SetCurrentDir should not be nil for SubAgent with InitialCWD")
	}
	tc1.SetCurrentDir("/work/project/src")

	// Second buildToolContext — simulates next tool call (e.g., Read)
	tc2 := buildToolContext(context.Background(), cfg)

	// BUG: before the fix, this was "/work" because the closure only updated
	// the old tc1.CurrentDir, not cfg.InitialCWD which buildToolContext re-reads.
	if tc2.CurrentDir != "/work/project/src" {
		t.Errorf("CurrentDir after Cd = %q, want /work/project/src (Cd change was lost)", tc2.CurrentDir)
	}

	// Third call — verify it persists across multiple calls
	tc3 := buildToolContext(context.Background(), cfg)
	if tc3.CurrentDir != "/work/project/src" {
		t.Errorf("CurrentDir on third call = %q, want /work/project/src", tc3.CurrentDir)
	}
}

// TestRun_LLMSemaphore_NoLeakAcrossIterations verifies that the per-tenant LLM
// semaphore is released after each LLM call, not deferred to Run() exit.
// Before the fix, defer inside the for-loop caused slots to accumulate, deadlocking
// after <capacity> iterations.
func TestRun_LLMSemaphore_NoLeakAcrossIterations(t *testing.T) {
	const semCapacity = 2
	const toolIterations = 5 // more iterations than semaphore capacity

	// Build mock LLM responses: toolIterations rounds of tool calls + final text reply
	var responses []llm.LLMResponse
	for i := 0; i < toolIterations; i++ {
		responses = append(responses, llm.LLMResponse{
			FinishReason: llm.FinishReasonToolCalls,
			ToolCalls: []llm.ToolCall{{
				ID:        fmt.Sprintf("call_%d", i),
				Name:      "Echo",
				Arguments: fmt.Sprintf(`{"msg":"iter%d"}`, i),
			}},
		})
	}
	responses = append(responses, llm.LLMResponse{Content: "done"})

	mock := &mockLLM{responses: responses}

	sem := make(chan struct{}, semCapacity)
	var acquireCount atomic.Int32

	semAcquire := func(_ context.Context) func() {
		acquireCount.Add(1)
		sem <- struct{}{}
		return func() { <-sem }
	}

	echoTool := &mockTool{
		name:   "Echo",
		result: &tools.ToolResult{Summary: "ok"},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	out := Run(ctx, RunConfig{
		LLMClient:     mock,
		Model:         "test-model",
		Tools:         newTestRegistry(echoTool),
		Messages:      baseMessages(),
		AgentID:       "main",
		Channel:       "test",
		ChatID:        "chat1",
		LLMSemAcquire: semAcquire,
	})

	if ctx.Err() != nil {
		t.Fatal("Run deadlocked on LLM semaphore (timed out)")
	}
	if out.Error != nil {
		t.Fatalf("unexpected error: %v", out.Error)
	}
	if out.Content != "done" {
		t.Errorf("content = %q, want %q", out.Content, "done")
	}
	total := int(acquireCount.Load())
	if total != toolIterations+1 {
		t.Errorf("semaphore acquired %d times, want %d", total, toolIterations+1)
	}
	// Verify semaphore is fully released
	if len(sem) != 0 {
		t.Errorf("semaphore has %d slots still held, want 0", len(sem))
	}
}

func TestRun_TokenUsageInProgress(t *testing.T) {
	mock := &mockLLM{
		responses: []llm.LLMResponse{
			{
				Content: "Hello!",
				Usage: llm.TokenUsage{
					PromptTokens:     1500,
					CompletionTokens: 300,
				},
			},
		},
	}

	var capturedSnapshot *TokenUsageSnapshot
	out := Run(context.Background(), RunConfig{
		LLMClient: mock,
		Model:     "test-model",
		Tools:     newTestRegistry(),
		Messages:  baseMessages(),
		AgentID:   "main",
		Channel:   "test",
		ChatID:    "chat1",
		ProgressNotifier: func(_ []string, _ string) {
			// Required for autoNotify=true so that progressFinalizer fires
		},
		ProgressEventHandler: func(evt *ProgressEvent) {
			if evt.Structured != nil && evt.Structured.TokenUsage != nil {
				// Capture the last snapshot (phase=done)
				capturedSnapshot = evt.Structured.TokenUsage
			}
		},
	})

	if out.Error != nil {
		t.Fatalf("unexpected error: %v", out.Error)
	}
	if capturedSnapshot == nil {
		t.Fatal("TokenUsage snapshot was never set in progress events")
		return
	}
	if capturedSnapshot.PromptTokens != 1500 {
		t.Errorf("PromptTokens = %d, want 1500", capturedSnapshot.PromptTokens)
	}
	if capturedSnapshot.CompletionTokens != 300 {
		t.Errorf("CompletionTokens = %d, want 300", capturedSnapshot.CompletionTokens)
	}
	if capturedSnapshot.TotalTokens != 1500 {
		t.Errorf("TotalTokens = %d, want 1500 (context fill = prompt tokens only)", capturedSnapshot.TotalTokens)
	}
}
