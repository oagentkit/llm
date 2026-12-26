// 上下文窗口治理（对标 ZCode compact/microcompact + context-usage-breakdown）：
// BaseChatModel 装饰器，发送前输入自守恒，四级递进——
//
//	L1 microcompact：更早的工具结果内容置换占位（保最近 KeepRecentGroups 轮不动；
//	  只替换内容、不动消息条数与 tool_call/tool_result 配对，语法安全）；
//	  清理量不足 minClearSavings 时放弃（不值得损失信息）；
//	L2 截最长 user 消息（与 llm.Client.fitInput 同策略，TruncNote 留痕）；
//	L3 病理态兜底：迭代截最大工具结果直至入窗；
//	L4 组丢弃兜底（#200）：ToolCalls 主导的超限（参数 JSON 占大头、正文无可裁）
//	  ——参数 JSON 不可截断（截断的调用不可重放，协议完整性优先），整组丢弃
//	  最早的非保护工具轮（assistant + 其配对结果）换一条注记，配对一致。
//
// 触发线与估算口径对齐 llm fitInput：rune 计数，limit=(窗口-输出预留)×3/2×0.9（CJK 感知）。
// 真实 usage 校准（对标 ZCode tokenSource=provider_usage）——**实例内响应
// 直采**（v0.12.0 起单源）：Generate/Stream 的响应 usage 与本次实发 rune 数
// 在同一次调用内配对，写入 FitModel 实例校准槽；tokens/char 系数系统性偏低
// 的模型（中文为主）自动收紧有效预算。无全局注册表、无外部回灌 API——
// 响应就在手里，配对天然同源同调用同模型（第八轮审计定案）。
// 观测：每次拟合结果经 OnFit 上报（passthrough 应占绝对多数），上下文构成
// 分解经 OnBreakdown 按 role 分桶上报，接入方自行接 Prometheus/日志。
package wrap

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"unicode/utf8"

	"github.com/cloudwego/eino/components"
	einomodel "github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"

	"github.com/oagentkit/llm"
	"github.com/oagentkit/llm/internal/fitkit"
	"github.com/oagentkit/textx/textutil"
	"github.com/oekit/concurrency/async"
)

// ---------- 拟合内核（纯函数，不改调用方切片与消息） ----------

const (
	// minClearSavings 清理量门槛（256 token 当量，口径 1 token≈2 rune）：
	// 不值得损失信息的清理不做。
	minClearSavings = 256 * 2
	// toolPlaceholder 被清理工具结果的占位文案（固定短文案，可测试可预期）。
	toolPlaceholder = "[旧工具结果内容已清理：microcompact]"
)

// phRunes 占位符 rune 长度（L1/L3 的「置换后必须变小」守卫基准——字节口径的
// len(toolPlaceholder) 是 46，与 rune 口径混用会漏放 25~46 rune 的小结果）。
var phRunes = utf8.RuneCountInString(toolPlaceholder)

// groupNoteRunes 组丢弃注记的 rune 长度（L4 的「丢弃后必须变小」守卫基准）。
var groupNoteRunes = utf8.RuneCountInString(fitkit.GroupDropNote)

// FitAction 拟合动作（观测标签；passthrough 应占绝对多数）。
type FitAction string

const (
	FitPass       FitAction = "passthrough"  // 未触发
	FitMicro      FitAction = "microcompact" // 仅 L1
	FitTruncated  FitAction = "truncated"    // L2/L3（无 L1 或 L1 不足）
	FitMicroTrunc FitAction = "micro+trunc"  // L1+L2/L3
	// L4 组丢弃档（#200）与既有档的组合（新增标签，观测面只增不改）。
	FitDropped        FitAction = "dropped"              // 仅 L4
	FitMicroDropped   FitAction = "microcompact+dropped" // L1+L4
	FitTruncDropped   FitAction = "trunc+dropped"        // L2/L3+L4
	FitMicroTruncDrop FitAction = "micro+trunc+dropped"  // L1+L2/L3+L4
)

