# llm

模型客户端——多模型降级链/任务级预算/成本记账/分阶段模型路由/主备切换 —— oagentkit 模块矩阵 **tier 2**（集成层，依赖 tier0/tier1 + 重第三方地板）。

```
go get github.com/oagentkit/llm
```

| 包 | 职责 |
|---|---|
| `obsx` | eino callbacks 体系的 LLM 调用追踪 + token 用量采集 + 分阶段打标（自 `obs/obsx` 迁入 v0.12.0）＋ **Langfuse Public API 只读客户端**（自 `obs/langfuse` 迁入，读写同域） |
| `llm` | 模型客户端：多模型降级链、任务级预算、成本记账、分阶段路由、主备切换 |
| `port` | **窄接口层**（不依赖 eino）：`Complete(ctx, req) (string, error)` 形态的降级链 / 预算 / 成本记账 + **流式**（`CompleteStream`）+ 退避曲线单源 |
| `decision` | **判定面客户端**（非自回归判定模型，System One 协议：Jev/Laya/Kev/Clef…）：choice/score/noul 三原语 + 校准置信口径（本地算，两端同义） + mock/预热 |
| `wrap` | 调用包装与限流适配 |
| `llmtest` | 模型层契约测试套件（eino 侧脚本化桩：**延迟注入** `Resp.Delay` / **分段流** `Resp.Deltas` / 流中途错误 `Resp.ErrAfter`） |

## 兼容层 `llm/llm`：已删除（v0.22.0）

历史 import 路径 `github.com/oagentkit/llm/llm` 的过渡期镜像（v0.18.0 起）
**已随 v0.22.0 删除**（BREAKING CHANGE，见 CHANGELOG v0.22.0）。
v0.7.0 ~ v0.8.0 期间把本仓钉进 `go.mod` 的存量下游，升级 v0.22.0+ 时把

```go
import "github.com/oagentkit/llm/llm"   // ❌ 已删除
```

改成

```go
import "github.com/oagentkit/llm"       // ✅ 根包（符号同名，调用点零改动）
```

即可——兼容层只是镜像根包（type alias + var 转发），迁移只动 import 行。
矩阵账本（`modules.json` 的 `retiringPackages`）已登记 removal。

同时删除的还有三个已废弃 API（迁移表见 CHANGELOG v0.22.0）：
`PriceOf` / `PriceOfMatched`（→ `PriceTable.Lookup` / `LookupPrice`）、
`port.CostTracker.Record`（→ `RecordPriced` / `RecordAuto`）。


## 定位

**tier 2** — 集成层，依赖 tier0/tier1 + 重第三方地板。

- 本仓依赖的矩阵内仓：`textx`。
  （`obsx` 已于 v0.12.0 从 `obs/obsx` 迁入本仓，Langfuse 只读客户端已随
  `obs/langfuse` 迁入同一包 ⇒ **`obs` 整仓不再是本仓的依赖面**。）

## 窄接口层（`port`）：不引 eino 的那一半

本仓的对外能力原先都长在 eino 的类型上（`model.BaseChatModel` / `schema.Message`）。
非 eino 生态的宿主想接一个**单方法**窄接口时，只能自己重写：拼请求体、解析响应、
判错误码、算超时——代价不只是代码量，还有**边界易错**（HTTP 状态码判错就静默把失败当成功）。

`port` 包把这些收在一处，**不引入 eino**（`go list -deps ./port` 可验证）：

```go
// 宿主实现一个方法即可接进本仓的降级链
type Completer interface {
    Complete(ctx context.Context, req port.Request) (string, error)
}

chain := port.NewChain(
    port.WithCompleter("gpt-4o", myCompleter),   // 先注册者优先
    port.WithCompleter("deepseek-chat", backup),  // 失败切下一环
    port.WithBudget(port.NewBudget(100000)),     // 预算耗尽 → 调用前拦下
    port.WithTracker(port.NewCostTracker()),     // 按价表计价并记账
)
out, err := chain.Complete(ctx, port.Request{Prompt: "…", Stage: "R1"})
```

**降级链 / 任务级预算 / 成本记账在窄接口路径上真的生效**（不是只把请求转发出去）：
预算判定在**调用前**（事后扣减等于没有预算）、失败按错误分类重试或切链、
成本按内建价表记账（价表未收录的模型记为「未定价」，**不记 0**）。
本包还提供 `ClassifyStatus`（按 HTTP 状态码判可重试），免得每个宿主各写一遍、各判错一遍。

### 流式：`CompleteStream`（同一条链，同一套治理）

