// Package fitkit 窗口拟合的共享内核单源（llm#201）：root fitInputFor 与
// wrap FitModel 各自实现窗口治理，此前的共享语义——错误/提醒结果保护判定、
// 工具轮组划分——两边各持一份，判据一侧调整时另一侧静默漂移。本包收拢
// 两者，依赖面只有 eino schema（wrap 的零根包依赖约束不受影响：internal
// 包仅本模块可见，且不反向依赖 root）。
//
// 生命周期: Experimental——窗口拟合共享判据未过一个 minor 无 breaking 窗口
// （api-compat.md 晋级条件一），初值如实记为不承诺兼容。
package fitkit

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/cloudwego/eino/schema"
)

// KeepRecentGroups microcompact 保留最近 N 个工具轮组（wrap L1 与 root L4
// 共用）：越近的轮越可能被再次引用，丢弃收益随时间衰减。
const KeepRecentGroups = 5

// GroupDropNote 整组丢弃注记（root L4 / wrap L4 共用文案，审计按它 grep）：
// 替换被丢弃的「assistant(带 ToolCalls) + 其配对结果」轮组。
const GroupDropNote = "[早期工具调用轮已整体丢弃以适配上下文窗口：microcompact-group]"

// GroupDropMarker 注记的识别标记（CoalesceDropNotes 按它找相邻注记）。
const GroupDropMarker = "microcompact-group"

// GroupNoteRunes 组丢弃注记的 rune 长度（L4 的「丢弃后必须变小」守卫基准——
// 组合计不大于注记长度的轮组丢了白丢）。
var GroupNoteRunes = utf8.RuneCountInString(GroupDropNote)

// isGroupDropNote 判定消息是否为 L4 整组丢弃产生的注记（llm#313）：只认
// assistant 角色 + 注记模板形态（单组丢弃注记原文，或合并汇总注记
// "[早期 N 轮工具调用已整体丢弃以适配上下文窗口：microcompact-group]"）。
// 此前按 strings.Contains(Content, GroupDropMarker) 识别、不区分 Role 与
// 来源——复述/引用历史注记的普通 assistant 消息会被当注记并入 run 整条删除。
func isGroupDropNote(m *schema.Message) bool {
	if m == nil || m.Role != schema.Assistant {
		return false
	}
	if m.Content == GroupDropNote {
		return true
	}
	const prefix = "[早期 "
	const suffix = " 轮工具调用已整体丢弃以适配上下文窗口：" + GroupDropMarker + "]"
	if len(m.Content) < len(prefix)+len(suffix) ||
		!strings.HasPrefix(m.Content, prefix) || !strings.HasSuffix(m.Content, suffix) {
		return false
	}
	num := m.Content[len(prefix) : len(m.Content)-len(suffix)]
	if num == "" {
		return false
	}
	for i := 0; i < len(num); i++ {
		if num[i] < '0' || num[i] > '9' {
			return false
		}
	}
	return true
}

// CoalesceDropNotes 把相邻的整组丢弃注记合并为一条汇总注记，返回收短后的
// 消息列与节省的 rune 数（0 = 无相邻注记可并）。注记自身占位不是免费的：
// 丢弃轮多时注记合计可能吃满剩余预算（15×41 rune ≈ 一轮中参数），合并是
// 纯汇总——只影响注记形态，不触碰任何工具轮，保护语义不变。
//
// run 只认真正的丢弃注记（isGroupDropNote）：复述注记文案的普通消息
// （如 assistant 引用历史注记）不得并入、不得被替换删除（llm#313）。
func CoalesceDropNotes(msgs []*schema.Message) ([]*schema.Message, int) {
	type seg struct{ start, count int }
	var runs []seg
	for i, m := range msgs {
		if !isGroupDropNote(m) {
			continue
		}
		if n := len(runs); n > 0 && runs[n-1].start+runs[n-1].count == i {
			runs[n-1].count++
		} else {
			runs = append(runs, seg{i, 1})
		}
	}
	if len(runs) == 0 {
		return msgs, 0
	}
	out := make([]*schema.Message, 0, len(msgs))
	saved := 0
	for i := 0; i < len(msgs); {
		merged := false
		for _, s := range runs {
			if s.start != i || s.count < 2 {
				continue
			}
			note := &schema.Message{Role: schema.Assistant,
				Content: fmt.Sprintf("[早期 %d 轮工具调用已整体丢弃以适配上下文窗口：%s]", s.count, GroupDropMarker)}
			for k := range s.count {
				saved += utf8.RuneCountInString(msgs[i+k].Content)
			}
			saved -= utf8.RuneCountInString(note.Content)
			out = append(out, note)
			i += s.count
			merged = true
			break
		}
		if !merged {
			out = append(out, msgs[i])
			i++
		}
	}
	if saved <= 0 {
		return msgs, 0
	}
	return out, saved
}

// IsProtectedResult 错误/提醒结果保护（compact「出错结果默认保留」同款
// 语义）：携带提醒信封（含 tool-error 标记）的结果是模型自纠与规则遵循的
// 依据，窗口裁剪/清理不碰。
func IsProtectedResult(content string) bool {
	return strings.Contains(content, "<system-reminder>") || strings.Contains(content, "【tool-error】")
}

// ToolGroups 划分工具结果轮次组：一个 assistant（带 ToolCalls）开启一轮，
// 其后连续的 Tool 消息属该组。返回每组的消息下标切片（按出现序）。孤立
// 工具结果（无所属 assistant 轮）不入组——保守不清理。
func ToolGroups(msgs []*schema.Message) (groups [][]int) {
	for i := 0; i < len(msgs); {
		// nil 元素显式跳过（与 GroupProtected / CoalesceDropNotes / root fitInput
		// 全链同款，llm#306）：调用方消息列可含 nil 占位，直接解引用会把 panic
		// 带给宿主。
		if msgs[i] == nil {
			i++
			continue
		}
		if msgs[i].Role == schema.Assistant && len(msgs[i].ToolCalls) > 0 {
			start := i
			i++
			var g []int
			for i < len(msgs) && msgs[i] != nil && msgs[i].Role == schema.Tool {
				g = append(g, i)
				i++
			}
			g = append([]int{start}, g...) // assistant 本体入组首位（组丢弃连它一起）
			if len(g) > 1 {
				groups = append(groups, g)
			}
			continue
		}
		i++
	}
	return groups
}

// GroupProtected 报告轮组是否含保护内容（任一成员携带提醒信封/tool-error
// 即保护整组——模型自纠依据不丢）。
func GroupProtected(msgs []*schema.Message, group []int) bool {
	for _, i := range group {
		if msgs[i] != nil && IsProtectedResult(msgs[i].Content) {
			return true
		}
	}
	return false
}
