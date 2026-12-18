package prompt

import (
	"fmt"
	"strings"
	"time"

	"mnemo/internal/store"
)

const (
	TasksOpen  = "[进行中的任务"
	TasksClose = "[/进行中的任务]"
	maxNotes   = 3
)

// FormatTasks renders the tasks the conversation has open: goal, steps with their state and the latest notes. It is the
// engine's record, so after an interruption (or days later) the model continues from it instead of from memory of what
// it said. Closed tasks are not shown.
func FormatTasks(tasks []store.Task, loc *time.Location) string {
	var b strings.Builder
	n := 0
	for _, t := range tasks {
		if t.Status != store.TaskOpen && t.Status != store.TaskBlocked {
			continue
		}
		if n == 0 {
			b.WriteString(TasksOpen + "：由系统记录，用 task_update 更新；步骤没做完不能标记完成]\n")
		}
		n++
		state := ""
		if t.Status == store.TaskBlocked {
			state = "（等待中）"
		}
		fmt.Fprintf(&b, "任务 #%d %s%s\n", t.ID, t.Title, state)
		if t.Goal != "" {
			fmt.Fprintf(&b, "  目标：%s\n", t.Goal)
		}
		for i, s := range t.Steps {
			mark := "☐"
			if s.Done {
				mark = "✓"
			}
			fmt.Fprintf(&b, "  %s %d. %s\n", mark, i+1, s.Text)
		}
		notes := t.Notes
		if len(notes) > maxNotes {
			notes = notes[len(notes)-maxNotes:]
		}
		for _, nt := range notes {
			fmt.Fprintf(&b, "  · %s %s\n", time.Unix(int64(nt.TS), 0).In(loc).Format("01-02 15:04"), nt.Text)
		}
	}
	if n == 0 {
		return ""
	}
	b.WriteString(TasksClose)
	return b.String()
}
