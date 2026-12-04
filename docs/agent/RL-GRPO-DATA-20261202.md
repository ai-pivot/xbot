# xbot RL / GRPO 数据采集改造（2026-12-02）

> 目标：让 **引擎之外** 的链路完全可用 —— 跑一次 agent 任务，就能导出
> 「逐 token logprob + 工具调用 + 奖励占位」的完整训练样本，直接交给 GRPO 训练器。
> 引擎侧（训练端）尚未支持，本改造只覆盖 rollout 与数据导出。

## 〇、2026-12-04 变更（列式二进制 + 引擎直发 token_id）

| 项 | 旧 | 新 |
|---|---|---|
| token 表示 | 每 token 一个 dict（token/bytes/logprob/top_logprobs），top32 带 32 份文本 | 列式：`token_ids_b64` / `logprobs_b64` / `top_k` / `top_token_ids_b64` / `top_logprobs_b64`（int32 / float32 little-endian） |
| token_id 来源 | 没有；训练侧用 bytes 反推 | **引擎直发**（SGLang `logprobs.content[].token_id`，Pydantic `ChatCompletionTokenLogprob`/`TopLogprob` 已加字段），xbot 原样透传 |
| 体积（实测） | 8 个迭代 23.7 MB | 只保留 id + logprob；文本仅 `XBOT_RL_DUMP_TEXT=1` 时写 |
| 副作用 | — | `session.xbtp` / `iteration_history` 仍是 rich 格式（UI 需要 token/bytes） |
| 文件组织 | 单个 `rl.jsonl` | **一个 trace 一个文件**：`rl-trace1.jsonl` / `rl-trace2.jsonl`… 每次上下文压缩（compaction）后 trace+1，压缩前后的 token 序列不混在一个文件里 |
| 自包含性 | 需配 `session.xbtp` 拼 prompt | 每行带 `prompt_messages`（trace 首行全量）/ `new_messages`（后续增量）+ **`prompt_token_ids_b64`**（引擎直发的 prompt token id）+ token 数据 ⇒ **单文件即可训练**，不再需要 xbtp |
| GRPO 完备性 | 缺 prompt token ids / finish_reason | 新增 `prompt_token_ids_b64`（引擎 tokenize，禁止重 tokenize）、`finish_reason`、`max_tokens` |

守护测试：`agent/rl_dump_test.go`（列式布局 + little-endian + 行主序展平 + 空迭代）、
`llm/token_id_test.go`（ExtraFields 解析，零反推）。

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

> **2026-12-04 修复**：`--export-rl` 原实现依赖 `LatestIterationSnapshots()`，
> 而后者只扫 `interactiveSubAgents` 里 key 含 `oneshot-*` 的**SubAgent** 会话。
> `xbot-cli --local -p` 走的是统一 RPC/channel 路径（`executeNonInteractive` →
> `client.SendInbound`），**不会创建 oneshot 会话** ⇒ `--export-rl` 在 `-p` 模式下
> 必然报 `no oneshot session found to export`。
> **修法**：改为从 `XBOT_RL_DUMP` 落盘的 dump 包装（`buildRLExport`）——
> dump 是 iteration snapshot 的单一权威落盘位置，`-p` 模式下由
> `executeNonInteractive` 动态 `os.Setenv("XBOT_RL_DUMP", <file>.dump)` 开启，
> 跑完包装成 GRPO 格式并清理临时 dump。
> 守护测试：`cmd/xbot-cli/rl_export_test.go`（3 例：正常包装 / 空 dump 报错 / 坏行跳过并计数）。

**默认全部关闭**：不设环境变量 / flag 时，请求不带 logprobs 字段、
session.json 不多任何内容，行为与改动前**逐字节一致**。

## 三、怎么用

