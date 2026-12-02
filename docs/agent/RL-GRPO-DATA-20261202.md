# xbot RL / GRPO 数据采集改造（2026-12-02）

> 目标：让 **引擎之外** 的链路完全可用 —— 跑一次 agent 任务，就能导出
> 「逐 token logprob + 工具调用 + 奖励占位」的完整训练样本，直接交给 GRPO 训练器。
> 引擎侧（训练端）尚未支持，本改造只覆盖 rollout 与数据导出。

## 一、为什么需要改（问题陈述）

原 xbot **完全不采集 logprob**（全树 `grep -i logprob` 零命中）。
GRPO 需要的是「**模型采样当时**的 old_logprobs」来计算重要性比值，
所以必须在生成时就记录下来 —— 事后重算做不到（采样带随机性）。

已验证的前提条件：
- **SGLang 服务端支持 logprobs**（实测 `logprobs:true` 返回每 token 的
  `token` / `logprob` / `top_logprobs` / `bytes`）；
- **但不返回 `token_id`**（试过 `return_token_ids`、`return_tokens_as_token_ids`，
  字段均不存在）⇒ 用 **`bytes`**（UTF-8 字节序列）可精确重建 token，无需依赖 id。

## 二、改动清单（7 个文件，均可关断）

| 文件 | 改动 |
|---|---|
| `llm/types.go` | 新增 `TokenLogprob` / `TokenCand` 类型；`LLMResponse`、`ChatMessage`、`StreamEvent` 各加字段；新增 `EventTokenLogprob` 事件 |
| `llm/openai.go` | `OpenAIConfig`/`OpenAILLM` 加 `Logprobs`/`TopLogprobs`；`buildParams` 下发 `logprobs`/`top_logprobs`；`processStream` 逐 chunk 解析并发事件；**env `XBOT_LLM_LOGPROBS` / `XBOT_LLM_TOP_LOGPROBS` 开关** |
| `llm/stream.go` | `CollectStreamWithCallbackFrom` 累积 `EventTokenLogprob` → `resp.TokenLogprobs`（在 `finalizeStats` 统一赋值，覆盖所有 return 路径） |
| `agent/engine.go` | `IterationSnapshot` 加 `TokenLogprobs` 字段 |
| `agent/engine_run.go` | `runState.iterTokenLogprobs` per-iteration 累积（两处 LLM 调用点：主调用 + 压缩后重试）；`beginIteration` 清零；`assistantMsg` 带 `TokenLogprobs` |
| `agent/engine_run_tools.go` | `snapshotCompletedIteration` 把累积值写进快照；**env `XBOT_RL_DUMP=<file>` 时每轮 append 一行 JSON** |
| `agent/interactive.go` | 新增 `GetIterationSnapshots` / `LatestIterationSnapshots`（内存快照读取，供导出用） |
| `protocol/session_export.go` | `ExportedMessage` 加 `TokenLogprobs`，`FromChatMessage`/`ToChatMessage` 双向保留 |
| `cmd/xbot-cli/main.go` | 新增 `--export-rl <file>` flag 与 `doExportRL` |

**默认全部关闭**：不设环境变量 / flag 时，请求不带 logprobs 字段、
session.json 不多任何内容，行为与改动前**逐字节一致**。

## 三、怎么用

### 3.1 最小用法（验证）
```bash
export XBOT_LLM_LOGPROBS=1        # 开启 token logprob 采集
export XBOT_LLM_TOP_LOGPROBS=2    # 可选：额外返回 top-2 候选（0-20）
export XBOT_RL_DUMP=/tmp/rl.jsonl # 每轮快照 append 一行 JSON

xbot-cli --local --ephemeral \
  --max-tokens 1024 \
  -p "Use the Shell tool to run: echo hello. Then report the output."
```
产物 `/tmp/rl.jsonl`：**一行 = 一轮**（iteration），含该轮全部生成 token 的概率。

### 3.2 批量 rollout + GRPO 分组
harbor 原生支持「每个 trial 跑 k 次」：
```bash
harbor run -d terminal-bench/terminal-bench-cpu-only \
  $(while read -r t; do printf -- '-i terminal-bench/%s ' "$t"; done < /tmp/rl_5tasks_quick.txt) \
  -a bench.xbot_agent:XbotAgent -m "$MODEL" -n 5 -k 8 -y \
  -o /nvme/harbor-runs/rl-<tag> \
  --ae XBOT_LLM_LOGPROBS=1 --ae XBOT_LLM_TOP_LOGPROBS=2 \
  --ae XBOT_RL_DUMP=/logs/agent/rl.jsonl
```
- `-k 8` = 同一道题跑 8 次（一个 group）
- `-n 5` = 5 个 trial 并发
- 每个 container 内 `/logs/agent/rl.jsonl` 独立，落到各自的 trial 目录

