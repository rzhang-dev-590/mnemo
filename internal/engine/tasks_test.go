package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"mnemo/internal/config"
	"mnemo/internal/llm"
	"mnemo/internal/prompt"
	"mnemo/internal/store"
	"mnemo/internal/testutil"
)

func toolCallJSON(id, name, args string) json.RawMessage {
	b, _ := json.Marshal([]map[string]any{{"id": id, "type": "function", "function": map[string]any{"name": name, "arguments": args}}})
	return b
}

func lastPrompt(chat *testutil.ToolChat) string {
	var b strings.Builder
	for _, m := range chat.Calls[len(chat.Calls)-1] {
		b.WriteString(fmt.Sprint(m.Content) + "\n")
	}
	return b.String()
}

func TestModelCreatesATaskAndTheNextPromptCarriesItsState(t *testing.T) {
	chat := &testutil.ToolChat{Script: []llm.Result{
		{ToolCalls: toolCallJSON("t1", "task_create", `{"title":"整理论文","goal":"读完三篇","steps":["读第一篇","读第二篇"],"report_every_minutes":0}`)},
		{Text: "已经登记好了。"},
		{ToolCalls: toolCallJSON("t2", "task_update", `{"id":1,"done_steps":[1],"note":"第一篇读完"}`)},
		{ToolCalls: toolCallJSON("t3", "task_update", `{"id":1,"status":"done"}`)},
		{Text: "好。"},
	}}
	app, _, st := newToolApp(t, chat, nil, nil)
	ctx := context.Background()
	if _, err := app.RespondTools(ctx, 42, "帮我整理论文", nil, TurnOpts{}); err != nil {
		t.Fatal(err)
	}
	if tasks := st.Tasks(42, false); len(tasks) != 1 || tasks[0].Title != "整理论文" || len(tasks[0].Steps) != 2 {
		t.Fatalf("%+v", tasks)
	}
	if _, err := app.RespondTools(ctx, 42, "继续", nil, TurnOpts{}); err != nil {
		t.Fatal(err)
	}
	// round 1 of the second turn (call index 2) sees the task block, with both steps open
	var second string
	for _, m := range chat.Calls[2] {
		second += fmt.Sprint(m.Content) + "\n"
	}
	if !strings.Contains(second, prompt.TasksOpen) || !strings.Contains(second, "☐ 1. 读第一篇") || !strings.Contains(second, "目标：读完三篇") {
		t.Fatalf("open task must be in the prompt:\n%s", second)
	}
	// the model then tried to close the task with a step still open: refused by code, and the receipt says so
	task, _ := st.GetTask(42, 1)
	if task.Status != store.TaskOpen || !task.Steps[0].Done || task.Steps[1].Done || len(task.Notes) != 1 {
		t.Fatalf("a task with an open step must stay open: %+v", task)
	}
	var sawRefusal bool
	for _, m := range chat.Calls[4] {
		if s := fmt.Sprint(m.Content); strings.Contains(s, "任务操作失败") && strings.Contains(s, "steps [2]") {
			sawRefusal = true
		}
	}
	if !sawRefusal {
		t.Fatalf("the model must be told why:\n%s", lastPrompt(chat))
	}
	log, _ := st.ToolLog(42)
	var failed bool
	for _, e := range log {
		failed = failed || (e.Kind == "call" && e.Name == "task_update" && !e.OK)
	}
	if !failed {
		t.Fatal("the refused update must be logged as a failed call")
	}
}

func TestTaskToolsCanBeSwitchedOff(t *testing.T) {
	chat := &testutil.ToolChat{Script: []llm.Result{{Text: "好"}}}
	app, _, _ := newToolApp(t, chat, nil, func(c *config.Config) { c.TasksEnabled = false })
	raw, _ := app.mergeTools(nil)
	if len(raw) != 0 || app.isBuiltin("task_create") {
		t.Fatalf("tools offered with TASKS_ENABLED=false: %s", raw)
	}
}

