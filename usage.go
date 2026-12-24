// usage.go — LLM 用量采集（eino callbacks）——**全仓唯一的 callbacks 侧记账
// 出口**：拿得到 Cached/Reasoning tokens、FinishReason、Duration、Iteration。
// 归因经 Labels（map）透传，领域键由调用方决定。
// （v0.10.12 前 obsx.Options.OnUsage 是并行的五数字出口，防重护栏跨包放在
// obsx——现护栏归位于本包，obsx 回归纯 trace，ReAct/RawModel 旁路记账统一
// 走 NewUsageHandler 注入 callbacks。）
package llm

import (
	"context"
	"github.com/cloudwego/eino/schema"
	"github.com/oekit/concurrency/async"
	"maps"
	"sync/atomic"
	"time"

	"github.com/cloudwego/eino/callbacks"
	"github.com/cloudwego/eino/components/model"

	"github.com/oagentkit/llm/obsx"
)

// UsageRecord 单次 LLM 调用的用量记录。
type UsageRecord struct {
	Model            string
	PromptTokens     int
	CachedTokens     int
	// CacheWriteTokens 本轮**写入**前缀缓存的 prompt token（eino v0.9.21 起
	// 透出 schema.PromptTokenDetails.CacheWriteTokens）：与 CachedTokens
	// （命中/读取）分列——Anthropic 类端点缓存写入单价显著高于命中，成本
	// 模型只有把两个维度分开才算得准。端点不回传时为 0。
	CacheWriteTokens int
	CompletionTokens int
	ReasoningTokens  int
	TotalTokens      int
	// Partial 失败面标记（llm#191）：true = 该记录来自失败路径的 prompt 侧估算
	// （请求已发出、provider 大概率已受理计费，但失败拿不到 usage——
	// completion 记 0）。聚合口径：PromptTokens/TotalTokens 照常入账（预算与
	// 成本对失败面不再系统性偏低），判读 completion 侧指标时应排除 Partial 记录。
	Partial      bool
	DurationMS   int64
	FinishReason string
	Iteration    int64             // 本作用域第几次 LLM 调用（1 起；无计数器为 0）
	Labels       map[string]string // 归因标签（session/case/step/agent 等，调用方自定）
}

// Sink 用量出口。
type Sink func(UsageRecord)

type labelsKey struct{}

// WithUsageLabels ctx 注入归因标签；不注入或无标签时 UsageRecord.Labels 为 nil。
//
// ⚠️ 注入即拷贝（快照语义，oagentkit/llm#68）：采集器从 ctx 读的是**注入时刻
// 的快照**——晚定型归因（如选链完成后才回填的模型名）必须**二次注入整包标签**
// （新 ctx 再传给后续调用）；只改原 map 不重注，后续记录静默退化成组件类型
// 口径（Model 填 eino RunInfo.Type），定价恒算不出价。「何时必须重注」没有
// 类型面约束，靠本注释纪律——调用方在自己的装配层用注释钉住注入点清单。
func WithUsageLabels(ctx context.Context, labels map[string]string) context.Context {
	if len(labels) == 0 {
		return ctx
	}
	// 拷贝防调用方后续修改。
	cp := make(map[string]string, len(labels))
	maps.Copy(cp, labels)
	return context.WithValue(ctx, labelsKey{}, cp)
}

func labelsFrom(ctx context.Context) map[string]string {
	m, _ := ctx.Value(labelsKey{}).(map[string]string)
	return m
}

// UsageLabelsFrom 读回 ctx 上的归因标签（WithUsageLabels 注入的快照；未注入返回 nil）。
//
// 导出给追踪出口共用（obsx.NewOTelGenerationHandler 的 GenTraceOptions.Labels）：
// 归因只有一份注入点，采账本与采 trace 必须读同一份快照——各读各的会让
// 「用量事件里的 session」与「span 里的 session」在晚定型归因（选链回填模型名）
// 之后出现分叉。返回的 map 是注入时的拷贝，调用方不得修改。
func UsageLabelsFrom(ctx context.Context) map[string]string { return labelsFrom(ctx) }

// UsageCallCounter 单作用域 LLM 调用轮次计数（原子递增）。
type UsageCallCounter struct{ n atomic.Int64 }

type counterKey struct{}

// WithCallCounter ctx 挂轮次计数器（每个 agent 运行作用域一个）。
func WithCallCounter(ctx context.Context) context.Context {
	return context.WithValue(ctx, counterKey{}, &UsageCallCounter{})
}

type startKey struct{}

// usageAccountedCtxKey 标记「本次模型调用的 token 记账已由别处负责」：
// NewUsageHandler 检测到标记即跳过发射——同一物理调用只记一次账。
//
// 两类打标方共用**同一枚**标记（llm#266：把 Client 侧的机制化防线泛化为
// 导出原语，让 agentrun 侧不再只有注释纪律）：
//   - Client 侧（llm#132）：Client 配置了任一遥测出口 OnUsage/OnUsageDetailed
//     时 generateRetry 打点——Generate 路径已记账；
//   - 外部记账方：宿主用 SkipCallbacksUsage 显式打标（如 agentrun 的
//     Config.OnUsage——流式路径由 agentrun 收流 concat 后自行回调记账）。
//
// 判据只此一处：handler 只认标记、不认「谁记的账」——两侧各写一份防重判据
// 必然漂移（这正是 llm#266 记的缺口）。
type usageAccountedCtxKey struct{}

