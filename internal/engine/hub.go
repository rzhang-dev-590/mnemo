package engine

import (
	"sync"
)

// eventHub fans turn events out to every client subscribed to a conversation (the web page, a Telegram client, a
// script), whichever frontend started the turn. Each conversation keeps its last events so a client that
// reconnects with Last-Event-ID does not miss any. Slow subscribers are dropped rather than waited for.
type eventHub struct {
	mu    sync.Mutex
	chats map[int64]*hubChat
	tap   func(TurnEvent) // set by tests only: sees every event, in order, on the publishing goroutine
}

type hubChat struct {
	seq  int64
	ring []TurnEvent // oldest first, at most hubRing entries
	subs map[*hubSub]struct{}
}

type hubSub struct {
	ch chan TurnEvent
}

const (
	hubRing   = 256 // events kept per conversation for replay
	hubBuffer = 64  // per-subscriber queue; a subscriber that falls this far behind is closed
)

func newEventHub() *eventHub { return &eventHub{chats: map[int64]*hubChat{}} }

func (h *eventHub) chat(id int64) *hubChat {
	c := h.chats[id]
	if c == nil {
		c = &hubChat{subs: map[*hubSub]struct{}{}}
		h.chats[id] = c
	}
	return c
}

// publish stamps the event with the conversation and its next sequence number and delivers it.
func (h *eventHub) publish(chat int64, e TurnEvent) TurnEvent {
	h.mu.Lock()
	defer h.mu.Unlock()
	c := h.chat(chat)
	c.seq++
	e.Chat, e.Seq = chat, c.seq
	c.ring = append(c.ring, e)
	if len(c.ring) > hubRing {
		c.ring = append(c.ring[:0], c.ring[len(c.ring)-hubRing:]...)
	}
	if h.tap != nil {
		h.tap(e)
	}
	for s := range c.subs {
		select {
		case s.ch <- e:
		default: // too slow: close it; the client reconnects with Last-Event-ID and catches up from the ring
			delete(c.subs, s)
			close(s.ch)
		}
	}
	return e
}

// subscribe returns the events after sequence number `after` (replay) and a channel for the live ones. The channel
// is closed when the subscriber was too slow or cancel was called.
func (h *eventHub) subscribe(chat int64, after int64) (replay []TurnEvent, live <-chan TurnEvent, cancel func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	c := h.chat(chat)
	for _, e := range c.ring {
		if e.Seq > after {
			replay = append(replay, e)
		}
	}
	s := &hubSub{ch: make(chan TurnEvent, hubBuffer)}
	c.subs[s] = struct{}{}
	return replay, s.ch, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if _, ok := c.subs[s]; ok {
			delete(c.subs, s)
			close(s.ch)
		}
	}
}
