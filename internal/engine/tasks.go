package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"mnemo/internal/store"
)

// The task manager keeps work that outlives one turn: the model (or the API) creates a task with steps, the engine
// records every change in tasks.jsonl and enforces the rules (store/tasks.go), shows the open tasks in each prompt, and
// drives the two things a prompt cannot guarantee: reporting on a schedule and continuing after an interruption.

// TaskManager is what the engine needs from a task store. The default keeps tasks in the data directory; another
// implementation can back them with something else.
type TaskManager interface {
	Create(chat int64, title, goal string, steps []string, reportEvery int) (store.Task, error)
	Update(chat, id int64, u store.TaskUpdate) (store.Task, error)
	Get(chat, id int64) (store.Task, bool)
	List(chat int64, includeClosed bool) []store.Task
	Open() []store.Task
	MarkReported(id int64) error
	MarkResumed(id int64) (int, error)
}

type storeTasks struct{ st *store.Store }

func (s storeTasks) Create(chat int64, title, goal string, steps []string, every int) (store.Task, error) {
	return s.st.CreateTask(chat, title, goal, steps, every)
}
func (s storeTasks) Update(chat, id int64, u store.TaskUpdate) (store.Task, error) {
	return s.st.UpdateTask(chat, id, u)
}
func (s storeTasks) Get(chat, id int64) (store.Task, bool)     { return s.st.GetTask(chat, id) }
func (s storeTasks) List(chat int64, closed bool) []store.Task { return s.st.Tasks(chat, closed) }
func (s storeTasks) Open() []store.Task                        { return s.st.OpenTasks() }
func (s storeTasks) MarkReported(id int64) error               { return s.st.MarkTaskReported(id) }
func (s storeTasks) MarkResumed(id int64) (int, error)         { return s.st.MarkTaskResumed(id) }

const taskToolDefs = `[
 {"type":"function","function":{"name":"task_create","description":"登记一个要花不止一轮对话才能做完的任务（长篇整理、多步调研、要定期跟进的事）。登记后它会一直显示在你的[进行中的任务]里，被打断也不会丢。一两句话能做完的事不要登记。","parameters":{"type":"object","properties":{"title":{"type":"string","description":"任务名，简短"},"goal":{"type":"string","description":"要达到什么，做到什么程度算完成"},"steps":{"type":"array","items":{"type":"string"},"description":"打算分哪几步做（可选，之后可以追加）"},"report_every_minutes":{"type":"integer","description":"每隔多少分钟主动向用户汇报一次进度；不需要就不填"}},"required":["title"]}}},
 {"type":"function","function":{"name":"task_update","description":"更新任务：记进度笔记、标记步骤完成、追加步骤、改状态。只有真的做完的步骤才能标完成；还有步骤没做完时任务不能标 done（做不下去就标 blocked 并写明在等什么，不要硬标完成）。","parameters":{"type":"object","properties":{"id":{"type":"integer"},"note":{"type":"string","description":"这一步做了什么、发现了什么、接下来做什么"},"done_steps":{"type":"array","items":{"type":"integer"},"description":"刚完成的步骤序号（从 1 开始）"},"add_steps":{"type":"array","items":{"type":"string"}},"status":{"type":"string","enum":["open","done","blocked","cancelled"]},"report_every_minutes":{"type":"integer","description":"改汇报间隔，0 表示不再定时汇报"}},"required":["id"]}}},
 {"type":"function","function":{"name":"task_list","description":"列出这个对话里的任务。[进行中的任务]里只有未完成的；想看已完成或取消的，把 include_closed 设为 true。","parameters":{"type":"object","properties":{"include_closed":{"type":"boolean"}}}}}
]`

var taskTools = map[string]bool{"task_create": true, "task_update": true, "task_list": true}

const taskFailPrefix = "任务操作失败："

