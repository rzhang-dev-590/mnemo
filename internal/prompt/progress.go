package prompt

import (
	"fmt"
	"strings"

	"mnemo/internal/store"
)

// The progress block tells the model what the engine really ran in the last turns and how they ended, so a long task
// continues from facts instead of from the model's own account of it. It holds the process only (which tool, did it
// work, how long); full arguments and results stay in the tool log. It is written by code, never by the model.

const (
	ProgressOpen  = "[执行记录"
	ProgressClose = "[/执行记录]"
	maxShownCalls = 8
)

// FormatProgress renders the turns returned by Store.ToolProgress, or "" when there is nothing to say.
func FormatProgress(turns []store.TurnBrief) string {
	if len(turns) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString(ProgressOpen + "：以下由系统根据真实执行情况生成，不是你写的；不要复述或模仿这段格式]\n")
	for i, t := range turns {
		label := "更早的一轮"
		if i == len(turns)-1 {
			label = "上一轮"
		}
		fmt.Fprintf(&b, "- %s，共 %d 次工具调用，%s\n", label, len(t.Calls), statusText(t))
		calls := t.Calls
		if len(calls) > maxShownCalls {
			fmt.Fprintf(&b, "  （前面还有 %d 次调用，略）\n", len(calls)-maxShownCalls)
			calls = calls[len(calls)-maxShownCalls:]
		}
		for _, c := range calls {
			mark := "成功"
			if !c.OK {
				mark = "失败"
			}
			fmt.Fprintf(&b, "  · %s %s %.1fs", c.Name, mark, float64(c.Ms)/1000)
			if !c.OK && c.Preview != "" {
				b.WriteString("：" + c.Preview)
			}
			b.WriteByte('\n')
		}
	}
	b.WriteString(ProgressClose)
	return b.String()
}

func statusText(t store.TurnBrief) string {
	switch t.Status {
	case "done":
		return "已正常结束"
	case "limit":
		return "因工具调用次数用尽而中断，任务没有做完；用户让你继续时，从这里接着做"
	case "error":
		if t.Note != "" {
			return "出错中断：" + t.Note
		}
		return "出错中断"
	default:
		return "没有记录到结束（可能被中断）"
	}
}

// StripProgress removes a copied progress block from a model reply: the block is the system's, and showing or storing
// the model's imitation of it would let the model fake its own record.
func StripProgress(s string) string {
	s = stripBlock(s, TasksOpen, TasksClose)
	return stripBlock(s, ProgressOpen, ProgressClose)
}

func stripBlock(s, open, close string) string {
	for {
		i := strings.Index(s, open)
		if i < 0 {
			return s
		}
		j := strings.Index(s[i:], close)
		if j < 0 {
			return strings.TrimSpace(s[:i])
		}
		s = strings.TrimSpace(s[:i] + s[i+j+len(close):])
	}
}
