package store

import (
	"errors"
	"fmt"
	"sort"
	"strings"
)

// tasks.jsonl is the append-only log of long-running work the user handed over: every change to a task is one line,
// and the current state is what replaying the lines gives. The engine, not the model, applies the rules (a task cannot
// be closed while steps are open), so what the log says happened is what the code allowed to happen.

const (
	TaskOpen      = "open"
	TaskDone      = "done"
	TaskBlocked   = "blocked" // waiting for the user or for something outside; not nagged about
	TaskCancelled = "cancelled"
)

type Step struct {
	Text string `json:"text"`
	Done bool   `json:"done"`
}

type TaskNote struct {
	TS   float64 `json:"ts"`
	Text string  `json:"text"`
}

type Task struct {
	ID          int64      `json:"id"`
	Chat        int64      `json:"chat"`
	Title       string     `json:"title"`
	Goal        string     `json:"goal,omitempty"`
	Status      string     `json:"status"`
	Steps       []Step     `json:"steps,omitempty"`
	Notes       []TaskNote `json:"notes,omitempty"`
	ReportEvery int        `json:"report_every_minutes,omitempty"` // 0: no scheduled report
	LastReport  float64    `json:"last_report,omitempty"`
	Resumes     int        `json:"resumes,omitempty"` // automatic continuations after an interrupted turn
	Created     float64    `json:"created"`
	Updated     float64    `json:"updated"`
}

// TaskUpdate is a change to apply to a task; nil/empty fields are left alone.
type TaskUpdate struct {
	Status      string   `json:"status,omitempty"`
	Note        string   `json:"note,omitempty"`
	AddSteps    []string `json:"add_steps,omitempty"`
	DoneSteps   []int    `json:"done_steps,omitempty"` // 1-based
	ReportEvery *int     `json:"report_every_minutes,omitempty"`
}

type taskEvent struct {
	Op   string      `json:"op"` // create, update, reported, resumed
	ID   int64       `json:"id"`
	TS   float64     `json:"ts"`
	Task *Task       `json:"task,omitempty"` // create
	Upd  *TaskUpdate `json:"upd,omitempty"`  // update
}

const (
	MaxTaskSteps = 30
	MaxTaskNotes = 50 // kept per task; older notes stay in the log
	maxTaskText  = 2000
)

func (s *Store) applyTask(e taskEvent) {
	if e.ID >= s.nextTask {
		s.nextTask = e.ID + 1
	}
	switch e.Op {
	case "create":
		if e.Task != nil {
			t := *e.Task
			s.tasks[t.ID] = &t
		}
	case "reported":
		if t := s.tasks[e.ID]; t != nil {
			t.LastReport = e.TS
		}
	case "resumed":
		if t := s.tasks[e.ID]; t != nil {
			t.Resumes++
		}
	case "update":
		t, u := s.tasks[e.ID], e.Upd
		if t == nil || u == nil {
			return
		}
		for _, x := range u.AddSteps {
			t.Steps = append(t.Steps, Step{Text: x})
		}
		for _, n := range u.DoneSteps {
			if n >= 1 && n <= len(t.Steps) {
				t.Steps[n-1].Done = true
			}
		}
		if u.Note != "" {
			t.Notes = append(t.Notes, TaskNote{TS: e.TS, Text: u.Note})
			if len(t.Notes) > MaxTaskNotes {
				t.Notes = t.Notes[len(t.Notes)-MaxTaskNotes:]
			}
		}
		if u.Status != "" {
			t.Status = u.Status
			t.Resumes = 0
		}
		if u.ReportEvery != nil {
			t.ReportEvery = *u.ReportEvery
		}
		t.Updated = e.TS
	}
}

func (s *Store) logTask(e taskEvent) error {
	if err := appendJSON(s.taskFile, e); err != nil {
		return err
	}
	s.applyTask(e)
	return nil
}

