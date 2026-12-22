package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"time"
	"xbot/internal/sessionaddr"

	"xbot/llm"
	"xbot/tools"
)

// setGoalCompleteTool lets the agent mark its current goal as complete.
// Injected as a core tool, it is only available when the session has an
// active goal — the agent calls it with a summary, and the PreTurnEnd
// handler sees the completed status and stops injecting continuation prompts.
type setGoalCompleteTool struct {
	manager *GoalManager
	// onComplete notifies the frontend in real time: without it the GoalBanner
	// keeps rendering the "active" goal until the next session switch (the
	// frontend's only other goal sources are the get_goal RPC on session load
	// and optimistic user-action updates). Wired to Agent.emitGoalProgress.
	onComplete func(chName, chatID string)
}

func (t *setGoalCompleteTool) Name() string { return "set_goal_complete" }

func (t *setGoalCompleteTool) Description() string {
	return `Mark the current goal as completed. Call this tool ONLY when current evidence proves
every requirement of the active goal (verified against actual files, command output, tests,
and runtime state). Never mock, stub, hard-code, skip checks, or narrow scope to finish.
Provide a summary of what was accomplished and verified.

The goal system uses this signal to stop auto-continuation. Without calling this tool,
the agent loop will keep requesting continuation even after the work is done.

Parameters (JSON):
  - summary: string (required) — what was accomplished and verified`
}

func (t *setGoalCompleteTool) Parameters() []llm.ToolParam {
	return []llm.ToolParam{
		{
			Name:        "summary",
			Type:        "string",
			Description: "Summary of what was accomplished for the goal",
			Required:    true,
		},
	}
}

type setGoalCompleteArgs struct {
	Summary string `json:"summary"`
}

func (t *setGoalCompleteTool) Execute(ctx *tools.ToolContext, input string) (*tools.ToolResult, error) {
	var a setGoalCompleteArgs
	if err := json.Unmarshal([]byte(input), &a); err != nil {
		return nil, fmt.Errorf("set_goal_complete: %w", err)
	}

	if strings.TrimSpace(a.Summary) == "" {
		return nil, fmt.Errorf("set_goal_complete: summary must not be empty")
	}

	sessionKey := sessionaddr.Key(ctx.Channel, ctx.ChatID)

	// If the goal carries a verification command, execute it and refuse completion
	// on non-zero exit so the agent actually verifies its work before stopping.
	if g := t.manager.Get(sessionKey); g != nil && strings.TrimSpace(g.VerifyCmd) != "" {
		vctx, cancel := context.WithTimeout(ctx.Ctx, 60*time.Second)
		defer cancel()
		cmd := exec.CommandContext(vctx, "sh", "-c", g.VerifyCmd)
		if ctx.CurrentDir != "" {
			cmd.Dir = ctx.CurrentDir
		} else if ctx.WorkspaceRoot != "" {
			cmd.Dir = ctx.WorkspaceRoot
		}
		var out bytes.Buffer
		cmd.Stdout = &out
		cmd.Stderr = &out
		if err := cmd.Run(); err != nil {
			snippet := out.String()
			if len(snippet) > 4000 {
				snippet = snippet[len(snippet)-4000:]
			}
			res := tools.NewResultWithTips(
				fmt.Sprintf("❌ Verification command failed (`%s`): %v\n\nOutput:\n%s", g.VerifyCmd, err, snippet),
				"Goal completion rejected because verification failed. Fix the failures and re-run set_goal_complete.",
			)
			res.IsError = true
			return res, nil
		}
	}

	t.manager.Complete(sessionKey, a.Summary)

	// Real-time frontend update: emit a progress event carrying the completed
	// goal so the GoalBanner switches to its completed style immediately (the
	// banner otherwise sticks on "active" until the next session switch — the
	// frontend's goal state only refreshes via progress events / get_goal RPC).
	if t.onComplete != nil {
		t.onComplete(ctx.Channel, ctx.ChatID)
	}

	return tools.NewResultWithTips(
		fmt.Sprintf("✅ 目标已完成: %s", a.Summary),
		"目标已标记为完成。你现在可以给用户提供最终总结。",
	), nil
}