// FitResult 拟合结果（rune 口径）。
type FitResult struct {
	Action  FitAction
	Before  int // 拟合前总 rune
	After   int
	Limit   int // 生效字符预算
	Cleared int // L1 清理的工具结果条数
	Dropped int // L4 丢弃的工具轮组数（#200）
}

// FitMessages 两级拟合纯内核。limitChars ≤0 或未超限时原样返回（同一切片，
// 不复制——零开销直通路径）。
func FitMessages(msgs []*schema.Message, limitChars int) ([]*schema.Message, FitResult) {
	res := FitResult{Action: FitPass}
	if limitChars <= 0 || len(msgs) == 0 {
		return msgs, res
	}
	res.Limit = limitChars
	total := runeTotal(msgs)
	res.Before = total
	if total <= limitChars {
		res.After = total
		return msgs, res
	}

	// L1 microcompact（轮次组粒度）：按 assistant 轮分组，更早轮的
	// 工具结果清内容（保最近 fitkit.KeepRecentGroups 轮）；错误/提醒结果
	// 保护不清理。组内 assistant 本体不参与内容置换（它是调用发起方，置换
	// 正文会破坏语义；组丢弃才整组处理，见 L4）。
	// sizes 缓存整趟消息的 rune 数，免每层重复 len([]rune()) 分配（热路径）。
	out := copyMsgs(msgs)
	sizes := msgRunes(out)
	saved, cleared := 0, 0
	groups := fitkit.ToolGroups(out)
	if len(groups) > fitkit.KeepRecentGroups {
		for _, g := range groups[:len(groups)-fitkit.KeepRecentGroups] {
			for _, i := range g {
				if out[i].Role != schema.Tool {
					continue
				}
				l := sizes[i]
				if l <= phRunes || fitkit.IsProtectedResult(out[i].Content) {
					continue
				}
				cloned := *out[i] // 消息结构克隆替换：浅拷贝切片仍共享元素指针，直改会污染调用方
				cloned.Content = toolPlaceholder
				nl := llm.MsgRuneCount(&cloned) // 与计量单源同口径（含 ToolCalls/多模态，llm#308）
				if nl >= l {
					continue // 置换后不缩小（体量在不可截字段）：跳过，不记幽灵节省
				}
				out[i] = &cloned
				sizes[i] = nl
				saved += l - nl
				cleared++
			}
		}
	}
	// 清理量不足则放弃 L1（不值得损失信息）；无论走否，out 自此都是私有副本，
	// 后续 L2/L3 的写入不会污染调用方切片。
	if saved >= minClearSavings {
		total -= saved
		res.Cleared = cleared
	} else {
		out = copyMsgs(msgs)
		sizes = msgRunes(out)
	}

	// L2 截最长 user 消息（llm fitInput 同款：保头尾，TruncNote 留痕）
	truncated := false
	if total > limitChars {
		longest := -1
		for i, m := range out {
			if m.Role == schema.User && (longest < 0 || sizes[i] > sizes[longest]) {
				longest = i
			}
		}
		if longest >= 0 {
			l := sizes[longest]
			// 注记余量 32：llm fitInput 的 keep 不扣注记开销（截完仍略超限），
			// 本处两级递进需 L2 后真正入窗，否则 L3 会被这 ~20 rune 噪声无谓触发
			keep := max(limitChars-(total-l)-32, 0)
			if keep < l {
				// 截可计费文本体（Content + 多模态文本部件）并按 MsgRuneCount
				// 回冲整条消息（llm#308）：只截 Content 却按整条消息冲账会产生
				// 幽灵节省（报告已入窗、实发仍超限甚至变大）。
				cloned := truncUserBody(out[longest], keep)
				nl := llm.MsgRuneCount(cloned)
				if nl < l { // 真实变小才应用；截不动（体量在不可截字段）交 L3/L4/如实报告
					total -= l - nl
					sizes[longest] = nl
					out[longest] = cloned
					truncated = true
				}
			}
		}
	}

	// L3 病理态兜底：迭代截最大（非保护）工具结果直至入窗（或无工具结果可截）。
	// 保护语义全级别一致：错误/提醒结果不参与截断——极端情形宁可超限报错，
	// 也不丢模型自纠依据。
	skipL3 := make([]bool, len(out))
	for total > limitChars {
		big := -1
		for i, m := range out {
			// 置换后必须变小（第八轮审计 C 级修复）：≤ 占位符长度的候选置换后
			// 不缩反涨，选中即零进展死循环——小结果（"OK"/"done"级）不参与 L3
			if skipL3[i] || m.Role != schema.Tool || fitkit.IsProtectedResult(m.Content) || sizes[i] <= phRunes {
				continue
			}
			if big < 0 || sizes[i] > sizes[big] {
				big = i
			}
		}
		if big < 0 {
			break
		}
		l := sizes[big]
		keep := l - (total - limitChars) - 64 // 64：截断注记余量
		cloned := *out[big]
		if keep <= 0 {
			cloned.Content = toolPlaceholder
		} else {
			cloned.Content = textutil.TruncWithNote(out[big].Content, keep, textutil.FitInputNote)
		}
		nl := llm.MsgRuneCount(&cloned) // 与计量单源同口径（llm#308）
		if nl >= l {
			skipL3[big] = true // 截不动（体量在不可截字段）：换下一候选，防死循环
			continue
		}
		total -= l - nl
		sizes[big] = nl
		out[big] = &cloned
		truncated = true
	}

	// L4 组丢弃兜底（#200）：正文裁尽仍超限的 ToolCalls 主导形态——参数 JSON
	// 不可截断（截断的调用不可重放，协议完整性优先），整组丢弃最早的非保护
	// 工具轮（assistant + 其配对结果）换一条注记：tool_call/tool_result 配对
	// 一致性由「组粒度移除」保持，注记留痕可审计。保护语义同全级别：组内任
	// 一成员携带提醒信封/tool-error 即跳过（模型自纠依据不丢）。
	dropped := 0
	for total > limitChars {
		gs := fitkit.ToolGroups(out)
		if len(gs) <= fitkit.KeepRecentGroups {
			break
		}
		picked := false
		for _, g := range gs[:len(gs)-fitkit.KeepRecentGroups] {
			if fitkit.GroupProtected(out, g) {
				continue
			}
			gsum := 0
			for _, i := range g {
				gsum += sizes[i]
			}
			if gsum <= groupNoteRunes {
				continue // 丢弃后不缩反涨：跳过，试下一组
			}
			ann := &schema.Message{Role: schema.Assistant, Content: fitkit.GroupDropNote}
			rebuilt := make([]*schema.Message, 0, len(out)-len(g)+1)
			last := g[len(g)-1]
			rebuilt = append(rebuilt, out[:g[0]]...)
			rebuilt = append(rebuilt, ann)
			rebuilt = append(rebuilt, out[last+1:]...)
			out = rebuilt
			sizes = msgRunes(out)
			total = runeTotal(out)
			dropped++
			picked = true
			break // 下标已重排，重新分组再选
		}
		if !picked {
			break
		}
	}
	// 仍超限：相邻丢弃注记合并为一条汇总注记（#200）——注记自身占位在丢弃
	// 轮多时会吃满剩余预算（15×41 rune ≈ 一轮中等参数），合并是纯汇总。
	if total > limitChars {
		if coalesced, saved := fitkit.CoalesceDropNotes(out); saved > 0 {
			out = coalesced
			total -= saved
		}
	}
	res.After = total
	res.Dropped = dropped
	// truncated 只由 L2/L3 置位、dropped 只由 L4 计数，标签按真实发生面组合。
	switch {
	case res.Cleared > 0 && truncated && dropped > 0:
		res.Action = FitMicroTruncDrop
	case res.Cleared > 0 && dropped > 0:
		res.Action = FitMicroDropped
	case truncated && dropped > 0:
		res.Action = FitTruncDropped
	case dropped > 0:
		res.Action = FitDropped
	case res.Cleared > 0 && !truncated:
		res.Action = FitMicro
	case res.Cleared > 0:
		res.Action = FitMicroTrunc
	case truncated:
		res.Action = FitTruncated
	default:
		res.Action = FitPass // 超限但无可裁对象（无 user 无工具结果），尽力直通
	}
	return out, res
}