### 3.1 最小用法（验证）
```bash
export XBOT_LLM_LOGPROBS=1        # 开启 token logprob 采集
export XBOT_LLM_TOP_LOGPROBS=2    # 可选：额外返回 top-K 候选（安全上界 64，不按 OpenAI 规范的 20 裁剪）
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

### 3.3 产物格式（JSONL，一行一轮；数值列式 + 二进制，2026-12-04 起）

```json
{
  "iteration": 1,
  "content": "可见回复文本",
  "reasoning": "思维链",
  "tools": [{"name":"Shell","args":"{\"command\":\"echo hello\"}","detail":"hello\n"}],
  "tokens": 42,
  "input_tokens": 1200,
  "ttft_ms": 850, "total_ms": 3127, "tpot_ms": 6, "tokens_per_sec": 157,
  "model": "base",

  "token_ids_b64":     "…base64(int32 LE × tokens)…",
  "logprobs_b64":      "…base64(float32 LE × tokens)…",
  "top_k": 32,
  "top_token_ids_b64": "…base64(int32 LE × tokens×top_k，行主序)…",
  "top_logprobs_b64":  "…base64(float32 LE × tokens×top_k，行主序)…",
  "token_texts": ["</think>", "<", "｜", "DSML", "｜", "…"]   // 仅 XBOT_RL_DUMP_TEXT=1
}
```

**文件组织（一个 trace 一个文件）**：
`XBOT_RL_DUMP=/path/rl.jsonl` 会写出 `/path/rl-trace1.jsonl`、`/path/rl-trace2.jsonl`…
每次 `compaction`（自动上下文压缩或手动 `/compress`）后 trace 号 +1，因为压缩会把
历史替换成摘要 ⇒ **token 序列断代**，前后属于不同 trace，混在一个文件里训练侧无法区分。
每行的 `trace` 字段标明归属；`prompt_messages` 是**本轮实际发给 LLM 的完整消息**，
所以文件内每行都能独立构成一条样本（不再依赖 `session.xbtp`）。

> 限制（诚实标注）：`rlTraceIdx` 存在 runState 里 —— `-p`/单 Run 场景下的 auto compaction
> 分段是准确的；交互模式跨 Run 的手动 `/compress` 目前不会持久化 trace 号（会续写 trace1）。

**为什么改成二进制**：旧格式是每 token 一个 dict
（`{"token":…,"bytes":[…],"logprob":…,"top_logprobs":[{…}×32]}`），
key 名逐 token 重复、top32 还带 32 份 token 文本 —— 实测 **8 个迭代 23.7 MB**。
列式 + int32/float32 后，数值体积只由 `tokens × (1 + top_k)` 决定，
token 文本默认不落盘（训练只需要 id + logprob）。

**字段语义（契约）**：
| 字段 | 类型 | 含义 |
|---|---|---|
| `token_ids_b64` | int32 LE × tokens | **引擎直发**的真实 vocab id（不可从文本/bytes 反推——同一文本对应多个 id，实测 `'½'` → 23951 与 124） |
| `logprobs_b64` | float32 LE × tokens | 采样时该 token 的对数概率（old_logprob） |
| `top_k` | int | 本次请求的 top_logprobs 宽度；`0` 表示没有候选 |
| `top_token_ids_b64` | int32 LE × tokens×top_k | 行主序展平：第 i 行是第 i 个 token 的候选 id |
| `top_logprobs_b64` | float32 LE × tokens×top_k | 同上，候选 logprob |
| `token_texts` | []string（可选） | 逐 token 文本，仅 `XBOT_RL_DUMP_TEXT=1` 时写 |
| `prompt_token_ids_b64` | int32 LE × N | **本轮 prompt 的真实 token id（引擎直发）**。训练侧必须用它拼 prompt，禁止拿 messages 重新 tokenize（模板/特殊 token 不一致会整条错位） |
| `prompt_messages` | []ChatMessage | 仅该 trace **第一行**：本轮实际发送的完整 messages |
| `new_messages` | []ChatMessage | 后续行的增量（assistant + tool 结果）；按行累积可重建完整历史 |
| `finish_reason` | string | stop/length/tool_calls/abort —— 判断样本是否被 max_tokens 截断 |
| `max_tokens` | int | 请求时下发的输出上限 |

**长度契约**：`len(token_ids_b64)/4 == len(logprobs_b64)/4 == tokens`；
`len(top_token_ids_b64)/4 == tokens × top_k`。
`tokens` 以**实际返回的逐 token 条目数**为权威（旧文档里提到的 usage 偏差按此覆盖）。

> 旧的 `token_logprobs`（rich，每 token 一个 dict）**仍然存在**于
> `session.xbtp` 导出与 `iteration_history` 表（UI 要显示 token/bytes），
> 只有 `XBOT_RL_DUMP` 的训练侧文件改成了列式二进制。

> **2026-12-04 更正（实测发现）**：`tokens` 与 `len(token_logprobs)` 在部分迭代会差 1
> （实测 17 vs 16）。差的**不是** logprob —— 末 token `<｜end▁of▁sentence｜>` 的
> `logprob` 与 `top_logprobs` 都完整存在；偏差来自 SGLang 的
> `usage.completion_tokens` 与实际返回的逐 token 条目数不一致。
> **契约：开启 logprob 采集时 `tokens` 以 `len(token_logprobs)` 为权威**
> （`engine_run_tools.go` 快照构造处覆盖），保证训练侧自洽。
> 守护测试：`llm/toplogprobs_test.go`、`cmd/xbot-cli/rl_export_test.go`。

## 四、训练侧怎么用（引擎无关部分）

### 4.1 构造 GRPO 样本（列式二进制，直接 np.frombuffer）
```python
import base64, json, numpy as np

