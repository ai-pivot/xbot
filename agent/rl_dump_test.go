package agent

import (
	"encoding/base64"
	"encoding/binary"
	"math"
	"testing"

	"xbot/llm"
)

// decodeInt32 与训练侧 np.frombuffer(<i4) 等价。
func decodeInt32(t *testing.T, s string) []int32 {
	t.Helper()
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		t.Fatalf("base64 解码失败: %v", err)
	}
	out := make([]int32, len(b)/4)
	for i := range out {
		out[i] = int32(binary.LittleEndian.Uint32(b[i*4:]))
	}
	return out
}

func decodeFloat32(t *testing.T, s string) []float32 {
	t.Helper()
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		t.Fatalf("base64 解码失败: %v", err)
	}
	out := make([]float32, len(b)/4)
	for i := range out {
		out[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[i*4:]))
	}
	return out
}

// TestRLDumpRecordBinaryLayout 守护 RL dump 的紧凑二进制布局。
//
// 判据（任一被破坏 ⇒ 训练侧 np.frombuffer 会读错）：
//  1. token_ids_b64 解出 int32 序列，逐位等于输入 TokenID；
//  2. logprobs_b64 解出 float32 序列，逐位等于输入 Logprob（float32 精度内）；
//  3. top_token_ids_b64 / top_logprobs_b64 是 tokens×k 的展平序列，按行主序；
//  4. 默认不写 token 文本（体积）；只有 withText=true 才写。
//
// mutation 判别力：把编码从 little-endian 换成 big-endian、或把 top 展平顺序
// 改成列主序，本测试必红。
func TestRLDumpRecordBinaryLayout(t *testing.T) {
	snap := IterationSnapshot{
		Iteration: 3,
		Tokens:    2,
		TokenLogprobs: []llm.TokenLogprob{
			{
				Token: "A", TokenID: 128822, Logprob: -0.25,
				TopLogprobs: []llm.TokenCand{
					{Token: "A", TokenID: 128822, Logprob: -0.25},
					{Token: "B", TokenID: 5, Logprob: -1.5},
				},
			},
			{
				Token: "B", TokenID: 129000, Logprob: -2.0,
				TopLogprobs: []llm.TokenCand{
					{Token: "C", TokenID: 7, Logprob: -0.5},
					{Token: "D", TokenID: 9, Logprob: -3.0},
				},
			},
		},
	}

	rec := buildRLDumpRecord(snap, 1, nil, nil, 0, "", 0, false)

	ids := decodeInt32(t, rec.TokenIDsB64)
	if len(ids) != 2 || ids[0] != 128822 || ids[1] != 129000 {
		t.Fatalf("token_ids 解出 %v，期望 [128822 129000]", ids)
	}
	lps := decodeFloat32(t, rec.LogprobsB64)
	if len(lps) != 2 || math.Abs(float64(lps[0])+0.25) > 1e-6 || math.Abs(float64(lps[1])+2.0) > 1e-6 {
		t.Fatalf("logprobs 解出 %v，期望 [-0.25 -2.0]", lps)
	}
	if rec.TopK != 2 {
		t.Fatalf("top_k = %d，期望 2", rec.TopK)
	}
	topIDs := decodeInt32(t, rec.TopTokenIDsB64)
	wantTop := []int32{128822, 5, 7, 9} // 行主序：行0 两个候选，行1 两个候选
	if len(topIDs) != len(wantTop) {
		t.Fatalf("top_token_ids 长度 %d，期望 %d", len(topIDs), len(wantTop))
	}
	for i := range wantTop {
		if topIDs[i] != wantTop[i] {
			t.Fatalf("top_token_ids[%d] = %d，期望 %d（行主序展平）", i, topIDs[i], wantTop[i])
		}
	}
	topLps := decodeFloat32(t, rec.TopLogprobsB64)
	if len(topLps) != 4 {
		t.Fatalf("top_logprobs 长度 %d，期望 4", len(topLps))
	}
	if rec.TokenTexts != nil {
		t.Fatal("默认不应写 token_texts（体积），却写了")
	}

	// withText=true 必须带上文本，供人工核对。
	rec2 := buildRLDumpRecord(snap, 1, nil, nil, 0, "", 0, true)
	if len(rec2.TokenTexts) != 2 || rec2.TokenTexts[0] != "A" {
		t.Fatalf("withText 时 token_texts = %v，期望 [A B]", rec2.TokenTexts)
	}
}

// TestRLDumpRecordEmptyTokens 守护「没有 logprobs 的迭代」不产出畸形 blob。
func TestRLDumpRecordEmptyTokens(t *testing.T) {
	rec := buildRLDumpRecord(IterationSnapshot{Iteration: 1}, 1, nil, nil, 0, "", 0, false)
	if rec.TokenIDsB64 != "" || rec.LogprobsB64 != "" || rec.TopK != 0 {
		t.Fatalf("空迭代不应有 token 数据，得到 %+v", rec)
	}
}

// TestFillRLTokenArraysShortTopLogprobsSentinel 守护候选不足 k 时用 (-1, -Inf) 填充，
// 绝不能留下默认零值 (token_id=0, logprob=0.0 即概率 100%) 污染训练侧计算。
func TestFillRLTokenArraysShortTopLogprobsSentinel(t *testing.T) {
	snap := IterationSnapshot{
		Iteration: 1,
		Tokens:    2,
		TokenLogprobs: []llm.TokenLogprob{
			{
				Token: "A", TokenID: 10, Logprob: -0.1,
				TopLogprobs: []llm.TokenCand{
					{Token: "A", TokenID: 10, Logprob: -0.1},
					{Token: "B", TokenID: 20, Logprob: -2.0},
				},
			},
			{
				Token: "C", TokenID: 30, Logprob: -0.5,
				TopLogprobs: []llm.TokenCand{
					{Token: "C", TokenID: 30, Logprob: -0.5},
				},
			},
		},
	}
	rec := buildRLDumpRecord(snap, 1, nil, nil, 0, "stop", 4096, false)
	topIDs := decodeInt32(t, rec.TopTokenIDsB64)
	topLps := decodeFloat32(t, rec.TopLogprobsB64)
	if len(topIDs) != 4 || topIDs[3] != -1 {
		t.Fatalf("短候选空位 token_id = %v，期望末尾为 -1", topIDs)
	}
	if len(topLps) != 4 || !math.IsInf(float64(topLps[3]), -1) {
		t.Fatalf("短候选空位 logprob = %v，期望末尾为 -Inf", topLps)
	}
}