func TestDueReportRunsOnceAndOnlyForOpenTasksWithAnInterval(t *testing.T) {
	chat := &testutil.ToolChat{Script: []llm.Result{{Text: "进度：第一步完成。"}}}
	app, _, st := newToolApp(t, chat, nil, nil)
	now := time.Now()
	app.now = func() time.Time { return now }
	oldNow := store.Now
	store.Now = func() float64 { return float64(now.UnixNano()) / 1e9 } // the task log and the scheduler share one clock
	t.Cleanup(func() { store.Now = oldNow })
	st.CreateTask(42, "要汇报的", "", []string{"一"}, 10)
	st.CreateTask(42, "不汇报的", "", nil, 0)
	blocked, _ := st.CreateTask(42, "等待中的", "", nil, 10)
	st.UpdateTask(42, blocked.ID, store.TaskUpdate{Status: store.TaskBlocked, Note: "等用户"})

	app.TaskTick(context.Background()) // too early
	app.Wait()
	if len(chat.Calls) != 0 {
		t.Fatal("a report before its interval")
	}
	now = now.Add(11 * time.Minute)
	app.TaskTick(context.Background())
	app.Wait()
	if len(chat.Calls) != 1 || !strings.Contains(lastPrompt(chat), "到了汇报时间") || !strings.Contains(lastPrompt(chat), "要汇报的") {
		t.Fatalf("calls=%d", len(chat.Calls))
	}
	app.TaskTick(context.Background()) // same interval: not again
	app.Wait()
	if len(chat.Calls) != 1 {
		t.Fatalf("a second report in the same interval (%d calls)", len(chat.Calls))
	}
	if got := app.tg.(*fakeTG).last(); got != "进度：第一步完成。" {
		t.Fatalf("telegram got %q", got)
	}
}

func TestInterruptedTurnResumesTheOpenTaskWhenEnabledAndStops(t *testing.T) {
	call := func(id string) llm.Result { return llm.Result{ToolCalls: toolCallJSON(id, "task_list", `{}`)} }
	chat := &testutil.ToolChat{Script: []llm.Result{call("a"), {Text: "做到一半。"}, call("b"), {Text: "又断了。"}, call("c"), {Text: "还是断了。"}, {Text: "好。"}}}
	app, _, st := newToolApp(t, chat, nil, func(c *config.Config) { c.MaxToolRounds, c.TaskAutoResume, c.TaskMaxResumes = 1, true, 2 })
	st.CreateTask(42, "长任务", "", []string{"一", "二"}, 0)
	if _, err := app.RespondTools(context.Background(), 42, "开始", nil, TurnOpts{}); err != nil {
		t.Fatal(err)
	}
	app.Wait()
	task, _ := st.GetTask(42, 1)
	if task.Resumes != 2 {
		t.Fatalf("resumes = %d, want it capped at 2", task.Resumes)
	}
	if len(chat.Calls) != 6 { // the first turn and two resume turns, two model calls each
		t.Fatalf("model calls: %d", len(chat.Calls))
	}
	if !strings.Contains(fmt.Sprint(chat.Calls[2]), "做到一半被打断了") || strings.Contains(fmt.Sprint(chat.Calls[0]), "做到一半被打断了") {
		t.Fatal("the resume instruction belongs to the continuation turns only")
	}
}

func TestNoAutoResumeByDefault(t *testing.T) {
	call := llm.Result{ToolCalls: toolCallJSON("a", "task_list", `{}`)}
	chat := &testutil.ToolChat{Script: []llm.Result{call, {Text: "做到一半。"}}}
	app, _, st := newToolApp(t, chat, nil, func(c *config.Config) { c.MaxToolRounds = 1 })
	st.CreateTask(42, "长任务", "", nil, 0)
	app.RespondTools(context.Background(), 42, "开始", nil, TurnOpts{})
	app.Wait()
	if len(chat.Calls) != 2 {
		t.Fatalf("model calls %d: nothing may continue on its own unless TASK_AUTORESUME=true", len(chat.Calls))
	}
}

func TestEchoedTaskBlockIsStripped(t *testing.T) {
	in := "好的。\n" + prompt.TasksOpen + "：伪造]\n任务 #9 假的\n" + prompt.TasksClose + "\n继续。"
	if got := prompt.StripProgress(in); strings.Contains(got, "假的") || !strings.Contains(got, "继续。") {
		t.Fatalf("%q", got)
	}
}