def decode_arrays(rec):
    ids  = np.frombuffer(base64.b64decode(rec["token_ids_b64"]), dtype="<i4").astype(np.int64)
    lps  = np.frombuffer(base64.b64decode(rec["logprobs_b64"]), dtype="<f4")
    k    = rec.get("top_k") or 0
    tops = (np.frombuffer(base64.b64decode(rec["top_token_ids_b64"]), dtype="<i4")
            .astype(np.int64).reshape(-1, k) if k else None)
    topl = (np.frombuffer(base64.b64decode(rec["top_logprobs_b64"]), dtype="<f4")
            .reshape(-1, k) if k else None)
    assert len(ids) == len(lps) == rec["tokens"]
    return ids, lps, tops, topl

for rec in map(json.loads, open("rl.jsonl")):
    if not rec.get("token_ids_b64"):
        continue                      # 无 logprob 的迭代（如纯工具回包）
    ids, old_logprobs, top_ids, top_lps = decode_arrays(rec)
    # ids 就是**权威 token 序列**（引擎直发），不要用文本重新 tokenize
```

**拼 prompt 必须用引擎直发的 id**：
```python
pids = np.frombuffer(base64.b64decode(rec["prompt_token_ids_b64"]), dtype="<i4").astype(np.int64)
# 直接拼：input_ids = pids（或 前缀拼接）；OLD_LOGPROBS 对应 rec["logprobs_b64"]
# ⛔ 禁止 tokenizer.encode(prompt_messages) 重新 tokenize —— 模板/特殊 token 不一致会错位
```

**对齐纪律（必须）**：
- `token_ids_b64` 缺失的行（旧数据 / 未开 logprob）**必须丢弃**，
  严禁退回「用 token 文本反推 id」—— 同一文本对应多个 vocab id
  （实测 `'½'` → 23951 与 124），反推会给训练注入错误序列；
- 只校验长度契约 `len(ids) == rec["tokens"]` 与
  `len(top_ids) == tokens × top_k`；语义抽查用
  `tokenizer.decode(ids, skip_special_tokens=False)` 对比 `content + reasoning`。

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
**token_id 已改为引擎直发（2026-12-04 更正本条）**：此前"没有 token_id，用 bytes 重建"
的做法**已废弃** —— 反推不成立（同一显示文本对应多个 vocab id，实测 `'½'` → 23951 与 124，
bytes 法整体命中率仅 99.45%）。现在 SGLang 在 `logprobs.content` 的每一项（含
`top_logprobs` 子项）直发 `token_id`；xbot 原样透传到 `rl.jsonl` 的 `token_ids_b64`
（int32 LE）与 `top_token_ids_b64`。**任何一步都不允许反推。**
3.
**reasoning_content 的 token 归属**：当前 `token_logprobs` 是**该轮完整流**
（含 reasoning），但 `IterationSnapshot.reasoning` 只存文本。
若训练需要「只对 reasoning 段/只对 answer 段」加权，需按 token 流自己切分
（`</think>` 作为分界 token 可靠可用）。
4.
**padding/alignment**：同一 group 内不同 rollout 长度不同，需训练侧自行 padding 并
维护 attention mask（标准做法）。
5.
**未落 DB**：rich 格式的 `token_logprobs`（token/bytes/logprob）只在内存快照 + `session.xbtp`
里；训练用的列式二进制（`token_ids_b64` 等）**只写 `XBOT_RL_DUMP` 文件**；
`session.json` 的 `iterations[]` 镜像 DB 表，**仍不含该字段**（避免 schema 迁移）。

---

## 七、R3（Rollout Routing Replay）支持（2026-12-02 追加）

### 是什么、为什么必须有
MoE 模型在 rollout 时每个 token 选 top-k experts。训练时参数一更新，
同一 token 的路由就可能变化 ⇒ **训练时的 logprob 与 rollout 时不一致** ⇒
GRPO 的重要性比值失真、训练发散。R3 的做法是**把 rollout 期的路由决策记录下来，
训练时 replay 同一组 experts**。

### 服务端（SGLang）要求
1. **启动参数**：`--enable-return-routed-experts`（默认关，不开启则响应里没有该字段）
2. **请求参数**：`return_routed_experts: true`
3. **响应位置**：`choice.sglext.routed_experts`
4. **格式**：**base64(int32 小端数组)**，解码：
   ```python
   import base64, numpy as np
   arr = np.frombuffer(base64.b64decode(s), dtype=np.int32)
   ```
   形状为 `[num_tokens, num_layers, topk]` 的展平（层优先）。
   ⇒ 可整除性判据：`len(arr) % num_tokens == 0`。

### xbot 侧（已实现）
| 位置 | 改动 |
|---|---|
| `llm/types.go` | `LLMResponse.RoutedExperts`（base64 字符串） |
| `llm/openai.go` | env `XBOT_LLM_ROUTED_EXPERTS=1` 开启；用 `option.WithJSONSet("return_routed_experts", true)` 注入请求；`extractRoutedExperts()` 从 `choice.JSON.ExtraFields["sglext"]` 解析 |
| `llm/types.go` | 新增 `EventRoutedExperts` 事件 + `StreamEvent.RoutedExperts`（流式路径） |
| `llm/stream.go` | `CollectStream` 累积（流式下取**最后一个非空**） |
| `agent/engine.go` | `IterationSnapshot.RoutedExperts` |
| `agent/engine_run.go` | `runState.iterRoutedExperts` 按轮覆盖，`beginIteration` 清零 |
| `agent/engine_run_tools.go` | 快照填充；`XBOT_RL_DUMP` 落盘自动带上 |

**产物示例**（`XBOT_RL_DUMP` 一行）：
```json
{"iteration":1,"tokens":42,
 "token_ids_b64":"…int32 LE…","logprobs_b64":"…float32 LE…","top_k":32,
 "top_token_ids_b64":"…","top_logprobs_b64":"…",
 "routed_experts":"AAAAAQAC...base64..."}