// truncUserBody 截断 user 消息的可计费文本体（Content + 三组多模态文本部件）
// 到 keep rune 内（llm#308）：Content 优先，剩余预算依次给文本部件；被截处
// 用 TruncWithNote 留痕，预算耗尽后的后续部件文本清空（保留非文本部件壳）。
// 与 llm.MsgRuneCount 同字段面——调用方用 MsgRuneCount(&cloned) 回冲 total，
// 不再拿 Content 的 rune 数冒充整条消息尺寸。
func truncUserBody(m *schema.Message, keep int) *schema.Message {
	cloned := *m
	remaining := keep
	noted := false
	if c := utf8.RuneCountInString(cloned.Content); c > 0 {
		if c > remaining {
			cloned.Content = "\n" + textutil.TruncWithNote(cloned.Content, remaining, textutil.FitInputNote)
			remaining = 0
			noted = true
		} else {
			remaining -= c
		}
	}
	if len(cloned.MultiContent) > 0 {
		// 克隆部件切片（不污染调用方）；MultiContent 的部件类型已废弃，
		// 不显式命名、直接按字段截断。
		cloned.MultiContent = append(cloned.MultiContent[:0:0], cloned.MultiContent...)
		for i := range cloned.MultiContent {
			tp := &cloned.MultiContent[i].Text
			if *tp == "" {
				continue
			}
			n := utf8.RuneCountInString(*tp)
			if n <= remaining {
				remaining -= n
				continue
			}
			if !noted {
				*tp = textutil.TruncWithNote(*tp, max(remaining, 0), textutil.FitInputNote)
				noted = true
				remaining = 0
				continue
			}
			*tp = ""
		}
	}
	cloned.UserInputMultiContent, remaining, noted = truncPartTexts(cloned.UserInputMultiContent,
		func(p *schema.MessageInputPart) *string { return &p.Text }, remaining, noted)
	cloned.AssistantGenMultiContent, _, _ = truncPartTexts(cloned.AssistantGenMultiContent,
		func(p *schema.MessageOutputPart) *string { return &p.Text }, remaining, noted)
	return &cloned
}

