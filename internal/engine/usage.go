package engine

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"mnemo/internal/llm"
	"mnemo/internal/store"
)

// usageTotals are cumulative token counts for one kind of call ("chat", "maint", "vision").
type usageTotals struct{ Calls, Hit, Miss, Out, Reasoning int }

type tracker struct {
	mu sync.Mutex
	st *store.Store
}

func (t *tracker) get(kind string) usageTotals {
	var u usageTotals
	f := strings.Split(t.st.Meta("usage."+kind), ",")
	if len(f) != 5 {
		return u
	}
	n := make([]int, 5)
	for i := range n {
		n[i], _ = strconv.Atoi(f[i])
	}
	return usageTotals{n[0], n[1], n[2], n[3], n[4]}
}

func (t *tracker) hook(kind string) func(llm.Usage) {
	return func(d llm.Usage) {
		t.mu.Lock()
		defer t.mu.Unlock()
		u := t.get(kind)
		u.Calls++
		u.Hit += d.Hit
		u.Miss += d.Miss
		u.Out += d.Out
		u.Reasoning += d.Reasoning
		_ = t.st.SetMeta("usage."+kind, fmt.Sprintf("%d,%d,%d,%d,%d", u.Calls, u.Hit, u.Miss, u.Out, u.Reasoning))
	}
}

// describe renders totals for /status. The cost line appears only when PRICE_* are configured.
func (a *App) describeUsage(kind, label string) string {
	u := a.tr.get(kind)
	if u.Calls == 0 {
		return ""
	}
	in := u.Hit + u.Miss
	rate := 0.0
	if in > 0 {
		rate = 100 * float64(u.Hit) / float64(in)
	}
	s := fmt.Sprintf("%s：%d 次，输入 %d（缓存命中 %.0f%%），输出 %d", label, u.Calls, in, rate, u.Out)
	if u.Reasoning > 0 {
		s += fmt.Sprintf("（含思考 %d）", u.Reasoning)
	}
	if cost, ok := a.usageCost(kind, u); ok {
		s += fmt.Sprintf("，约 %.2f %s", cost, a.cfg.PriceCurrency)
	}
	return s
}

// usageCost estimates what the totals cost; ok is false when no PRICE_* is configured or the kind runs on another
// provider than the one the prices describe.
func (a *App) usageCost(kind string, u usageTotals) (cost float64, ok bool) {
	c := a.cfg
	// PRICE_* describe the chat provider; a reviewer on another provider gets no cost estimate.
	priced := kind != "review" || c.Review.BaseURL == c.LLM.BaseURL
	if !priced || (c.PriceHit <= 0 && c.PriceMiss <= 0 && c.PriceOut <= 0) {
		return 0, false
	}
	return (float64(u.Hit)*c.PriceHit + float64(u.Miss)*c.PriceMiss + float64(u.Out)*c.PriceOut) / 1e6, true
}

// apiUsage answers GET /v1/usage: the cumulative token counts per kind of call, read-only. Plugins and dashboards use it
// instead of reading the data directory.
//
//	{"kinds":{"chat":{"calls":12,"hit":3000,"miss":900,"out":700,"reasoning":0,"cost":0.01}, ...},"currency":"元"}
func (a *App) apiUsage(w http.ResponseWriter, r *http.Request) {
	kinds := map[string]any{}
	for _, k := range []string{"chat", "maint", "vision", "review"} {
		u := a.tr.get(k)
		if u.Calls == 0 {
			continue
		}
		m := map[string]any{"calls": u.Calls, "hit": u.Hit, "miss": u.Miss, "out": u.Out, "reasoning": u.Reasoning}
		if cost, ok := a.usageCost(k, u); ok {
			m["cost"] = cost
		}
		kinds[k] = m
	}
	writeJSON(w, map[string]any{"kinds": kinds, "currency": a.cfg.PriceCurrency})
}