// withClientAccounting Client 侧打标（Client 配了任一遥测出口时 Generate
// 路径已记账，llm#132）——与外部打标共用同一枚标记。
func withClientAccounting(ctx context.Context) context.Context {
	return SkipCallbacksUsage(ctx)
}

// SkipCallbacksUsage 给 ctx 打「本次调用的用量已由别处记账」的标记：
// NewUsageHandler 见到标记即**跳过发射**——同一笔用量不会被 callbacks 侧
// 再记一次（两侧不双计）。
//
// 用途（llm#266）：agentrun 的 Config.OnUsage 与本 handler 记的是**同一笔**
// 用量（流式路径下 agentrun 收流 concat 后自行回调一次），两个出口同时装配
// 即双计。此前这条防线只写在注释里（Client 侧自 llm#132 起已是机制化的 ctx
// 标记，agentrun 侧只有「择一装配」的注释纪律）——本函数把 agentrun 侧的
// 防线也变成运行期可执行的标记。
//
// 用法：把返回的 ctx 传给**同一次物理调用**。
//
//	ctx = llm.SkipCallbacksUsage(ctx)
//	msg, err := model.Generate(ctx, msgs)
//
// ⚠️ 打标即放弃 callbacks 侧记账：只在**确实**已由别处记同一笔账时打标，
// 否则该次调用的用量在 callbacks 侧（token 看板 / 成本账本）静默丢一笔。
// ⚠️ 只在同一笔上打标：一次调用里若还含别处独立记账的子调用，别在父 ctx
// 上打标（会把子调用的账一并吞掉）。
// ⚠️ 非流式 / 流式两路都生效：非流式走 OnEnd、流式走 OnEndWithStreamOutput，
// 两侧认的是同一枚标记。
func SkipCallbacksUsage(ctx context.Context) context.Context {
	return context.WithValue(ctx, usageAccountedCtxKey{}, true)
}

// usageAccounted 读「已由别处记账」标记（Client 已记账 or 外部已记账）。
func usageAccounted(ctx context.Context) bool {
	v, _ := ctx.Value(usageAccountedCtxKey{}).(bool)
	return v
}

// NewUsageHandler 构建 eino callbacks.Handler（非流式 OnEnd + 流式
// OnEndWithStreamOutput——流式分支在后台 goroutine 排空副本流后回调，
// ⚠ onRecord 可能被多 goroutine 并发调用，须并发安全（第十轮审计钉约）。
// OnEndWithStreamOutput——第八轮审计补齐：eino-ext 流式只触发后者，仅注册
// OnEnd 的 handler 在开流（agentrun v0.10.32 起默认）下一条记录都不产生，
// 静默失明。流式分支消费框架给的副本流取末个非 nil usage，末帧即汇总帧）。
// 无 TokenUsage、无 RunInfo 的调用静默跳过；Labels 缺省不阻断采集。
// 防重：Client 自身配置了任一遥测出口（OnUsage / OnUsageDetailed，llm#132 起
// 两者同口径参与防重）时（Client 记账标记已在 ctx），本 handler 对同一次物理
// 调用自动跳过——两侧不会双倍记账。⚠ Budget **不在防重面**（client.go 同款
// 口径）：Budget 是预算扣减不是遥测出口、不打标记，OnUsage + Budget + 本
// handler 三件套同时装配会把同一笔用量计两处（handler 一笔 + Budget 扣一笔）
// ——账单口径只看遥测出口则无碍，但两处都消费即翻倍。
// ⚠ agentrun 场景：Config.OnUsage 与本 handler 记同一笔——由记账方在同一次
// 物理调用的 ctx 上打 SkipCallbacksUsage 标记后，本 handler 自动跳过
// （llm#266：不再靠「择一装配」的注释纪律）；未打标仍双计。
// DurationMS 以最近一次 OnStart（即本次调用）起点起算（llm#115）：handler
// 挂在根/全局时，agent 循环每轮调用各自计时，不继承外层作用域起点。
func NewUsageHandler(onRecord Sink) callbacks.Handler {
	return callbacks.NewHandlerBuilder().
		OnStartFn(func(ctx context.Context, _ *callbacks.RunInfo, _ callbacks.CallbackInput) context.Context {
			// 起点=最近一次调用的起点（llm#115）：handler 挂在根/全局时，agent
			// ReAct 循环第 N 次模型调用的 OnStart 必须刷新起点，否则 DurationMS
			// 从根 OnStart 起算、随轮次单调虚涨（token 面板耗时观测失真）。此前
			// 的「已有起点不覆盖」防重是给装饰器链同一次调用双触发 OnStart 设计
			// 的——该场景两次几乎同时，取后者（更贴近模型实际执行）无碍；与
			// 跨调用嵌套不可同日而语，统一改为每次 OnStart 都起新起点。
			return context.WithValue(ctx, startKey{}, time.Now())
		}).
		OnEndFn(func(ctx context.Context, info *callbacks.RunInfo, output callbacks.CallbackOutput) context.Context {
			if rec, ok := usageRecordFrom(ctx, info, output); ok && onRecord != nil {
				onRecord(rec)
			}
			return ctx
		}).
		OnEndWithStreamOutputFn(func(ctx context.Context, info *callbacks.RunInfo, output *schema.StreamReader[callbacks.CallbackOutput]) context.Context {
			if onRecord == nil || usageAccounted(ctx) || info == nil || info.Type == "" {
				// 不消费也必须关副本（eino 契约：handler 副本不关整条管道泄漏）
				output.Close()
				return ctx
			}
			// **异步消费**（第九轮审计 C 级）：eino 的 handler 分发是同步的、
			// Stream() 在 OnEndWithStreamOutput 返回后才把流交给调用方——
			// 此前同步排空副本流会把真流式阻塞成「全量生成完才返回」（首分片
			// 延迟=全程生成时间，v0.10.32 起默认开流的 text_delta 全部积压）。
			// ctx/info 为只读值，goroutine 内读取安全；Iteration 为 atomic。
			// GoSafeWithContextLabeled（llm#264）：流收场 goroutine 携带
			// 请求 ctx 与任务标签——panic 归因不再退化成裸栈，可按请求/任务
			// 维度聚合。fn 收到的 ctx 就是调用方传入的那一个（值可见）。
			async.GoSafeWithContextLabeled(ctx, "llm.usage_stream", func(ctx context.Context) {
				defer output.Close()
				usage, _, finish := obsx.DrainStreamUsage(output)
				if usage == nil {
					return
				}
				// finish reason 从流末帧提取（llm#70）：length 截断在流式
				// 观测面此前恒不可见（两路不对称），截断提升重试的信号缺失
				onRecord(recordFromUsage(ctx, info, usage, finish))
			})
			return ctx
		}).
		Build()
}