```
训练侧：`np.frombuffer(b64decode(x), dtype=np.int32).reshape(ntok, nlayer, topk)`
→ 在 forward 时用这组 experts 替换 router 的选择。

## 八、性能问题与修复（2026-12-02，重要）

### 现象（修复前，实测）
| 场景 | 无 logprobs | 有 logprobs(top=0) | 比值 |
|---|---|---|---|
| 单请求流式 | 1.174s | 4.091s | **3.5×** |
| **16 并发流式** | 2.009s | **60.755s** | **30.2×** |
| 16 并发非流式 | 1.846s | 2.656s | 1.44× |

**16 并发时 decode 的 tokenizer manager 进程 CPU 稳定打满 100%**（空闲 0%）。

### 根因（py-spy 采样定位）
```
热点采样：get_vocab() 命中 531/531 个样本
```
上游 SGLang **PR #38604**（`fix(openai): recover logprobs token bytes from token_id`，
2026-09-19，作者 Mind Lab）引入的 `_is_byte_level_tokenizer()` 存在缓存缺陷：

```python
if tid in _BYTE_LEVEL_TOKENIZERS:   # 只缓存"判定为 True"
    return True
is_bl = getattr(tokenizer, "is_byte_level", None)
if isinstance(is_bl, bool):
    if is_bl:
        _BYTE_LEVEL_TOKENIZERS.add(tid)
    return is_bl                     # ← False 不缓存
