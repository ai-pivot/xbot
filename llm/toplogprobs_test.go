package llm

import (
	"context"
	"testing"
)

// TestTopLogprobsNotClampedTo20 复现并守护：训练需要 top-32，但 buildParams
// 曾把 k>20 硬裁到 20（注释称"OpenAI 语义上限"）。sglang 实测支持 32，
// 因此不得在客户端擅自降级。
func TestTopLogprobsNotClampedTo20(t *testing.T) {
	cases := []int{0, 1, 20, 21, 32, 64}
	for _, want := range cases {
		o := &OpenAILLM{logprobs: true, topLogprobs: want}
		p := o.buildParams(context.TODO(), "m", nil, nil, "", true)

		got := int64(0)
		if p.TopLogprobs.Value != 0 {
			got = p.TopLogprobs.Value
		}
		if want == 0 {
			if p.TopLogprobs.Value != 0 {
				t.Errorf("topLogprobs=0 时不应下发，却得到 %d", p.TopLogprobs.Value)
			}
			continue
		}
		if got != int64(want) {
			t.Errorf("topLogprobs=%d 被改写成 %d（期望原样透传）", want, got)
		}
	}
}

// TestTopLogprobsHardCap 守护一个合理的安全上界，防止把荒谬值发给服务端。
func TestTopLogprobsHardCap(t *testing.T) {
	o := &OpenAILLM{logprobs: true, topLogprobs: 10000}
	p := o.buildParams(context.TODO(), "m", nil, nil, "", true)
	if p.TopLogprobs.Value > int64(maxTopLogprobs) {
		t.Errorf("topLogprobs=%d 超过安全上界 %d", p.TopLogprobs.Value, maxTopLogprobs)
	}
}