宿主实现了可选扩展接口 `port.StreamCompleter` 即可接进流式路径，
`chain.CompleteStream(ctx, req)` 返回一条增量通道（`port.Delta{Text, Err}`）：

```go
type StreamCompleter interface {
    port.Completer
    CompleteStream(ctx context.Context, req port.Request) (<-chan port.Delta, error)
}
```

流式路径的三条语义是**钉死**的（不留给实现各自发挥）：

- **降级只发生在建流前**：流一旦建立并吐过增量，失败不再切下一环——消费方已经
  看到半截输出，静默换一环会把两段内容拼在一起；
- **预算判定仍在调用前**、**熔断记账在流收尾时**发生（建流成功 ≠ 调用成功）；
- 终态错误以 `Delta{Err}` 交出：**已收增量保持可见**（半截输出不该被吞掉）。

消费方必须**排空通道**或**取消 ctx**（链的转发协程读到源通道关闭为止）。

### 退避曲线：一条曲线，两条路径

退避曲线实现下沉在 `port.BackoffCurve`（**不依赖 eino 的位置**）：
根包 `Client` / 模型级限流退避装饰器 / 窄接口链 `port.Chain` **共用同一份**
（抖动 + 限流档最小等待地板 + 服务端 `Retry-After` 采信）。
此前只有根包那条路径有抖动与 `Retry-After` 采信，窄接口链带着自己的一份确定性
倍增——并行任务共享窄接口链时 429 重试整队同步重撞。

### 怎么选

| 场景 | 用哪条路径 |
|---|---|
| 已在 eino 生态：要 ToolCall / 多模态 / 流式 / JSON 解析进 struct | 根包 `llm.NewClient` / `llm.NewResilient`（能力更全） |
| 不在 eino 生态：只要「一句话进、一句话出」，或不想把 eino 带进依赖图 | `port` 包：宿主实现 `Completer`（要流式再加 `StreamCompleter`），本包管降级/预算/成本 |

两条路径**共用同一份**预算 / 成本 / 价表实现（`llm.CostTracker` 与 `port.CostTracker`
是**同一个类型**），不会出现两套算账；**退避曲线**同样共用一份
（`port.BackoffCurve`），不会出现两套退避。

### 验证你的 Completer 合规

1. 实现 `port.Completer` 接口，写一个 `conformance.Factory` 按 `Behavior` 构造你的 Completer。
2. 测试里调 `conformance.Run(t, yourFactory)`——7 个子测试钉住降级/预算/分类/哨兵语义。
3. 支持流式的话，再调 `conformance.RunStream(t, yourStreamFactory)`——11 个流式子测试
   （非流式七条的流式形态 + 增量可见性 / 中途错误不静默切环 / ctx cancel 收场）。
4. 全绿即合规；有红即违反契约（仓内 `conformance.NewFakeFactory()` /
   `conformance.NewFakeStreamFactory()` 是正对照参照，`NewBadFactory()` /
   `NewBadStreamFactory()` 是负对照——它们必须被判红）。

## Langfuse 读端：把 trace 拉回来做观测报告

`obsx` 此前只有**写/发射端**（`NewOTelGenerationHandler` 把每次 LLM 调用产成
OTel generation span，宿主把 exporter 指向 Langfuse / Jaeger）。
读端（Langfuse Public API 只读客户端）自 `obs/langfuse` 迁入同一包 ⇒ **读写同域**：
「Langfuse 上有什么、是谁写进去的」一处能答全。

```go
c := obsx.NewClient("https://lf.example.com", pk, sk)   // BasicAuth pk:sk
batch, err := c.FetchBatch(ctx, obsx.Query{
    Limit: 100, Name: "agent", Tags: []string{"prod"},
})
// batch.Traces[i].Observations[j].UsageTokens() / .UsageCost()
```

- **降级语义**：单条详情失败（trace 被删的 404 这类）计 `batch.Skipped`、
  不弃整批；**整体 ctx 取消/超时则上抛**（调用方 ctx 真的已死才判整体档——
  net/http client 自身超时与整体 ctx 超时在 `errors.Is` 下不可分）。
- **符号名与原 `obs/langfuse` 逐字一致** ⇒ 迁移只动 import 行，调用点零改动：
  `github.com/oagentkit/obs/langfuse` → `github.com/oagentkit/llm/obsx`。
- **依赖**：只用 `oekit/pkg`（httpjson）与 `oekit/concurrency`（fanout）——
  本仓 go.mod 早已具备，下游**不需要新增任何模块依赖**（`go mod tidy` 无漂移）。

## 外部依赖地板