...
vocab_size = len(tokenizer.get_vocab())   # ← 慢路径：每次重建 12.9 万条字典
```
- DeepSeek-V4.1 的 tokenizer **没有 `is_byte_level` 属性** ⇒ 走慢路径
- 其词表中有字符不在 byte-decoder 表 ⇒ **判定为 False，且永不缓存**
- `token_id_to_bytes()` 被**每个 token** 调用一次 ⇒ **每个 token 重算一次
  `get_vocab()`（实测 55.7 ms）**
- 192 tokens = **10.7 s/请求**；16 并发串行叠加 ⇒ 30×

### 修复（负缓存）
在 `_is_byte_level_tokenizer` 中增加 `_NOT_BYTE_LEVEL_TOKENIZERS`：
- `return False` 的三条路径（fast path / slow path / except）都写入负缓存
- 开头同时查正负两个缓存

**离线验证**：
```
第一次（slow path，含 get_vocab）:  52.96 ms
之后 2000 次平均:                  0.976 µs      ← 快约 54,000 倍
192 token 模拟:                    187 µs        ← 修复前 10.7 秒
判定一致性: {False}（缓存未改变语义）
```

**部署**：目标文件是**运行中的那棵树** —— `/bench/sglang/python/sglang/srt/entrypoints/openai/utils.py`
（PYTHONPATH 第三段），不是源码工作区。已备份
`utils.py.bak-20261202-logprob-fastpath`。

### 对 RL 的实务建议
1. **优先用非流式**做 GRPO rollout（单请求开销仅 +4~10%，且无流式重复转换）；
2. 若必须流式，确保上述负缓存修复在位；
3. `top_logprobs` 保持 **0**（GRPO 只需所选 token 的 old_logprob；
   KL/熵估计可离线算或用 top=1）。

---

## 九、R3 在 PD 分离 + encoder-only prefill 下的打通（2026-12-02）

### 9.1 遇到了两道门，都过了

#### 门 ①：`--dsv41-encoder-only-prefill` 直接拒绝 r3

引擎代码 `disaggregation/utils.py::dsv41_encoder_only_unsupported()`：
```python
if req.return_routed_experts:
    return "routed experts"      # → 400 BadRequestError
```
注释原文：*"The prefix only reaches the last KV source: no prompt logits,
hidden states or decoder-layer routing exist for it."*

**原因**：encoder-only prefill 只跑 0–19 层（encoder 段），而 **MoE 在 20–39 层
（decoder 段）** ⇒ prompt 段确实没有 routing 数据。

**但**：R3 真正需要的是**生成段**的路由（decode 侧每步选哪些 expert）。
引擎本来就提供 `routed_experts_start_len` 来指定起点。

**修复**（`disaggregation/utils.py`，一处改动、prefill/decode 两处调用点同时生效）：
```python
if req.return_routed_experts:
    # 未显式指定起点（<=0）时自动对齐到 prompt 之后：调用方通常只关心
    # 生成 token 的 routing（R3 replay 用），encoder-only 也能满足。
    if req.routed_experts_start_len <= 0:
        req.routed_experts_start_len = len(req.origin_input_ids)
    if req.routed_experts_start_len < len(req.origin_input_ids):
        return "routed experts"   # 显式要 prompt 段 routing 仍然拒绝（确实拿不到）
