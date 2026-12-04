package main

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestBuildRLExport_WrapsDumpIntoGRPOFormat 复现并守护：`--export-rl` 必须能从
// RL dump（每行一个 IterationSnapshot JSON）独立构造 GRPO 导出，**不依赖**
// oneshot 会话（`-p` 模式根本不创建 oneshot 会话，旧实现因此必然失败）。
func TestBuildRLExport_WrapsDumpIntoGRPOFormat(t *testing.T) {
	dump := []byte(`{"iteration":1,"content":"","reasoning":"think","tokens":3,"token_logprobs":[{"token":"a","logprob":-0.1},{"token":"b","logprob":-0.2},{"token":"c","logprob":-0.3}]}
{"iteration":2,"content":"done","tokens":1,"token_logprobs":[{"token":"x","logprob":-0.5}]}
`)

	out, err := buildRLExport("task-x", dump)
	if err != nil {
		t.Fatalf("buildRLExport: %v", err)
	}

	var rec struct {
		ChatID     string            `json:"chat_id"`
		Iterations []json.RawMessage `json:"iterations"`
		Reward     *float64          `json:"reward"`
		Meta       struct {
			Iterations     int    `json:"iterations"`
			TokenLogprobsN int    `json:"token_logprobs_n"`
			Task           string `json:"task"`
		} `json:"meta"`
	}
	if err := json.Unmarshal(out, &rec); err != nil {
		t.Fatalf("导出不是合法 JSON: %v\n%s", err, out)
	}
	if rec.ChatID != "task-x" {
		t.Errorf("chat_id = %q, 期望 task-x", rec.ChatID)
	}
	if len(rec.Iterations) != 2 {
		t.Fatalf("iterations = %d, 期望 2", len(rec.Iterations))
	}
	if rec.Reward != nil {
		t.Errorf("reward 应为 null（由 verifier 回填），得到 %v", *rec.Reward)
	}
	if rec.Meta.Iterations != 2 {
		t.Errorf("meta.iterations = %d, 期望 2", rec.Meta.Iterations)
	}
	if rec.Meta.TokenLogprobsN != 4 {
		t.Errorf("meta.token_logprobs_n = %d, 期望 4（3+1）", rec.Meta.TokenLogprobsN)
	}
	if rec.Meta.Task != "task-x" {
		t.Errorf("meta.task = %q, 期望 task-x", rec.Meta.Task)
	}

	// token_logprobs 必须原样保留（不得被重新序列化时丢掉）
	if !strings.Contains(string(out), `"token_logprobs"`) {
		t.Error("导出丢失 token_logprobs 字段")
	}
	if !strings.Contains(string(out), `-0.5000`) && !strings.Contains(string(out), "-0.5") {
		t.Error("导出丢失 logprob 数值")
	}
}

// TestBuildRLExport_EmptyDumpFailsLoudly 空 dump 必须报错，不能产出空壳文件。
func TestBuildRLExport_EmptyDumpFailsLoudly(t *testing.T) {
	if _, err := buildRLExport("t", nil); err == nil {
		t.Fatal("空 dump 应返回错误")
	}
	if _, err := buildRLExport("t", []byte("\n\n")); err == nil {
		t.Fatal("仅空行的 dump 应返回错误")
	}
}

// TestBuildRLExport_SkipsMalformedLines 单行损坏不应毁掉整个导出，但要报出数量。
func TestBuildRLExport_SkipsMalformedLines(t *testing.T) {
	dump := []byte(`{"iteration":1,"tokens":1,"token_logprobs":[{"token":"a","logprob":-0.1}]}
{not json}
{"iteration":3,"tokens":1,"token_logprobs":[{"token":"c","logprob":-0.3}]}
`)
	out, err := buildRLExport("t", dump)
	if err != nil {
		t.Fatalf("buildRLExport: %v", err)
	}
	var rec struct {
		Iterations []json.RawMessage `json:"iterations"`
		Meta       struct {
			SkippedLines int `json:"skipped_lines"`
		} `json:"meta"`
	}
	if err := json.Unmarshal(out, &rec); err != nil {
		t.Fatal(err)
	}
	if len(rec.Iterations) != 2 {
		t.Errorf("有效 iteration = %d, 期望 2", len(rec.Iterations))
	}
	if rec.Meta.SkippedLines != 1 {
		t.Errorf("skipped_lines = %d, 期望 1", rec.Meta.SkippedLines)
	}
}