### 3.3 产物格式（JSONL，一行一轮）
```json
{
  "iteration": 1,
  "content": "可见回复文本",
  "reasoning": "思维链",
  "tools": [{"name":"Shell","args":"{\"command\":\"echo hello\"}","detail":"hello\n", "...": "..."}],
  "tokens": 42,
  "input_tokens": 1200,
  "ttft_ms": 850, "total_ms": 3127, "tpot_ms": 6, "tokens_per_sec": 157,
  "model": "base",
  "token_logprobs": [
    {"token": "</think>", "bytes": [60,47,116,104,105,110,107,62],
     "logprob": -0.0542,
     "top_logprobs":[{"token":"</think>","logprob":-0.0542},
                     {"token":"The","logprob":-2.91}]},
    {"token": "<", "bytes": [60], "logprob": 0.0, "top_logprobs": [...]}
  ]
}
```

**关键语义**：`token_logprobs` 是**该轮完整生成序列**
（reasoning + 可见文本 + 工具调用的 JSON 编码，按生成顺序），
长度与 `tokens` 严格相等（实测 42=42 / 13=13 / 3=3）。

## 四、训练侧怎么用（引擎无关部分）

### 4.1 构造 GRPO 样本
```python
# 每轮 → 一条训练样本
for snap in iteration_records:
    # 1) 完整生成序列（这是 model 采样出的 action）
    response_tokens = [t["token"] for t in snap["token_logprobs"]]
    old_logprobs   = [t["logprob"] for t in snap["token_logprobs"]]

    # 2) prompt = 该轮之前的消息历史（用同一 tokenizer 重建，
    #    token 对齐用 bytes 校验：tokenizer.encode(tok) == t["bytes"]）
    prompt = build_prompt_from_history(...)

    # 3) 轨迹级 reward 由 verifier 回填（0/1），
    #    group 内归一化 → advantage
```
**对齐校验（必须做）**：对每个 token 检查
`tokenizer.encode(token) == bytes`；不一致的 token 用 bytes 重建。
若某轮不一致率 > 1%，说明 tokenizer 与服务端不匹配，该轮样本应丢弃。

### 4.2 reward 回填
- `XBOT_RL_DUMP` 不含 reward（agent 不知道判分结果）；
- 由 **harbor trial 目录里的 `result.json`** 提供：
  `verifier_result.rewards.reward`（0.0 / 1.0）。
- 关联方式：同一 trial 目录下 `/logs/agent/rl.jsonl` ↔ `result.json`。
- **GRPO 的 group = 同一 task 的 k 次 attempt**（`-k 8`），
  advantage = `(r - mean(group)) / (std(group) + eps)`。

## 五、验证记录（2026-12-02 实测）
| 项 | 结果 |
|---|---|
| SGLang 支持 logprobs | ✅ token/logprob/top_logprobs/bytes 齐全，无 token_id |
| `llm` 包集成测试 | ✅ `PASS TestLogprobCollection`，13 token，与 completion_tokens 一致 |
| CLI 单轮（无工具） | ✅ `iter=1 tokens=3 token_logprobs=3` |
| CLI 多轮（含 Shell 工具） | ✅ `iter1: 42 tokens/42 tl/1 tool`，`iter2: 13/13`，**总 55** |
| 工具调用 token 在序列内 | ✅ 首轮序列含 `</think> <｜DSML｜ calls>` |
| 全量编译 / vet / gofmt | ✅ 通过（基于 origin/master `836f1aed`） |
| 默认关闭时零影响 | ✅ 不设 env 则请求与导出均无变化 |
## 六、已知限制（诚实标注）
1.
**引擎侧没有 GRPO**：本改造只产出数据，训练器需要外部支持（mint 侧确认）。
2.
**没有 token_id**：SGLang 不返回；用 `bytes` 重建，训练侧需做一次 encode 校验。
3.
**reasoning_content 的 token 归属**：当前 `token_logprobs` 是**该轮完整流**
（含 reasoning），但 `IterationSnapshot.reasoning` 只存文本。
若训练需要「只对 reasoning 段/只对 answer 段」加权，需按 token 流自己切分
（`</think>` 作为分界 token 可靠可用）。
4.
**padding/alignment**：同一 group 内不同 rollout 长度不同，需训练侧自行 padding 并
维护 attention mask（标准做法）。
5.
**未落 DB**：`token_logprobs` 只在内存快照 + `XBOT_RL_DUMP` 文件里；
`session.json` 的 `iterations[]` 镜像 DB 表，**仍不含该字段**（避免 schema 迁移）。
