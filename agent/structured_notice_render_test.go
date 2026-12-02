package agent

// structured_notice_render_test.go —— 注入给模型的交互回执必须「自解释」。
//
// 用户报告（2026-12-02，收件箱里回答一张 ask_user 卡之后）agent 收到的注入内容：
//
//	📨 [用户回答了你的问题] correlation=ask-db27bba4-4800-43f3-9e17-ac1ea7e6dec3
//
//	A：继续等 mint（默认，不占额外资源）
//
// 两个问题叠在一起：① `correlation=ask-…` 是内部 id，模型没有任何信息去解释它，
// 只会当成噪声；② 正文里没有原问题，模型不知道「A：…」是在回答什么。
//
// 契约（任何一条单独失守都会退回这次的形态）：
//  1. 模型可见文本里不得出现 correlation id —— 可追溯性放日志字段
//     （injectStructuredNotice 的 `correlation_id`），不放模型上下文；
//  2. 正文必须原样带出回执内容 —— 回执由 serverapp.userNoticeResolutionText 生成，
//     内含卡片原文 + 问题 + 用户所选 label
//     （守护：serverapp/inbox_interaction_receipt_test.go）。

import (
	"context"
	"strings"
	"testing"

	"xbot/tools"
)

// 真实回执形态（对照 2026-12-02 生产库 session_messages 的那张卡）。
const structuredNoticeReceiptFixture = `[系统] 用户回答了卡片 #2290998（kind=ask_user）。
用户选择：mint 已排队 8 小时无容量，但评测机 8×B300 现在 0% 利用率。要不要走自建训练这条路？ → A：继续等 mint（默认，不占额外资源）

【卡片原文引用·以此为准，不要凭记忆推断卡片内容】
> **查到一个可能绕过 mint 的硬条件：评测机 8 张 B300 现在 0% 利用率，显存虽被推理服务占着，但算力完全空闲。**
> ## 实测
> GPU 0-3: 253-258 GB / 275 GB   利用率 0%

问题：
- mint 已排队 8 小时无容量，但评测机 8×B300 现在 0% 利用率（显存被推理服务占着）。要不要走自建训练这条路？（选项：A：继续等 mint（默认，不占额外资源） / B：自建 8 卡训练（放弃 mint） / C：先用 2 小时做可行性探针（可回滚））`

const structuredNoticeCorrelation = "ask-db27bba4-4800-43f3-9e17-ac1ea7e6dec3"

func TestStructuredNoticeInjectionIsSelfExplanatory(t *testing.T) {
	_, sess := newAgentHistorySession(t)
	state := &runState{
		cfg:         RunConfig{Session: sess},
		persistence: NewPersistenceBridge(sess, 0),
	}
	if err := state.injectStructuredNotice(context.Background(), 1, &tools.StructuredNotice{
		Kind:          "answer",
		CorrelationID: structuredNoticeCorrelation,
		Content:       structuredNoticeReceiptFixture,
	}); err != nil {
		t.Fatalf("injectStructuredNotice: %v", err)
	}

	// 模型真正看到的是 tool 行。
	var got string
	for _, m := range state.messages {
		if m.Role == "tool" && m.ToolName == "structured_message" {
			got = m.Content
		}
	}
	if strings.TrimSpace(got) == "" {
		t.Fatalf("no structured_message tool row injected: %+v", state.messages)
	}

	// ① 不得出现内部 correlation id（用户点名的问题）。
	if strings.Contains(got, "correlation") || strings.Contains(got, structuredNoticeCorrelation) {
		t.Fatalf("structured notice leaks an opaque correlation id to the model:\n%s", got)
	}
	// ② 回执正文必须原样带出：原问题正文 + 用户所选 label 一个都不能丢。
	for _, want := range []string{
		"用户回答了你的问题",
		"A：继续等 mint（默认，不占额外资源）",
		"评测机 8 张 B300 现在 0% 利用率",
		"要不要走自建训练这条路？",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("structured notice lost %q:\n%s", want, got)
		}
	}
}

// 标题必须自解释「下面是什么」，否则模型只看到一段无上下文的工具输出。
// 短标题（pill）保持简短，模型可见标题另带说明。
func TestStructuredNoticeTextsExplainWhatFollows(t *testing.T) {
	if got := structuredNoticeLabel("answer"); got != "用户回答了你的问题" {
		t.Fatalf("pill label(answer) = %q", got)
	}
	if got := structuredNoticeLabel("decision"); got != "用户已批复" {
		t.Fatalf("pill label(decision) = %q", got)
	}
	cases := map[string][]string{
		"answer":   {"用户回答了你的问题", "原问题"},
		"decision": {"用户已批复", "原卡片"},
	}
	for kind, wants := range cases {
		header := structuredNoticeHeader(kind)
		for _, want := range wants {
			if !strings.Contains(header, want) {
				t.Fatalf("header(%q) = %q, missing %q", kind, header, want)
			}
		}
	}
	// 其它 kind 保持可辨认（至少让人/模型知道这是结构化消息而不是随便一段文本）。
	if header := structuredNoticeHeader("text"); !strings.Contains(header, "text") {
		t.Fatalf("header for unknown kind lost the kind: %q", header)
	}
}
