package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

// A server started from mcp.json must not see the host's secrets (LLM_*, API_KEY, TELEGRAM_TOKEN ...): it gets a
// minimal environment plus what the user wrote under "env".
var inheritedEnv = []string{"HOME", "LOGNAME", "PATH", "SHELL", "TERM", "USER", "LANG", "LC_ALL", "TMPDIR", "TZ", "SYSTEMROOT", "APPDATA", "USERPROFILE"}

const maxLine = 64 << 20

type stdioT struct {
	name string
	cmd  *exec.Cmd
	in   io.WriteCloser
	wmu  sync.Mutex // one writer at a time

	mu      sync.Mutex
	pending map[int64]chan rpcMsg
	next    int64
	dead    error
	done    chan struct{}
}

func startStdio(s Server, getenv func(string) (string, bool)) (*stdioT, error) {
	args := make([]string, len(s.Args))
	for i, a := range s.Args {
		v, err := expand(a, getenv)
		if err != nil {
			return nil, err
		}
		args[i] = v
	}
	env := []string{}
	for _, k := range inheritedEnv {
		if v, ok := getenv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	for k, v := range s.Env {
		ev, err := expand(v, getenv)
		if err != nil {
			return nil, fmt.Errorf("env %s: %w", k, err)
		}
		env = append(env, k+"="+ev)
	}
	cmd := exec.Command(s.Command, args...)
	cmd.Env = env
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	errp, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("cannot start %q: %w", s.Command, err)
	}
	t := &stdioT{name: s.Name, cmd: cmd, in: in, pending: map[int64]chan rpcMsg{}, done: make(chan struct{})}
	go func() { // the server's own log: keep it out of the conversation, but let the operator find it
		sc := bufio.NewScanner(errp)
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		for sc.Scan() {
			slog.Debug("mcp server stderr", "server", s.Name, "line", sc.Text())
		}
	}()
	go t.readLoop(out)
	return t, nil
}

func (t *stdioT) readLoop(r io.Reader) {
	br := bufio.NewReaderSize(r, 64<<10)
	var err error
	for {
		var line []byte
		line, err = br.ReadBytes('\n')
		if len(line) > maxLine {
			err = errors.New("message too large")
		}
		if len(strings.TrimSpace(string(line))) > 0 {
			var m rpcMsg
			if json.Unmarshal(line, &m) == nil { // anything else on stdout (a stray log line) is ignored
				t.dispatch(m)
			}
		}
		if err != nil {
			break
		}
	}
	if err == io.EOF {
		err = errors.New("the server exited")
	}
	t.mu.Lock()
	t.dead = err
	close(t.done)
	t.mu.Unlock()
	_ = t.cmd.Wait()
}

func (t *stdioT) dispatch(m rpcMsg) {
	switch {
	case m.isRequest():
		r := replyTo(&m)
		_ = t.write(r)
	case m.isResponse():
		id, err := strconv.ParseInt(string(m.ID), 10, 64)
		if err != nil {
			return
		}
		t.mu.Lock()
		ch := t.pending[id]
		delete(t.pending, id)
		t.mu.Unlock()
		if ch != nil {
			ch <- m
		}
	}
	// notifications (tools/list_changed, progress, logging) need no action: the tool list is refreshed on /plugins reload
}

func (t *stdioT) write(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	t.wmu.Lock()
	defer t.wmu.Unlock()
	_, err = t.in.Write(append(b, '\n'))
	return err
}

func (t *stdioT) alive() bool {
	select {
	case <-t.done:
		return false
	default:
		return true
	}
}

func (t *stdioT) deadErr() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.dead != nil {
		return t.dead
	}
	return errors.New("the server exited")
}

func (t *stdioT) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	t.mu.Lock()
	if t.dead != nil {
		t.mu.Unlock()
		return nil, t.dead
	}
	t.next++
	id := t.next
	ch := make(chan rpcMsg, 1)
	t.pending[id] = ch
	t.mu.Unlock()
	forget := func() {
		t.mu.Lock()
		delete(t.pending, id)
		t.mu.Unlock()
	}
	p, _ := json.Marshal(params)
	if params == nil {
		p = nil
	}
	if err := t.write(rpcMsg{JSONRPC: "2.0", ID: json.RawMessage(strconv.FormatInt(id, 10)), Method: method, Params: p}); err != nil {
		forget()
		return nil, fmt.Errorf("write to the server failed: %w", err)
	}
	select {
	case m := <-ch:
		if m.Error != nil {
			return nil, m.Error
		}
		return m.Result, nil
	case <-ctx.Done():
		forget()
		_ = t.notify(context.Background(), "notifications/cancelled", map[string]any{"requestId": id, "reason": "client gave up"})
		return nil, ctx.Err()
	case <-t.done:
		forget()
		return nil, t.deadErr()
	}
}

func (t *stdioT) notify(_ context.Context, method string, params any) error {
	p, _ := json.Marshal(params)
	if params == nil {
		p = nil
	}
	return t.write(rpcMsg{JSONRPC: "2.0", Method: method, Params: p})
}

func (t *stdioT) close() {
	_ = t.in.Close() // the polite way to stop a stdio server is to close its stdin
	select {
	case <-t.done:
	case <-time.After(2 * time.Second):
		_ = t.cmd.Process.Kill()
		<-t.done
	}
}
