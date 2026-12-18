// Background maintenance: memory extraction, summary rolling and consolidation.
package engine

import (
	"context"
	"log/slog"
	"time"

	"mnemo/internal/memory"
)

// ---------------------------------------------------------------- background maintenance

func (a *App) runMaintenance(ctx context.Context, chat int64, consolidate bool) (*memory.Stats, error) {
	a.maintMu.Lock()
	defer a.maintMu.Unlock()
	if _, err := a.mm.Extract(ctx, chat); err != nil {
		return nil, err
	}
	if _, err := a.mm.RollSummary(ctx, chat); err != nil {
		return nil, err
	}
	if consolidate {
		s, err := a.mm.Consolidate(ctx)
		return &s, err
	}
	return nil, nil
}

func (a *App) maintenanceLoop(ctx context.Context) {
	a.heartbeat() // alive from the start; the first tick comes a minute later
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			a.heartbeat()
			a.MaintenanceTick(ctx)
			a.TaskTick(ctx)
			a.MaybeReview(ctx)
		}
	}
}

// MaintenanceTick extracts memories for idle chats and consolidates when due.
func (a *App) MaintenanceTick(ctx context.Context) {
	now := a.now()
	last := time.Unix(int64(a.st.MetaFloat("last_consolidation")), 0)
	due := now.Sub(last) > time.Duration(a.cfg.ConsolidateHours)*time.Hour
	for _, chat := range a.st.ChatIDs() {
		a.mu.Lock()
		act := a.lastActivity[chat]
		a.mu.Unlock()
		lastMsg := time.Unix(int64(a.st.LastMessageTS(chat)), 0)
		if lastMsg.After(act) {
			act = lastMsg
		}
		if now.Sub(act) < time.Duration(a.cfg.IdleMinutes)*time.Minute {
			continue
		}
		pending := len(a.st.MessagesAfter(chat, a.st.ExtractedUpTo(chat), 1)) > 0
		if !pending && !due {
			continue
		}
		if _, err := a.runMaintenance(ctx, chat, due); err != nil {
			slog.Warn("idle maintenance failed", "err", err)
			continue
		}
		due = false
	}
}
