# xbot-cli OOM 定位与修复（2026-12-04）

> 场景：harbor + Docker 跑 16 并发 TB4.1 rollout（每 attempt 一篇 `foodstuff-beta-activity`），
> `XBOT_LLM_LOGPROBS=1 XBOT_LLM_TOP_LOGPROBS=32 XBOT_RL_DUMP=...`，容器内存上限 48 GB。
> 症状：早期批次 `Memory cgroup out of memory ... anon-rss:50133192kB` 被 kill；后续批次虽不 OOM，
> 但容器 anon 一路涨到 21 GB，`harbor` 收尾阶段 RSS 到 70 GB 且单线程 99.9% CPU 卡 40 分钟。

## 一、pprof 账本（可复现）

`curl :6060/debug/pprof/heap?debug=1`（memstats，准确）+ `curl :6060/debug/pprof/heap`
（protobuf，归因，**采样**）两条一起抓，且**必须同一时刻抓**，否则对不上。

实测（tykvkgm，导出中）：

| 项 | 值 | 说明 |
|---|---|---|
| `HeapAlloc` | 13.54 GB | 活对象 |
| pprof `-inuse_space` 合计 | 7.86 GB | 99.7% 在 `main.doExportSession` |
| └ `json.Marshal` | 4.50 GB | `bytes.growSlice` 3 GB + encodeState 1.5 GB |
| └ `sqlite.GetFullHistory` | 2.64 GB | 把整段会话历史读成 `[]ChatMessage` |
| └ `columnText` | 0.44 GB | sqlite 每列文本 |
| `HeapIdle` | 9.40 GB | GC 已回收 |
| `HeapReleased` | 0.61 GB | 真还给 OS 的只有 6.5% |
| **anon-rss** | **21.47 GB** | ≈ 13.54 + (9.40 − 0.61) ✓ 闭合 |

> ⚠️ pprof 是**采样**（默认 `MemProfileRate=512KB`），且与 memstats 是两次独立 HTTP 请求，
> `HeapAlloc`(13.54) 与 pprof 合计(7.86) 天然不等。用 `yjntftd` 做了**同一秒抓两个**的对照：
> `HeapAlloc 4.04 GB` vs pprof `3.21 GB`（79%，差额是小对象采样误差）⇒ 方法可靠。

## 二、真正的三个机制（都不是"导出一直占着"）

1. **任务进行中大量短命分配**：`TotalAlloc` 9 分钟涨 30→105 GB —— 每轮构造上下文都从 sqlite
   重读历史（`getHistoryFromWith` / `columnText`）。GC 能回收，inuse 只缓涨 751→2736 MB。
2. **收尾导出的一次性峰值**：`doExportSession` → RPC `ExportSession` →
   `sqlite.GetFullHistory`（2.6 GB）→ RPC `json.Marshal`（4.5 GB）→ client `json.Unmarshal`（2.6 GB）
   → CLI `json.MarshalIndent`（又 4.5 GB）。**同一份数据被物化 4 次**。
3. **Go 不把回收的内存还给 OS**：`HeapIdle` 3~9 GB 而 `HeapReleased` 仅 0.3~0.9 GB
   ⇒ 即使活对象归零，anon-rss 仍保持高水位。

## 三、修复（已落地）

### A. 手写流式导出（`cmd/xbot-cli/main.go::writeSessionJSON`）

⛔ **关键教训：`json.Encoder.Encode` 不是流式的。** 它内部 `e.marshal(v)` 把**整个值**序列化成
一个 `[]byte` 再一次性 `Write`（见 `$GOROOT/src/encoding/json/stream.go`）。实测 8 MB 会话：

| 实现 | 堆峰值增量 |
|---|---|
| `json.MarshalIndent(s)` | 33.9 MB |
| `json.NewEncoder(w).Encode(s)`（**伪流式**） | 59.3 MB（更差！） |
| 手写逐条 `json.MarshalIndent(msg)` + `bufio.Writer`（**真流式**） | **2.2 MB** |

实现要点：外层字段手写（含 `omitempty` 语义复刻），只有 `messages`/`records`/`iterations`
逐个元素 Marshal。**两个必须注意的语义差异**：

- `time.Time` 字段即使标 `omitempty` **也总会输出零值**（`"0001-01-01T00:00:00Z"`）——
  标准库只在 Go 1.24 的 `omitzero` 改这个语义，`omitempty` 对 struct 不生效。
- `messages` 无 `omitempty`：`nil` 输出 `null`，非 nil 输出数组。

输出与 `json.MarshalIndent` **逐字节相同**（唯一差异是末尾多一个 `\n`），由单测锁死。

### B. assistant 消息不再携带 `TokenLogprobs`（`agent/engine_run.go`）

这份数据在 `recordAssistantMsg` 之前已 append 进 `s.iterTokenLogprobs`，并由
`buildRLDumpRecord` 逐轮写进 `rl-trace*.jsonl`。留在 `s.messages` 里只是纯冗余常驻，
随轮次线性增长（80 轮 ≈ 4.6 GB），且会被 session 导出完整序列化。

`ChatMessage.TokenLogprobs` 的消费方只有两处：`protocol/session_export.go`（导出）和
`cmd/xbot-cli/main.go`（统计计数）；agent 内部只读 `iterTokenLogprobs` / `snap.TokenLogprobs`。

### C. 导出前后 `debug.FreeOSMemory()`（`cmd/xbot-cli/main.go::doExportSession`）

导出**前**先把任务期间积累的 `HeapIdle`（3~9 GB）还给 OS，给导出腾空间；导出**后**再还一次。

### 端到端效果

同一 35 MB 会话导出：**0.39 s → 0.06 s（6.5×）**，输出格式逐字节一致。

## 四、附带发现：harbor 收尾被巨大会话文件拖垮

16 个 attempt 的 `session.xbtp` 合计约 **68 GB**（最大 8.7 GB / 8.2 GB）——
全是 `TokenLogprobs`（逐 token × top32）。`harbor` 在 `Collecting main service artifacts`
阶段逐个读取这些文件，RSS 冲到 70 GB、单线程 99.9% CPU、卡 40 分钟才出最后一个 `result.json`。

⇒ 修复 B（清 `TokenLogprobs`）后，`session.xbtp` 体积会小 1~2 个数量级，这个收尾瓶颈随之消失。
**这也是 16/16 里最后 2 个 attempt 迟迟不出 `result.json` 的真实原因**（agent 本身早已成功、
`verifier` 也已写出 `reward.json`）。

## 五、验证判据（下次照抄）

1. **单测峰值有界**：构造 8 MB 会话，`writeSessionJSON` 后堆增量 < 整份 `Marshal` 的 1/4
   （实测 2.2 MB vs 33.9 MB）。
2. **mutation 自证**：改回 `MarshalIndent` 或 `json.Encoder` ⇒ 该测试必红（实测 34.5 MB / 59.3 MB）。
3. **格式契约**：输出与 `json.MarshalIndent` 逐字节比较（只允许末尾 `\n`）。
4. **端到端**：同一大会话新旧二进制 `--export-session` 计时对比 + 输出逐字节比对。
5. **memstats 账本闭合**：`anon-rss ≈ HeapAlloc + (HeapIdle − HeapReleased)`。

## 六、未修（B 类，按需再做）

任务进行中 `inuse 751→2736 MB` 的缓涨仍在，根因是**每轮从 sqlite 重读全量历史构造上下文**。
要修得动 `getHistoryFromWith` 的读取路径（增量/游标），属于较大改造，本次未做。
