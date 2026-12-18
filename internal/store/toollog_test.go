package store

import (
	"strings"
	"testing"
)

func TestToolLogKeepsEverythingAndSummarisesForThePrompt(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := s.AddMessage(1, "user", "帮我跑一下")
	turn := s.BeginTurn()
	if err := s.AddToolCall(1, turn, u, 1, "dev_exec", "c1", `{"cmd":"make"}`, "line one\n   line two", true, 1200); err != nil {
		t.Fatal(err)
	}
	if err := s.AddToolCall(1, turn, u, 2, "dev_exec", "c2", `{"cmd":"make test"}`, "插件调用失败（HTTP 500）", false, 400); err != nil {
		t.Fatal(err)
	}
	if err := s.EndTurn(1, turn, u, "limit", ""); err != nil {
		t.Fatal(err)
	}
	p := s.ToolProgress(1, 3)
	if len(p) != 1 || p[0].Status != "limit" || len(p[0].Calls) != 2 || p[0].Calls[0].Preview != "line one line two" || p[0].Calls[1].OK {
		t.Fatalf("progress: %+v", p)
	}
	log, err := s.ToolLog(1)
	if err != nil || len(log) != 3 || log[0].Args != `{"cmd":"make"}` || log[0].Result != "line one\n   line two" || log[2].Kind != "turn" {
		t.Fatalf("the log must keep full arguments and results: %v %+v", err, log)
	}
	s.Close()

	s2, err := Open(dir) // survives a restart; serial numbers continue
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if p := s2.ToolProgress(1, 3); len(p) != 1 || len(p[0].Calls) != 2 || p[0].Status != "limit" {
		t.Fatalf("after reopen: %+v", p)
	}
	if next := s2.BeginTurn(); next != turn+1 {
		t.Fatalf("next turn %d, want %d", next, turn+1)
	}
}

func TestProgressIsRetiredBySummaryAndReset(t *testing.T) {
	s, _ := Open(t.TempDir())
	defer s.Close()
	u1, _ := s.AddMessage(1, "user", "一")
	t1 := s.BeginTurn()
	s.AddToolCall(1, t1, u1, 1, "a", "", "{}", "ok", true, 1)
	s.EndTurn(1, t1, u1, "done", "")
	a1, _ := s.AddMessage(1, "assistant", "好")
	u2, _ := s.AddMessage(1, "user", "二")
	t2 := s.BeginTurn()
	s.AddToolCall(1, t2, u2, 1, "b", "", "{}", "ok", true, 1)
	s.EndTurn(1, t2, u2, "done", "")
	if p := s.ToolProgress(1, 5); len(p) != 2 {
		t.Fatalf("%+v", p)
	}
	if err := s.SetSummary(1, "摘要", a1); err != nil { // the first exchange is folded into the summary
		t.Fatal(err)
	}
	if p := s.ToolProgress(1, 5); len(p) != 1 || p[0].Calls[0].Name != "b" {
		t.Fatalf("summarised turns must drop out of the prompt: %+v", p)
	}
	if _, err := s.ResetChat(1); err != nil {
		t.Fatal(err)
	}
	if p := s.ToolProgress(1, 5); len(p) != 0 {
		t.Fatalf("/reset must clear the progress: %+v", p)
	}
	if log, _ := s.ToolLog(1); len(log) != 4 {
		t.Fatalf("but the log keeps everything: %d entries", len(log))
	}
}

func TestOversizedResultIsCutInTheLogOnly(t *testing.T) {
	s, _ := Open(t.TempDir())
	defer s.Close()
	big := strings.Repeat("字", MaxToolResult) // 3 bytes each: far over the cap
	turn := s.BeginTurn()
	if err := s.AddToolCall(1, turn, 0, 1, "x", "", "{}", big, true, 1); err != nil {
		t.Fatal(err)
	}
	log, _ := s.ToolLog(1)
	if len(log) != 1 || !log[0].Cut || len(log[0].Result) > MaxToolResult {
		t.Fatalf("cut=%v len=%d", log[0].Cut, len(log[0].Result))
	}
}

func TestToolLogIsPartOfTheBackup(t *testing.T) {
	s, _ := Open(t.TempDir())
	defer s.Close()
	s.AddToolCall(1, s.BeginTurn(), 0, 1, "x", "", "{}", "ok", true, 1)
	dest, err := s.Backup(t.TempDir(), 3)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dest); err != nil {
		t.Fatal(err)
	}
}