// truncPartTexts 按剩余预算截断一组多模态部件的文本字段，返回克隆切片、
// 剩余预算与是否已写过留痕注记（整条消息只写一次注记；预算耗尽后的文本清空）。
func truncPartTexts[T any](parts []T, text func(*T) *string, budget int, noted bool) ([]T, int, bool) {
	if len(parts) == 0 {
		return parts, budget, noted
	}
	out := append([]T(nil), parts...)
	for i := range out {
		tp := text(&out[i])
		if tp == nil || *tp == "" {
			continue
		}
		n := utf8.RuneCountInString(*tp)
		if n <= budget {
			budget -= n
			continue
		}
		if !noted {
			*tp = textutil.TruncWithNote(*tp, max(budget, 0), textutil.FitInputNote)
			noted = true
			budget = 0
			continue
		}
		*tp = ""
	}
	return out, budget, noted
}

// runeTotal/msgRunes 的计量单源 = llm.MsgRuneCount（llm#187）：Content 之外，
// ToolCalls（工具名+参数 JSON）与三组多模态文本部件同样计入——此前只数
// Content，tool-heavy 会话的总量系统性低估、「未超限」误判直通。L3 病理兜底
// 的候选/截断仍只动正文（ToolCalls 参数 JSON 不改写，协议配对完整性优先）。
func runeTotal(msgs []*schema.Message) int {
	return llm.MsgsRuneCount(msgs)
}

