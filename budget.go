package llm

import (
	"fmt"

	"github.com/oagentkit/llm/port"
)

// 本文件只做**类型别名与薄封装**——实现已下沉到 github.com/oagentkit/llm/port。
//
// 为什么下沉：预算/成本/价表/熔断的实现本身**不依赖 eino**，但它们原先住在根包
// llm 里，而根包因为 client.go 依赖 eino 而「整包不可用」——非 eino 生态的宿主
// 连「记一笔 token」都用不上本仓的能力。下沉后，根包与窄接口层（port.Chain）
// 共用**同一份实现**，两条路径的预算/成本口径完全一致（不会出现两套算账）。
//
// 用类型别名（=）而不是新定义：llm.Budget 与 port.Budget 是**同一个类型**，
// 根包的对外 API 一字未变，调用方的类型断言与转换全部照旧生效。
type (
	// Budget 任务级 token 预算累计器（TokenAccountant 的标准实现）。
	Budget = port.Budget
	// TokenAccountant token 记账接口。
	TokenAccountant = port.TokenAccountant
)

// NewBudget 创建预算累计器。
func NewBudget(limit int) *Budget { return port.NewBudget(limit) }

// budgetExhaustedError 预算耗尽错误（llm 根包各道闸的**唯一**产出形态）。
//
// # 为什么要有这个类型
//
// 同一判定此前有三种错误形态：
//   - Client 路径（llm#294 引入闸门时）：哨兵 port.ErrBudgetExhausted + 文案
//     "port: 任务 token 预算已耗尽（stage=…，已用 …）"；
//   - Resilient 降级链（walkChain/stepChain）：裸 fmt.Errorf，文案
//     "llm: … 任务 token 预算已耗尽（…）"——**不带哨兵**；
//   - 裸模型计量层（rawmodel.go）：同上——**不带哨兵**。
//
// 于是 errors.Is(err, port.ErrBudgetExhausted) 只在 Client 路径成立——恰恰是
// 降级链与裸模型（ADK/ReAct 走的正是裸模型那条）判不出来：宿主拿到「预算耗尽」
// 却按普通失败处置（可重试 / 换模型），闸门只拦住了那一轮 provider 调用，
// 结论传不出去。
//
// 本类型把两件事并成一件：文案仍是 llm 口径（"llm: <stage> 任务 token 预算已
// 耗尽（<used>）"，与既有文案逐字一致），Unwrap 出哨兵让 errors.Is 可判——
// **分类单源**（哨兵）+ **文案单源**（本类型）。
type budgetExhaustedError struct {
	stage string
	used  int
}

func (e *budgetExhaustedError) Error() string {
	return fmt.Sprintf("llm: %s 任务 token 预算已耗尽（%d）", e.stage, e.used)
}

// Unwrap 出哨兵：宿主 errors.Is(err, port.ErrBudgetExhausted) 可判。
func (e *budgetExhaustedError) Unwrap() error { return port.ErrBudgetExhausted }

// budgetExhausted 构造预算耗尽错误（llm 根包各道闸共用——单源）。
//
// stage 是业务阶段标签（"R1"/"raw_model"/链路名…），used 是已用 token 数。
func budgetExhausted(stage string, used int) error {
	return &budgetExhaustedError{stage: stage, used: used}
}
