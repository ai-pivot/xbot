package tools

import (
	"strings"
	"sync"

	"xbot/protocol"
)

// structured.go —— 结构化消息（report / ask_user / answer / decision）的落地通道。
//
// 背景（2026-10-21，用户设计）：批复不是新工具，而是"一次特殊的 send"。
// SendMessage 已经能寻址任意会话（agent: / session: / IM），缺的只是把
// kind=decision/answer 的消息**落库并完成 CAS**，而不是当普通文本投递。
//
// 依赖方向：agent → tools（tools 不能 import agent）。所以落地实现由上层
// （serverapp 的 structured_callbacks）通过 SetStructuredAppend 注入，工具层
// 只依赖这个函数值。禁止在 tools 里另写一套 CAS——两份实现迟早分叉。

// StructuredAppendFunc 提交一条结构化消息。
//
// senderID 是**发起人**（通常是终端用户，用于审计：谁批的）；channel/chatID 是
// 目标会话（批复要落到目标会话，不是顶层会话自己的会话）。返回 messageID、
// duplicate（幂等命中已有行）与错误。
//
// callerSession 是**调用方自己的会话物理 key**（ToolContext.SessionKey，形如
// "agent:web:web-4/team.ops:main"）。落地实现 resolve 出目标物理 key 后，
// 若与 callerSession 相同即"向自身会话投递" —— 必须在解析之后比较，拿逻辑
// 地址比是永不成立的（审计 D-07 实证：自激拦截失效）。
// CallerScope 是发起方的身份作用域。三者分开传，**禁止从 SessionKey 字符串反解**
// （2026-10-22 审计 D-07：字符串手术在真实 ctx 形态下前提就不成立）。
type CallerScope struct {
	Channel    string // 调用方渠道（如 "web" / "agent"）
	ChatID     string // 调用方 chatID
	SessionKey string // 调用方物理会话 key（interactive 时为 interactiveKey 全键）
}

type StructuredAppendFunc func(senderID string, caller CallerScope, channel, chatID string, in protocol.StructuredMessageInput) (int64, bool, error)

var (
	structuredMu sync.RWMutex
	structuredFn StructuredAppendFunc

	userNoticeMu sync.RWMutex
	userNoticeFn StructuredAppendFunc
)

// SetStructuredAppend 注入落地实现（serverapp 在装配 callbacks 时调用一次）。
// 传 nil 表示注销（测试用）。
func SetStructuredAppend(fn StructuredAppendFunc) {
	structuredMu.Lock()
	structuredFn = fn
	structuredMu.Unlock()
}

// SetUserNoticeAppend 注入 `to="user"` 用户看板卡片的落地实现。
//
// 与 StructuredAppend 分开一个钩子（而不是加个 bool 参数）的理由：
// 只有内部路径能产出"卡片带 origin、且不唤醒目标会话"的写入，HTTP 客户端
// 伪造不了这个能力（protocol.StructuredMessageInput 里那三个字段是 json:"-"）。
// 落地实现仍是同一份 append 闭包，所以存储机制只有一套。
func SetUserNoticeAppend(fn StructuredAppendFunc) {
	userNoticeMu.Lock()
	userNoticeFn = fn
	userNoticeMu.Unlock()
}

// userNoticeAppend 取出用户看板落地实现（未注入时为 nil）。
func userNoticeAppend() StructuredAppendFunc {
	userNoticeMu.RLock()
	defer userNoticeMu.RUnlock()
	return userNoticeFn
}

// StructuredAppendInstalled 报告当前是否已注入落地实现。
func StructuredAppendInstalled() bool {
	structuredMu.RLock()
	defer structuredMu.RUnlock()
	return structuredFn != nil
}

// structuredAppend 取出落地实现（未注入时为 nil）。
func structuredAppend() StructuredAppendFunc {
	structuredMu.RLock()
	defer structuredMu.RUnlock()
	return structuredFn
}

var (
	corrWaiterMu sync.Mutex
	corrWaiters  = make(map[string][]chan string)
)

// RegisterCorrelationWaiter registers a one-shot reply waiter keyed by correlationID.
// The returned cleanup function must always be called when the caller stops waiting.
func RegisterCorrelationWaiter(correlationID string) (<-chan string, func()) {
	ch := make(chan string, 1)
	id := strings.TrimSpace(correlationID)
	if id == "" {
		return ch, func() {}
	}
	corrWaiterMu.Lock()
	corrWaiters[id] = append(corrWaiters[id], ch)
	corrWaiterMu.Unlock()
	cleanup := func() {
		corrWaiterMu.Lock()
		defer corrWaiterMu.Unlock()
		list := corrWaiters[id]
		for i, c := range list {
			if c == ch {
				list = append(list[:i], list[i+1:]...)
				break
			}
		}
		if len(list) == 0 {
			delete(corrWaiters, id)
		} else {
			corrWaiters[id] = list
		}
	}
	return ch, cleanup
}

// NotifyCorrelationReply resolves any waiters blocked on correlationID.
func NotifyCorrelationReply(correlationID, reply string) {
	id := strings.TrimSpace(correlationID)
	if id == "" {
		return
	}
	corrWaiterMu.Lock()
	list := corrWaiters[id]
	delete(corrWaiters, id)
	corrWaiterMu.Unlock()
	for _, ch := range list {
		select {
		case ch <- reply:
		default:
		}
	}
}