// CreateTask starts a task. Title is required; steps and the report interval are optional.
func (s *Store) CreateTask(chat int64, title, goal string, steps []string, reportEvery int) (Task, error) {
	title, goal = strings.TrimSpace(title), strings.TrimSpace(goal)
	switch {
	case title == "":
		return Task{}, errors.New("title is empty")
	case len([]rune(title)) > 200 || len([]rune(goal)) > maxTaskText:
		return Task{}, errors.New("title or goal is too long")
	case len(steps) > MaxTaskSteps:
		return Task{}, fmt.Errorf("at most %d steps", MaxTaskSteps)
	case reportEvery < 0 || reportEvery > 7*24*60:
		return Task{}, errors.New("report interval must be between 0 and 10080 minutes")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.writeOnly(); err != nil {
		return Task{}, err
	}
	now := Now()
	t := Task{ID: s.nextTask, Chat: chat, Title: title, Goal: goal, Status: TaskOpen, ReportEvery: reportEvery, Created: now, Updated: now}
	for _, x := range steps {
		if x = strings.TrimSpace(x); x != "" {
			t.Steps = append(t.Steps, Step{Text: truncateRunes(x, 300)})
		}
	}
	if err := s.logTask(taskEvent{Op: "create", ID: t.ID, TS: now, Task: &t}); err != nil {
		return Task{}, err
	}
	return s.copyTask(t.ID), nil
}

// UpdateTask applies a change after checking the rules: only open or blocked tasks change status again, a task is not
// done while a step is open, and step numbers must exist.
func (s *Store) UpdateTask(chat, id int64, u TaskUpdate) (Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.writeOnly(); err != nil {
		return Task{}, err
	}
	t := s.tasks[id]
	if t == nil || t.Chat != chat {
		return Task{}, fmt.Errorf("no task #%d", id)
	}
	u.Note = truncateRunes(strings.TrimSpace(u.Note), maxTaskText)
	switch u.Status {
	case "", TaskOpen, TaskDone, TaskBlocked, TaskCancelled:
	default:
		return Task{}, fmt.Errorf("status must be one of open, done, blocked, cancelled (got %q)", u.Status)
	}
	if t.Status == TaskDone || t.Status == TaskCancelled {
		if u.Status != TaskOpen {
			return Task{}, fmt.Errorf("task #%d is %s; reopen it with status open first", id, t.Status)
		}
	}
	if len(t.Steps)+len(u.AddSteps) > MaxTaskSteps {
		return Task{}, fmt.Errorf("at most %d steps", MaxTaskSteps)
	}
	for i, x := range u.AddSteps {
		u.AddSteps[i] = truncateRunes(strings.TrimSpace(x), 300)
		if u.AddSteps[i] == "" {
			return Task{}, errors.New("a new step is empty")
		}
	}
	total := len(t.Steps) + len(u.AddSteps)
	for _, n := range u.DoneSteps {
		if n < 1 || n > total {
			return Task{}, fmt.Errorf("step %d does not exist (the task has %d)", n, total)
		}
	}
	if u.ReportEvery != nil && (*u.ReportEvery < 0 || *u.ReportEvery > 7*24*60) {
		return Task{}, errors.New("report interval must be between 0 and 10080 minutes")
	}
	if u.Status == TaskDone {
		open := map[int]bool{}
		for i, st := range t.Steps {
			if !st.Done {
				open[i+1] = true
			}
		}
		for i := range u.AddSteps {
			open[len(t.Steps)+i+1] = true
		}
		for _, n := range u.DoneSteps {
			delete(open, n)
		}
		if len(open) > 0 {
			var ns []int
			for n := range open {
				ns = append(ns, n)
			}
			sort.Ints(ns)
			return Task{}, fmt.Errorf("task #%d cannot be done yet: steps %v are not done", id, ns)
		}
	}
	if u.Status == "" && u.Note == "" && len(u.AddSteps) == 0 && len(u.DoneSteps) == 0 && u.ReportEvery == nil {
		return Task{}, errors.New("nothing to change")
	}
	if err := s.logTask(taskEvent{Op: "update", ID: id, TS: Now(), Upd: &u}); err != nil {
		return Task{}, err
	}
	return s.copyTask(id), nil
}

// MarkTaskReported records that a scheduled report for the task was started now.
func (s *Store) MarkTaskReported(id int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.writeOnly(); err != nil {
		return err
	}
	return s.logTask(taskEvent{Op: "reported", ID: id, TS: Now()})
}

// MarkTaskResumed counts an automatic continuation and returns the new total.
func (s *Store) MarkTaskResumed(id int64) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.writeOnly(); err != nil {
		return 0, err
	}
	if err := s.logTask(taskEvent{Op: "resumed", ID: id, TS: Now()}); err != nil {
		return 0, err
	}
	return s.tasks[id].Resumes, nil
}

func (s *Store) copyTask(id int64) Task {
	t := *s.tasks[id]
	t.Steps = append([]Step(nil), t.Steps...)
	t.Notes = append([]TaskNote(nil), t.Notes...)
	return t
}

// GetTask returns one task of a chat.
func (s *Store) GetTask(chat, id int64) (Task, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if t := s.tasks[id]; t != nil && t.Chat == chat {
		return s.copyTask(id), true
	}
	return Task{}, false
}

// Tasks lists a chat's tasks, oldest first; closed ones (done, cancelled) only when asked.
func (s *Store) Tasks(chat int64, includeClosed bool) []Task {
	return s.tasksWhere(func(t *Task) bool {
		return t.Chat == chat && (includeClosed || t.Status == TaskOpen || t.Status == TaskBlocked)
	})
}

// OpenTasks lists every task still being worked on, in all conversations.
func (s *Store) OpenTasks() []Task {
	return s.tasksWhere(func(t *Task) bool { return t.Status == TaskOpen })
}

func (s *Store) tasksWhere(keep func(*Task) bool) []Task {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Task
	for id, t := range s.tasks {
		if keep(t) {
			out = append(out, s.copyTask(id))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func truncateRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}