- `github.com/cloudwego/eino`
- `github.com/meguminnnnnnnnn/go-openai`
- `github.com/cloudwego/eino-ext/components/model/openai`
- `golang.org/x/time`

## 成本与定价

`llm` 自带**内建模型价表**，成本核算不必由每个下游各自维护一张表。

```go
tracker := llm.NewCostTracker()            // 用内建价表
tracker.RecordAuto("gpt-4o", "R1", 1200, 300)
```

**单位统一为「美元 / 每 100 万 token」**（`Price.InputPerM` / `OutputPerM`）。
历史上的 `Provider.CostPer1KTokens()` 与 `CostTracker.Record` 的 `costPer1K` 参数
是「每 1K」，两套单位并存容易错账一个数量级，故新 API 全部收敛到每 1M，
旧入口保留但标记 `Deprecated`。

### 查价与归一化

`PriceTable.Lookup` 按下列顺序取候选，命中即返回（命中方式对外可见，
见 `PriceLookup.Kind`）：

1. 原名精确命中；
2. 去掉**部署前缀**（取最后一个 `/` 之后）：`openai/gpt-4o` → `gpt-4o`；
3. 去掉**日期后缀**：`mimo-v2.5-pro-20250101` → `mimo-v2.5-pro`、
   `gpt-4o-2024-08-06` → `gpt-4o`。

**不做「最长前缀回落」**：那会把同主干异价 SKU 静默定价错（表里有 `gpt-4o` 时，
`gpt-4o-mini` 会按 gpt-4o 计费）。「静默算错」比「显式未知」更危险。

### 覆盖

```go
table := llm.NewPriceTable(map[string]llm.Price{
    "gpt-4o": {InputPerM: 1.25, OutputPerM: 3.5}, // 企业折扣价
})
tracker := llm.NewCostTrackerWithTable(table)
```

覆盖优先于内建价。契约价、代理加价、人民币计价合同的折算价，都走这条路径。
`Provider` 也可以实现 `llm.PricedProvider`（`ModelPricing() (Price, bool)`）显式给价，
它同样优先于价表。

### 「价格未知」不记 0

查不到价格时，**记录不会被丢掉，也不会被记成「成本 0 的正常调用」**：

- `CostRecord.PriceStatus` 取 `PriceUnpriced`（`CostUSD` 的 0 是占位，不是「免费」）；
- `CostTracker.Unpriced()` / `UnpricedCount()` 列出是哪些调用没计价；
- `ModelSummary.UnpricedCalls` 让汇总层也能区分：
  `TotalCostUSD == 0 && UnpricedCalls == 0` 才是真免费，
  `TotalCostUSD == 0 && UnpricedCalls > 0` 是**成本口径不完整**。

需要「查不到就硬失败」的出账链路用 `llm.LookupPriceStrict`（返回 `llm.ErrPriceUnknown`）。

### ⚠️ 价目表是参考价

内建价表是 **2026-10-20 采集的官方 list price 快照**：

- **厂商随时调价，本表必然滞后于厂商公告**——它不是权威报价；
- 同一模型在不同渠道（官方 / 代理 / 云托管）价格不同，缓存命中、批量、区域定价另算；
- 只收录**厂商以美元公布**的模型；人民币计价与阶梯计价的（通义/百炼等）不收——
  换算汇率会漂、阶梯价也无法用单一「每 1M 常数」表达，硬折算等于给出一个
  看起来精确的错误数字。这类模型请用覆盖。

## 与 oekit 的关系

本矩阵（oagentkit，Agent/LLM 编排工具链）**依赖** oekit（Open Easy Kit，Go 微服务工具链）：
`oekit/pkg` / `oekit/concurrency` / `oekit/logx` 等。oekit 是另一套独立矩阵，不是子品牌。

## 开发

```bash
go test ./... -race
go vet ./...
gofmt -l .
```

规范见 [AGENTS.md](AGENTS.md)。

## License

MIT
- **降级链的每一跳都必须记录原因**（成本/限流/超时/内容策略），不得静默换模型。
- **预算判定必须在调用前**，不能事后扣减 —— 事后扣减等于没有预算。
- **panic 不能只转成 error。** `RunSafe*` 系列属于 `github.com/oekit/concurrency/async`，
  会把 panic 收进全局 `async.PanicHandler`（默认 `log.Printf`，进程入口可调
  `async.SetPanicHandler` 换成结构化日志），并以 `async.PanicError` 哨兵类型返回。
  本仓只用 `async.GoSafe` 系列，不在库内暴露 panic 处理注入点。
  要拿回结构化上下文，自己在 `recover` 分支里转成 `errors.Wrap`。