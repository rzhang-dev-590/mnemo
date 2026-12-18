package store

import (
	"strings"
	"testing"
)

func TestTaskRulesAreEnforcedByCodeAndSurviveRestart(t *testing.T) {
	dir := t.TempDir()
	s, _ := Open(dir)
	task, err := s.CreateTask(1, "整理论文", "把三篇论文读完并写摘要", []string{"读第一篇", "读第二篇"}, 60)
	if err != nil || task.ID != 1 || task.Status != TaskOpen || len(task.Steps) != 2 {
		t.Fatalf("%+v %v", task, err)
	}
	// cannot be closed while steps are open
	if _, err := s.UpdateTask(1, task.ID, TaskUpdate{Status: TaskDone}); err == nil || !strings.Contains(err.Error(), "steps [1 2]") {
		t.Fatalf("done with open steps must fail: %v", err)
	}
	// ...but can be closed together with finishing them, and a step can be added in the same update
	if _, err := s.UpdateTask(1, task.ID, TaskUpdate{DoneSteps: []int{1}, Note: "读完第一篇"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateTask(1, task.ID, TaskUpdate{DoneSteps: []int{9}}); err == nil {
		t.Fatal("a step that does not exist must be rejected")
	}
	if _, err := s.UpdateTask(1, task.ID, TaskUpdate{Status: "finished"}); err == nil {
		t.Fatal("unknown status must be rejected")
	}
	if _, err := s.UpdateTask(2, task.ID, TaskUpdate{Note: "x"}); err == nil {
		t.Fatal("another conversation must not touch the task")
	}
	if _, err := s.UpdateTask(1, task.ID, TaskUpdate{}); err == nil {
		t.Fatal("an empty update is an error, not a silent no-op")
	}
	done, err := s.UpdateTask(1, task.ID, TaskUpdate{Status: TaskDone, DoneSteps: []int{2}})
	if err != nil || done.Status != TaskDone {
		t.Fatalf("%+v %v", done, err)
	}
	if _, err := s.UpdateTask(1, task.ID, TaskUpdate{Note: "再来"}); err == nil {
		t.Fatal("a closed task is changed only by reopening it")
	}
	if len(s.Tasks(1, false)) != 0 || len(s.Tasks(1, true)) != 1 {
		t.Fatal("closed tasks are hidden unless asked for")
	}
	t2, _ := s.CreateTask(1, "第二个", "", nil, 0)
	s.MarkTaskReported(t2.ID)
	if n, _ := s.MarkTaskResumed(t2.ID); n != 1 {
		t.Fatalf("resumes %d", n)
	}
	s.Close()

	s2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	got, ok := s2.GetTask(1, task.ID)
	if !ok || got.Status != TaskDone || len(got.Notes) != 1 || !got.Steps[0].Done || !got.Steps[1].Done {
		t.Fatalf("after reopen: %+v", got)
	}
	g2, _ := s2.GetTask(1, t2.ID)
	if g2.Resumes != 1 || g2.LastReport == 0 {
		t.Fatalf("%+v", g2)
	}
	if t3, _ := s2.CreateTask(1, "第三个", "", nil, 0); t3.ID != 3 {
		t.Fatalf("ids continue after restart, got %d", t3.ID)
	}
	if open := s2.OpenTasks(); len(open) != 2 {
		t.Fatalf("%+v", open)
	}
}

func TestTaskResumesResetWhenStatusChanges(t *testing.T) {
	s, _ := Open(t.TempDir())
	defer s.Close()
	task, _ := s.CreateTask(1, "x", "", nil, 0)
	s.MarkTaskResumed(task.ID)
	s.MarkTaskResumed(task.ID)
	got, _ := s.UpdateTask(1, task.ID, TaskUpdate{Status: TaskBlocked, Note: "等用户回复"})
	if got.Resumes != 0 || got.Status != TaskBlocked {
		t.Fatalf("%+v", got)
	}
}

func TestTaskInputValidation(t *testing.T) {
	s, _ := Open(t.TempDir())
	defer s.Close()
	for _, c := range []struct {
		title string
		steps []string
		every int
	}{{" ", nil, 0}, {"x", make([]string, MaxTaskSteps+1), 0}, {"x", nil, -1}, {"x", nil, 7*24*60 + 1}} {
		if _, err := s.CreateTask(1, c.title, "", c.steps, c.every); err == nil {
			t.Errorf("%+v should be rejected", c)
		}
	}
}