// msgRunes 一次扫描得到每条消息的 rune 数（FitMessages 多层共享，免重复分配）。
func msgRunes(msgs []*schema.Message) []int {
	sizes := make([]int, len(msgs))
	for i, m := range msgs {
		sizes[i] = llm.MsgRuneCount(m)
	}
	return sizes
}

// copyMsgs 浅拷贝切片（元素指针复用；修改内容时另行克隆消息结构）。
func copyMsgs(msgs []*schema.Message) []*schema.Message {
	out := make([]*schema.Message, len(msgs))
	copy(out, msgs)
	return out
}

// ---------- BaseChatModel 装饰器 ----------

// FitModel 输入自守恒装饰器：Generate/Stream 前做两级拟合，窗口 ≤0 时直通。
//
// 校准槽是**实例内可变状态**（llm#262）：calibMu/calibUsage/calibChars 挂在
// 实例上，mutex 保护，同实例并发下 last-writer-wins（恒为某个完整配对，无错位）。
// 校准样本来自**响应直采**（usage × 本次实发 rune，同一次调用内配对）——
// **没有包级注册表、也没有外部回灌 API**；此前「无可变状态（校准在包级注册表）」
// 的注释是 v0.12.0 校准收编前的旧世界残留，与文件头 doc、字段实现三处相悖，
// 会让消费方误以为拷贝/共享无并发代价。
//
// 跨任务共享口径：不同实例互不串槽（不同 Stage/模型的装饰各一份）；同一实例
// 跨任务共享时校准样本互相覆盖（last-writer-wins）——需要稳定系数请按
// Stage/模型各建一个实例。WithTools 派生**不继承**校准槽（派生实例的校准从
// 自身响应重新采样）。
type FitModel struct {
	einomodel.BaseChatModel
	Stage     string
	ModelName string
	// calibMu/calibUsage/calibChars 实例内校准槽（响应直采，最近一次
	// (promptTokens, 实发 rune) 原子配对——每实例一份：不同 Stage/模型的
	// 装饰互不串槽；同实例并发下 last-writer-wins 恒为某个完整配对，无错位）
	calibMu      sync.Mutex
	calibUsage   int
	calibChars   int
	WindowTokens int // 模型上下文窗口（token）；≤0 = 直通
	MaxOutput    int // 输出预留（token）；≤0 = 窗口/20
	// OnFit 拟合事件回调（nil 安全；仅非 passthrough 触发）。
	OnFit func(stage string, res FitResult)
	// OnBreakdown 上下文构成分解回调（nil 安全）：每次发送按 role 分桶累计
	// 本次输入量（rune）——回答「token 花在哪」。接入方自行接指标系统。
	OnBreakdown func(stage string, byRole map[string]int)
}

var _ einomodel.ToolCallingChatModel = (*FitModel)(nil)

// IsCallbacksEnabled 实现 eino components.Checker（oagentkit/llm#86）：
// 转发内层模型的判定。装饰器自身不发回调——回调全部由内层模型自燃；
// 不透传时 compose 认为组件「不会自己发回调」，在节点外再注入一轮
// OnStart/OnEnd，一次调用产出两条 usage 记录（预算/成本双计）。
func (f *FitModel) IsCallbacksEnabled() bool {
	return components.IsCallbacksEnabled(f.BaseChatModel)
}

var _ components.Checker = (*FitModel)(nil)

// NewFitModel 包装 inner；WindowTokens ≤0 时保持直通（不改行为）。
func NewFitModel(inner einomodel.BaseChatModel, stage, modelName string, windowTokens, maxOutputTokens int, onFit func(string, FitResult)) *FitModel {
	return &FitModel{
		BaseChatModel: inner,
		Stage:         stage,
		ModelName:     modelName,
		WindowTokens:  windowTokens,
		MaxOutput:     maxOutputTokens,
		OnFit:         onFit,
	}
}