```
备份：`utils.py.bak-20261202-r3start`。

#### 门 ②：smg router 丢弃扩展字段

**实测证据链**（三层诊断，`R3-DIAG-L1/L2/L3` 均插在部署树，验证完已回滚）：
| 观测 | 结果 |
|---|---|
| `capture()` 是否执行 | ✅ `topk_shape=(1536, 6) dtype=int64` |
| capturer 是否分配 | ✅ `DeviceCache[routed_experts] shape=(65536, 40, 6) 60MB`、`HostCache 30.8GB` |
| API 层收到 `return_routed_experts` | ❌ **False**（`[R3-DIAG-L1] api.return_routed_experts=False`） |

**根因**：`smg`（sgl-model-gateway 0.3.2）会按自己的 struct 重新构造发往
prefill/decode 的请求，**丢弃它不认识的字段**。
- `strings /usr/local/bin/smg | grep -c routed_experts` → **0**
- 自定义 header 也不透传（用 `x-sglext-return-input-ids` 探针验证失败）
- 无源码（仅 39 MB 二进制），不可改

### 9.2 解法：proxy 直连 P/D

smg 做的其实只有两件事：**分配 bootstrap room** + **把请求分发给 prefill/decode**。
我们自己在 proxy 里做一遍即可：

```python
# xbot_lora_proxy_v3.py：DIRECT_PD=1 开启
room = int.from_bytes(os.urandom(4), "big") % (2**31 - 1) or 1
body["bootstrap_room"] = room
body["bootstrap_host"] = "127.0.0.1"     # prefill 的 bootstrap 端口
body["bootstrap_port"] = 8998
# 线程发 prefill（只为把 KV 传到 decode），主线程发 decode 并回传其响应
```

- 默认 `DIRECT_PD=0` ⇒ 仍走 smg（现有行为不变，零风险）
- 备份：`xbot_lora_proxy_v3.py.bak-20261202-direct-pd`

### 9.3 验证结果

**功能**（经 proxy 31001）：
```
顶层 keys: [..., 'sglext', ...]
sglext: ['routed_experts']
routed_experts 长度: 19200 (base64) = 3600 int32
```
校验：`3600 = 15 rows × 240`（240 = 40 层 × topk 6；15 = `prompt+16-1-prompt`）✓

**性能**（`bench_r3_perf.py`，192 token）：
| 场景 | 无 r3 | 有 r3 | 比值 |
|---|---|---|---|
| 单请求 | 1.329s | **1.329s** | 1.00x |
| 并发 16 | 2.409s | 2.396s | **0.99x** |
| 长输出 1024（并发 4） | 1.372s | 1.379s | **1.00x** |

⇒ **r3 开销 ≈ 0**。原因：
1. `capture()` 在 CUDA graph 内只写 device buffer（每层一次小写，几乎免费）；
2. `get_topk()` 只在**请求结束**做一次 host gather（183 KB 量级），不进入 decode 主循环。

### 9.4 使用方式

**服务端**（decode 必须带）：
```
--enable-return-routed-experts
```
**proxy**：`DIRECT_PD=1`（绕过 smg，否则字段被丢）
**xbot**：
```bash
XBOT_LLM_LOGPROBS=1 XBOT_LLM_ROUTED_EXPERTS=1 XBOT_RL_DUMP=/tmp/rl.jsonl \
  xbot-cli --local --ephemeral -p "..."
```
**训练侧解码**：
```python
import base64, numpy as np
arr = np.frombuffer(base64.b64decode(row["routed_experts"]), dtype=np.int32)
# 形状 [rows, 40, 6]，rows = seqlen - 1 - prompt_len（生成段，最后一个 token 未算）
expert = arr.reshape(-1, 40, 6)
```

### 9.5 客户端（xbot）侧的三个坑（2026-12-02 实测）

服务端打通后，xbot 仍拿不到数据，逐个排除：

| # | 现象 | 根因 | 修法 |
|---|---|---|---|
| 1 | 请求体里没有 `return_routed_experts` | `option.WithJSONSet` 加在 **client 创建时**，不会自动带到 `NewStreaming`/`New` 的每次调用 | 在**每个请求**的 `opts` 里显式 `WithJSONSet` |
| 2 | 流只有 5 个 chunk（curl 有 20+），无 sglext | Go 的 `http.Client` 默认发 `Accept-Encoding: gzip` 并**自动解压** —— SSE 被缓冲/截断 | 流式请求强制 `Accept-Encoding: identity` |
| 3 | **SDK 收到字节但 `chunk.JSON.ExtraFields` 恒空** | **sglext 落在 `choices: []` 的独立 chunk 里**，而提取代码写在 `for _, choice := range chunk.Choices` **循环内部** | 把提取移到 **chunk 级** |

**坑 3 是真正的拦路虎**，实测 chunk 序列：
```
#19 choices=1 finish=stop   sglext=False
#20 choices=0               sglext=True    ← 就在这里
#21 choices=0 usage=True    sglext=False
```
`choices` 为空的 chunk 不会进入 `for range chunk.Choices`，于是永远取不到。

**旁证方法**（本次有效）：自定义 transport 里抓 `streamBodyTail`（最后 8 KB 原始字节），
发现里面确实有 base64 数据，但 `ExtraFields` 为空 ⇒ 一定不是网络/服务端问题。

### 9.6 数据形状与校验

```
rows = tokens - 1                 # 最后一个 token 的路由在其生成后才确定
int32 总数 = rows × 40 × 6        # 40 层 × topk 6
```
实测：`tokens=41 → 9600 int32 = 40 × 240` ✓；`tokens=10 → 2160 = 9 × 240` ✓

训练侧：
```python
arr = np.frombuffer(base64.b64decode(row["routed_experts"]), dtype=np.int32)
expert = arr.reshape(-1, 40, 6)   # [rows, layer, topk]
```