// recordFromUsage 已知 usage 的记录构造（非流式/流式两路共用单源）。
func recordFromUsage(ctx context.Context, info *callbacks.RunInfo, usage *model.TokenUsage, finish string) UsageRecord {
	rec := UsageRecord{
		Model:            info.Type,
		PromptTokens:     usage.PromptTokens,
		CachedTokens:     usage.PromptTokenDetails.CachedTokens,
		CacheWriteTokens: usage.PromptTokenDetails.CacheWriteTokens,
		CompletionTokens: usage.CompletionTokens,
		ReasoningTokens:  usage.CompletionTokensDetails.ReasoningTokens,
		TotalTokens:      usage.TotalTokens,
		Labels:           labelsFrom(ctx),
	}
	// provider 只回分项、TotalTokens 缺席（DeepSeek/MiMo 等兼容端点常见）时
	// 兜底重算 prompt+completion（llm#195）：与 wrap/continue.go
	// mergeContinueMeta 的「total 重算保持自洽」同一口径——按 TotalTokens
	// 聚合的 token 看板不再因 total 缺席而恒 0（分项非 0 的静默失真）。
	if rec.TotalTokens == 0 {
		rec.TotalTokens = rec.PromptTokens + rec.CompletionTokens
	}
	if start, ok := ctx.Value(startKey{}).(time.Time); ok && !start.IsZero() {
		rec.DurationMS = time.Since(start).Milliseconds()
	}
	if c, ok := ctx.Value(counterKey{}).(*UsageCallCounter); ok {
		rec.Iteration = c.n.Add(1)
	}
	rec.FinishReason = finish
	return rec
}

// usageRecordFrom 从 OnEnd 上下文与回调输出提取用量记录。
// ok=false 表示应静默跳过（Client 已记账 / 无 RunInfo / 无真实用量）。
func usageRecordFrom(ctx context.Context, info *callbacks.RunInfo, output callbacks.CallbackOutput) (UsageRecord, bool) {
	// 已由别处记账（Client 侧任一遥测出口 OnUsage/OnUsageDetailed 配置时
	// generateRetry 打点，llm#132；或外部显式打标 SkipCallbacksUsage，
	// llm#266）→ 跳过。
	if usageAccounted(ctx) {
		return UsageRecord{}, false
	}
	// 只认带 RunInfo 的 OnEnd，否则 token 双计、iteration 虚增。
	if info == nil || info.Type == "" {
		return UsageRecord{}, false
	}
	out := model.ConvCallbackOutput(output)
	if out == nil {
		return UsageRecord{}, false
	}
	// 真实用量提取（含 compose 只透传 Message 的回退）单源 obsx.TokenUsageOf。
	usage := obsx.TokenUsageOf(out)
	if usage == nil {
		return UsageRecord{}, false
	}
	finish := ""
	if out.Message != nil && out.Message.ResponseMeta != nil {
		finish = out.Message.ResponseMeta.FinishReason
	}
	return recordFromUsage(ctx, info, usage, finish), true
}