func (f *FitModel) Generate(ctx context.Context, input []*schema.Message, opts ...einomodel.Option) (*schema.Message, error) {
	fitted, sent := f.fit(input)
	msg, err := f.BaseChatModel.Generate(ctx, fitted, opts...)
	if err == nil && msg != nil && msg.ResponseMeta != nil && msg.ResponseMeta.Usage != nil {
		f.calibRecord(msg.ResponseMeta.Usage.PromptTokens, sent)
	}
	return msg, err
}

func (f *FitModel) Stream(ctx context.Context, input []*schema.Message, opts ...einomodel.Option) (*schema.StreamReader[*schema.Message], error) {
	fitted, sent := f.fit(input)
	sr, err := f.BaseChatModel.Stream(ctx, fitted, opts...)
	if err != nil {
		return nil, err
	}
	return f.observeUsage(ctx, sr, sent), nil
}

// observeUsage 流包装：携带 usage 的分片与本次实发 rune 数原子配对回灌
// （eino-ext 流式恒 IncludeUsage，usage 尾帧物化为带 ResponseMeta 的 chunk）。
// 消费方提前收流时透传关闭（Send 返回 closed 即消费者已 Close），防内层泄漏。
func (f *FitModel) observeUsage(ctx context.Context, sr *schema.StreamReader[*schema.Message], sent int) *schema.StreamReader[*schema.Message] {
	out, w := schema.Pipe[*schema.Message](1)
	// GoSafeWithContextLabeled（llm#264）：流收场 goroutine 携带请求 ctx 与
	// 任务标签——panic 归因可按请求/任务聚合，不再退化成裸栈。
	async.GoSafeWithContextLabeled(ctx, "wrap.fit_stream", func(context.Context) {
		for {
			chunk, err := sr.Recv()
			if err != nil {
				if errors.Is(err, io.EOF) {
					// eino 契约：reader 必须恰好 Close 一次——**EOF 后也必须
					// Close**（schema/stream.go：「the reader must be closed
					// exactly once (whether the loop finishes normally or exits
					// early)」）。此前正常 EOF 直接 return 不关内层：内层流若经
					// Copy 扇出（eino callbacks/ADK 的分发形态），子流不 Close 则
					// 父流 closedNum 永不收口，副本链分片滞留到所有消费者退出
					// （oagentkit/llm#80）。先关内层再关外层（w.Close 的 EOF 语义
					// 建立 happens-before）：消费方见到 EOF 即可确定内层已收口。
					// 注：Close 不幂等（裸 Pipe 流 double-close 会 panic），故不用
					// defer 兜底——每条退出路径恰好关一次。
					sr.Close()
					w.Close()
					return
				}
				_ = w.Send(nil, err)
				sr.Close() // eino 契约：Recv 出错不内部关流（第九轮审计），须显式 Close
				return
			}
			if chunk.ResponseMeta != nil && chunk.ResponseMeta.Usage != nil {
				f.calibRecord(chunk.ResponseMeta.Usage.PromptTokens, sent)
			}
			// Send 返回 closed（true=消费端已提前 Close，false=投递成功）。
			// 此前判反（!Send 在投递成功时 return 且不关外层 w）：只透传首块、
			// 外层永无 EOF，消费方第二帧起挂死——因无测试消费过 FitModel 流
			// 输出而潜伏（修 #80 补契约测试时暴露）。
			if w.Send(chunk, nil) {
				sr.Close()
				return
			}
		}
	})
	return out
}