// runTaskTool executes a task tool. The result is generated from the stored task, so what the model reads back is what
// the engine really recorded.
func (a *App) runTaskTool(c toolCall, ts *turnState) string {
	args := strings.TrimSpace(c.Function.Arguments)
	if args == "" {
		args = "{}"
	}
	fail := func(err error) string { return taskFailPrefix + err.Error() }
	switch c.Function.Name {
	case "task_create":
		var in struct {
			Title string   `json:"title"`
			Goal  string   `json:"goal"`
			Steps []string `json:"steps"`
			Every int      `json:"report_every_minutes"`
		}
		if err := json.Unmarshal([]byte(args), &in); err != nil {
			return "参数不是合法的 JSON 对象"
		}
		t, err := a.tasks.Create(ts.chat, in.Title, in.Goal, in.Steps, in.Every)
		if err != nil {
			return fail(err)
		}
		return "已登记。\n" + describeTask(t)
	case "task_update":
		var in struct {
			ID    int64    `json:"id"`
			Note  string   `json:"note"`
			Done  []int    `json:"done_steps"`
			Add   []string `json:"add_steps"`
			State string   `json:"status"`
			Every *int     `json:"report_every_minutes"`
		}
		if err := json.Unmarshal([]byte(args), &in); err != nil {
			return "参数不是合法的 JSON 对象"
		}
		t, err := a.tasks.Update(ts.chat, in.ID, store.TaskUpdate{Status: in.State, Note: in.Note, AddSteps: in.Add, DoneSteps: in.Done, ReportEvery: in.Every})
		if err != nil {
			return fail(err)
		}
		return "已更新。\n" + describeTask(t)
	case "task_list":
		var in struct {
			Closed bool `json:"include_closed"`
		}
		if err := json.Unmarshal([]byte(args), &in); err != nil {
			return "参数不是合法的 JSON 对象"
		}
		list := a.tasks.List(ts.chat, in.Closed)
		if len(list) == 0 {
			return "没有任务。"
		}
		var b strings.Builder
		for _, t := range list {
			b.WriteString(describeTask(t) + "\n")
		}
		return strings.TrimSpace(b.String())
	}
	return "未知工具：" + c.Function.Name
}

func describeTask(t store.Task) string {
	done := 0
	for _, s := range t.Steps {
		if s.Done {
			done++
		}
	}
	s := fmt.Sprintf("任务 #%d「%s」状态 %s，步骤 %d/%d 完成", t.ID, t.Title, t.Status, done, len(t.Steps))
	if t.ReportEvery > 0 {
		s += fmt.Sprintf("，每 %d 分钟汇报", t.ReportEvery)
	}
	return s
}

// ---------------------------------------------------------------- reporting and resuming

// scheduledReport is the instruction of a due report; scheduledResume that of a continuation after an interruption.
func scheduledReport(t store.Task) string {
	return fmt.Sprintf("[任务「%s」(#%d) 到了汇报时间。请对照上面的[进行中的任务]向用户说明：做完了哪些步骤、现在卡在哪、下一步是什么。"+
		"如果现在能继续往下做，就先做，并用 task_update 记录进度，然后再汇报。]", t.Title, t.ID)
}

func scheduledResume(t store.Task) string {
	return fmt.Sprintf("[上一轮在任务「%s」(#%d) 做到一半被打断了（工具调用次数用完或出错）。请对照上面的[进行中的任务]和[执行记录]从断点接着做，"+
		"不要从头开始，也不要重复已经完成的步骤；用 task_update 记录进度。]", t.Title, t.ID)
}

// runScheduledTurn runs a system-started turn where the conversation lives: Telegram for an allowed user, the API
// stream otherwise.
func (a *App) runScheduledTurn(chat int64, label, instruction string) {
	if a.channel() != nil && a.cfg.AllowedIDs[chat] {
		a.runScheduledText(chat, label, instruction)
	} else {
		a.runScheduledAPIText(chat, label, instruction)
	}
}

// TaskTick starts the reports that are due. It runs every minute; a task is marked reported before its turn starts, so
// a slow or failing turn cannot cause a second report for the same interval.
func (a *App) TaskTick(ctx context.Context) {
	now := a.now()
	for _, t := range a.tasks.Open() {
		if t.ReportEvery <= 0 || ctx.Err() != nil {
			continue
		}
		since := t.LastReport
		if since == 0 {
			since = t.Created
		}
		if now.Sub(time.Unix(int64(since), 0)) < time.Duration(t.ReportEvery)*time.Minute {
			continue
		}
		if err := a.tasks.MarkReported(t.ID); err != nil {
			slog.Warn("cannot record task report", "task", t.ID, "err", err)
			continue
		}
		t := t
		slog.Info("task report due", "task", t.ID, "chat", t.Chat)
		a.goBG(func() { a.runScheduledTurn(t.Chat, "任务汇报", scheduledReport(t)) })
	}
}

// resumeAfterInterruption continues the open tasks of a conversation whose turn was cut off, up to TASK_MAX_RESUMES
// times in a row (the count resets when the model changes a task's status). Off unless TASK_AUTORESUME=true.
func (a *App) resumeAfterInterruption(chat int64) {
	if !a.cfg.TaskAutoResume {
		return
	}
	for _, t := range a.tasks.List(chat, false) {
		if t.Status != store.TaskOpen || t.Resumes >= a.cfg.TaskMaxResumes {
			continue
		}
		n, err := a.tasks.MarkResumed(t.ID)
		if err != nil {
			slog.Warn("cannot record task resume", "task", t.ID, "err", err)
			continue
		}
		t := t
		slog.Info("resuming task after an interrupted turn", "task", t.ID, "attempt", n)
		a.goBG(func() { a.runScheduledTurn(chat, "继续任务", scheduledResume(t)) })
		return // one continuation at a time; it may finish the others
	}
}
