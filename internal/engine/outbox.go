package engine

import (
	"crypto/rand"
	"encoding/hex"
	"sync"
	"time"
)

// outbox keeps the files tools produced so a client can download them (GET /v1/files/{id}) after seeing the file
// event. It lives in memory, is bounded, and forgets files after a day: it is a hand-over point, not storage. The
// durable copy is wherever the tool put it (the dev container's workspace).
type outbox struct {
	mu    sync.Mutex
	files map[string]*outEntry
	order []string // oldest first
	bytes int
	now   func() time.Time
}

type outEntry struct {
	file OutFile
	chat int64
	at   time.Time
}

const (
	outboxMaxFiles = 64
	outboxMaxBytes = 200 << 20
	outboxTTL      = 24 * time.Hour
)

func newOutbox(now func() time.Time) *outbox { return &outbox{files: map[string]*outEntry{}, now: now} }

// add stores a copy-free reference to f and returns its id: 128 random bits, so ids cannot be guessed.
func (o *outbox) add(chat int64, f OutFile) string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	id := hex.EncodeToString(b[:])
	o.mu.Lock()
	defer o.mu.Unlock()
	o.expire()
	o.files[id] = &outEntry{file: f, chat: chat, at: o.now()}
	o.order = append(o.order, id)
	o.bytes += len(f.Data)
	for len(o.order) > outboxMaxFiles || (o.bytes > outboxMaxBytes && len(o.order) > 1) {
		o.drop(o.order[0])
	}
	return id
}

func (o *outbox) get(id string) (OutFile, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.expire()
	e := o.files[id]
	if e == nil {
		return OutFile{}, false
	}
	return e.file, true
}

func (o *outbox) expire() {
	cut := o.now().Add(-outboxTTL)
	for len(o.order) > 0 {
		e := o.files[o.order[0]]
		if e != nil && e.at.After(cut) {
			return
		}
		o.drop(o.order[0])
	}
}

func (o *outbox) drop(id string) {
	if e := o.files[id]; e != nil {
		o.bytes -= len(e.file.Data)
		delete(o.files, id)
	}
	for i, x := range o.order {
		if x == id {
			o.order = append(o.order[:i], o.order[i+1:]...)
			break
		}
	}
}