// WithTools 工具绑定透传：绑定产物再包一层 FitModel——ReAct 绑定工具后拟合不失效。
func (f *FitModel) WithTools(tools []*schema.ToolInfo) (einomodel.ToolCallingChatModel, error) {
	bound, ok := f.BaseChatModel.(einomodel.ToolCallingChatModel)
	if !ok {
		return nil, fmt.Errorf("wrap: fit 内层模型不支持工具绑定 stage=%s type=%T", f.Stage, f.BaseChatModel)
	}
	nb, err := bound.WithTools(tools)
	if err != nil {
		return nil, err
	}
	// 逐字段构造（sync.Mutex 不可拷贝——WithTools 的装饰再包装路径）
	return &FitModel{
		BaseChatModel: nb,
		Stage:         f.Stage,
		ModelName:     f.ModelName,
		WindowTokens:  f.WindowTokens,
		MaxOutput:     f.MaxOutput,
		OnFit:         f.OnFit,
		OnBreakdown:   f.OnBreakdown,
		// calib 槽不继承：新绑定是独立装饰实例，校准从自身响应重新采样
	}, nil
}

// calibRecord 实例校准槽记录（响应直采路径调用）。
func (f *FitModel) calibRecord(promptTokens, sentChars int) {
	if promptTokens <= 0 || sentChars <= 0 {
		return
	}
	f.calibMu.Lock()
	f.calibUsage, f.calibChars = promptTokens, sentChars
	f.calibMu.Unlock()
}

// calibPerChar 本实例最近一次可配对的真实估算系数（tokens/rune）；样本不足
// 或系数异常（<0.02 或 >4，脏样本）返回 0——防止单次异常响应带偏预算。
func (f *FitModel) calibPerChar() float64 {
	f.calibMu.Lock()
	defer f.calibMu.Unlock()
	if f.calibUsage <= 0 || f.calibChars <= 0 {
		return 0
	}
	fc := float64(f.calibUsage) / float64(f.calibChars)
	if fc < 0.02 || fc > 4 {
		return 0
	}
	return fc
}

// fit 发送前拟合：有效预算 = (窗口-输出预留)×2×0.9（口径同 llm fitInput），
// 真实 usage 校准系数只紧不松（响应直采，见 Generate/observeUsage）。返回
// 拟合后消息与实发 rune 总量——配对口径用 res.After（第八轮审计修复：此前
// 配 Before 拟合前总量，凡发生拟合的发送系数系统性偏低，恰在超限区间
// （最需要校准的场景）采到的样本全部作废）。
func (f *FitModel) fit(msgs []*schema.Message) ([]*schema.Message, int) {
	if f.WindowTokens <= 0 || len(msgs) == 0 {
		return msgs, runeTotal(msgs)
	}
	reserved := f.MaxOutput
	if reserved <= 0 {
		reserved = f.WindowTokens / 20
	}
	limit := textutil.FitCharsLimit(f.WindowTokens, f.MaxOutput) // 单源（×3/2 CJK 语义见彼处注释）
	if limit <= 0 {
		return msgs, runeTotal(msgs)
	}
	if fc := f.calibPerChar(); fc > 0 {
		if tight := int(float64(f.WindowTokens-reserved) * 0.9 / fc); tight < limit {
			limit = tight
		}
	}
	out, res := FitMessages(msgs, limit)
	if f.OnBreakdown != nil {
		f.reportBreakdown(out) // 实发构成（此前上报拟合前构成，与「本次发送量」注释不符）
	}
	if f.OnFit != nil && res.Action != FitPass {
		f.OnFit(f.Stage, res)
	}
	return out, res.After
}

// reportBreakdown 上下文构成分解（对标 ZCode context-usage-breakdown）：按 role
// 分桶累计本次发送量（rune）。计量口径 = llm.MsgRuneCount（与 res.After 同源，
// llm#187 起含 ToolCalls/多模态——分桶总和才与发送总量对得上）。FitModel 已在
// 发送路径上，顺手分桶零额外遍历成本。
func (f *FitModel) reportBreakdown(msgs []*schema.Message) {
	bucket := map[string]int{}
	for _, m := range msgs {
		bucket[string(m.Role)] += llm.MsgRuneCount(m)
	}
	f.OnBreakdown(f.Stage, bucket)
}
