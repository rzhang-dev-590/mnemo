package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"mnemo/internal/assets"
	"mnemo/internal/config"
	"mnemo/internal/llm"
	"mnemo/internal/memory"
	"mnemo/internal/prompt"
	"mnemo/internal/store"
	"mnemo/internal/style"
)

const describePrompt = "请完整转写图片中的文字；数学公式用 LaTeX 写出，看不清或不确定的符号用 [?] 标出，不要猜。" +
	"转写之后，用一两句话客观描述图片内容。只输出转写与描述。"

type Channel interface {
	Send(ctx context.Context, chat int64, text string) error
	Typing(ctx context.Context, chat int64)
}

// channel is the frontend as the engine sees it (nil when running API-only).
func (a *App) channel() Channel {
	if a.tg == nil {
		return nil
	}
	return a.tg
}

// Transcriber turns a voice note into text; Synthesizer turns a reply into audio (internal/speech implements both).
type Transcriber interface {
	Transcribe(ctx context.Context, audio []byte, name, language string) (string, error)
}
type Synthesizer interface {
	Synthesize(ctx context.Context, text, voice, format string) ([]byte, error)
}

// VoiceSender is implemented by the real Telegram client; test fakes may skip it.
type VoiceSender interface {
	SendVoice(ctx context.Context, chat int64, name string, data []byte) error
}

type Deps struct {
	Store  *store.Store
	Chat   llm.Completer
	Models []Backend // further selectable chat models (Chat is the one named "default")
	Maint  llm.Completer
	Vision llm.Completer // nil disables image reading
	Review llm.Completer // style review; nil uses Maint
	STT    Transcriber   // nil: voice messages are not understood
	TTS    Synthesizer   // nil: no voice replies
	Embed  llm.Embedder
	TG     Messenger
	Tasks  TaskManager // nil: tasks are kept in the data directory
	Now    func() time.Time
}

type App struct {
	cfg           *config.Config
	st            *store.Store
	chat          llm.Completer
	backends      []Backend // "default" first; see models.go
	vision        llm.Completer
	stt           Transcriber
	tts           Synthesizer
	ttsMode       atomic.Int32   // ttsOff / ttsAuto / ttsAlways, changed by /voice
	rnd           func() float64 // [0,1); tests override it (weighted voice mode)
	vmu           sync.Mutex
	vrun          map[int64]int // per chat: voice replies in a row (>0) or typed replies in a row (<0), see voicepick.go
	review        llm.Completer
	style         *style.Store
	reviewing     atomic.Bool
	emb           llm.Embedder
	mm            *memory.Manager
	hub           *eventHub // turn events for subscribed clients, see hub.go
	out           *outbox   // files produced by tools, for download by API clients, see outbox.go
	tg            Messenger
	now           func() time.Time
	tasks         TaskManager
	personaPath   string
	profilePath   string
	personaWarned atomic.Bool
	tr            *tracker
	httpc         *http.Client
	evMu          sync.Mutex
	evQ           map[string]*eventQueue // per plugin server: events waiting to be delivered, in order
	fetchc        *http.Client           // web_fetch (SEARCH_PROVIDER=searxng): guarded against internal addresses
	plug          *pluginSet             // tool plugin servers (PLUGIN_URLS), see plugins.go
	visionState   atomic.Int32           // visionUnknown / visionOK / visionBad, see visionprobe.go
	probeCode     func() string          // tests override the random probe code

	mu           sync.Mutex
	chatLocks    map[int64]*sync.Mutex
	lastActivity map[int64]time.Time
	turns        map[int64]int
	maintMu      sync.Mutex
	wg           sync.WaitGroup
	bg           context.Context
}

func New(cfg *config.Config, d Deps) (*App, error) {
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Tasks == nil {
		d.Tasks = storeTasks{d.Store}
	}
	a := &App{
		tasks: d.Tasks,
		cfg:   cfg, st: d.Store, chat: d.Chat, vision: d.Vision, emb: d.Embed, tg: d.TG, now: d.Now,
		personaPath:  filepath.Join(cfg.ConfigDir, "persona.md"),
		profilePath:  filepath.Join(cfg.ConfigDir, "profile.md"),
		chatLocks:    map[int64]*sync.Mutex{},
		lastActivity: map[int64]time.Time{},
		turns:        map[int64]int{},
		bg:           context.Background(),
		tr:           &tracker{st: d.Store},
		hub:          newEventHub(),
		out:          newOutbox(d.Now),
		httpc:        &http.Client{},
	}
	a.stt, a.tts = d.STT, d.TTS
	a.initBackends(d.Models)
	switch cfg.TTSMode {
	case "off":
		a.ttsMode.Store(ttsOff)
	case "always":
		a.ttsMode.Store(ttsAlways)
	case "weighted":
		a.ttsMode.Store(ttsWeighted)
	default:
		a.ttsMode.Store(ttsAuto)
	}
	a.review = d.Review
	if a.review == nil {
		a.review = d.Maint
	}
	sty, err := style.Open(filepath.Join(cfg.DataDir, "style.json"), d.Now)
	if err != nil {
		return nil, fmt.Errorf("cannot open style notes: %w", err)
	}
	a.style = sty
	a.plug = newPluginSet(cfg.PluginURLs)
	a.fetchc = newFetchClient(cfg.FetchAllowPrivate, a.checkFetchHost)
	for kind, c := range map[string]llm.Completer{"chat": d.Chat, "maint": d.Maint, "vision": d.Vision, "review": d.Review} {
		if cl, ok := c.(*llm.Client); ok && cl != nil {
			cl.OnUsage = a.tr.hook(kind)
		}
	}
	for _, b := range d.Models {
		if cl, ok := b.Chat.(*llm.Client); ok && cl != nil {
			cl.OnUsage = a.tr.hook("chat")
		}
	}
	maintModel := cfg.Maint.Model
	a.mm = &memory.Manager{St: d.Store, Emb: d.Embed, Maint: d.Maint, MaintModel: maintModel, Cfg: cfg, Now: d.Now}
	if err := a.seedFiles(); err != nil {
		return nil, err
	}
	return a, nil
}

// seedFiles creates the example persona.md / profile.md when they live in the data directory (the default).
// A separate CONFIG_DIR belongs to the user and is never written to: missing files simply mean built-in defaults.
func (a *App) seedFiles() error {
	if err := os.MkdirAll(a.cfg.DataDir, 0o700); err != nil {
		return err
	}
	if a.cfg.ConfigDir == a.cfg.DataDir {
		if _, err := os.Stat(a.personaPath); os.IsNotExist(err) {
			if err := os.WriteFile(a.personaPath, []byte(assets.PersonaExample), 0o600); err != nil {
				return err
			}
		}
		if _, err := os.Stat(a.profilePath); os.IsNotExist(err) {
			if err := os.WriteFile(a.profilePath, []byte(assets.ProfileExample), 0o600); err != nil {
				return err
			}
		}
	}
	b, err := os.ReadFile(a.profilePath)
	if err != nil {
		if !os.IsNotExist(err) {
			slog.Warn("cannot read profile.md; check its permissions (the container user needs read access, e.g. chmod 644)", "err", err)
		}
		return nil
	}
	// Seed the core profile only from a profile.md the user actually edited (not the placeholder).
	text := strings.TrimSpace(string(b))
	if a.st.Core() == "" && text != "" && text != strings.TrimSpace(assets.ProfileExample) {
		return a.st.SetCore(text, "seed from profile.md")
	}
	return nil
}

// loadPersona reads persona.md on every turn, so edits take effect on the next message. A missing or
// unreadable file falls back to the built-in example persona.
func (a *App) loadPersona() string {
	b, err := os.ReadFile(a.personaPath)
	if err == nil {
		return string(b)
	}
	if !os.IsNotExist(err) && a.personaWarned.CompareAndSwap(false, true) {
		slog.Warn("cannot read persona.md; using the built-in default persona (check file permissions, e.g. chmod 644)", "err", err)
	}
	return assets.PersonaExample
}

// ---------------------------------------------------------------- main loop

func (a *App) Run(ctx context.Context) error {
	a.bg = ctx
	offset := a.st.Offset()
	a.goBG(func() { a.maintenanceLoop(ctx) })
	if a.cfg.AutoReembed {
		a.goBG(func() {
			if n := a.mm.NeedReembed(); n > 0 {
				slog.Info("re-embedding memories for the current embedding model", "count", n)
				a.maintMu.Lock()
				defer a.maintMu.Unlock()
				if done, err := a.mm.Reembed(ctx); err != nil {
					slog.Warn("re-embed failed", "done", done, "err", err)
				}
			}
		})
	}
	if a.vision != nil && a.cfg.VisionProbe {
		a.goBG(func() { a.startupProbe(ctx) })
	}
	if len(a.cfg.PluginURLs) > 0 {
		a.goBG(func() {
			slog.Info("plugins", "status", a.discoverAll(ctx))
			a.emit("startup", a.defaultChat(), nil)
		})
	}
	if a.cfg.APIAddr != "" {
		a.goBG(func() {
			if err := a.serveAPI(ctx); err != nil {
				slog.Error("API server stopped", "err", err)
			}
		})
	}
	if a.tg == nil {
		slog.Info("running API-only (no TELEGRAM_TOKEN)")
		<-ctx.Done()
		a.drain()
		return nil
	}
	a.pollTelegram(ctx, offset)
	a.drain()
	return nil
}

func (a *App) drain() {
	done := make(chan struct{})
	go func() { a.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		slog.Warn("shutdown: background work still running after 20s")
	}
}

func (a *App) heartbeat() {
	_ = os.WriteFile(filepath.Join(a.cfg.DataDir, ".heartbeat"), []byte(fmt.Sprint(a.now().Unix())), 0o600)
}

func (a *App) goBG(f func()) {
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		defer func() {
			if r := recover(); r != nil {
				slog.Error("background task panicked", "panic", r)
			}
		}()
		f()
	}()
}

// Wait blocks until all in-flight background work finishes (used by tests).
func (a *App) Wait() { a.wg.Wait() }

func (a *App) chatLock(chat int64) *sync.Mutex {
	a.mu.Lock()
	defer a.mu.Unlock()
	l := a.chatLocks[chat]
	if l == nil {
		l = &sync.Mutex{}
		a.chatLocks[chat] = l
	}
	return l
}

func (a *App) touch(chat int64) {
	a.mu.Lock()
	a.lastActivity[chat] = a.now()
	a.mu.Unlock()
}

func (a *App) send(ctx context.Context, chat int64, text string) {
	if err := a.channel().Send(ctx, chat, text); err != nil {
		slog.Warn("send failed", "err", err)
	}
}

// RichSender is implemented by the real Telegram client; test fakes may skip it.
type RichSender interface {
	SendRich(ctx context.Context, chat int64, text string) error
}

// sendReply delivers model-written text. With TELEGRAM_RICH on and a client that supports it, the text goes out as a
// rich message (tables, LaTeX); anything else — status lines, errors, receipts — keeps using plain send.
func (a *App) sendReply(ctx context.Context, chat int64, text string) {
	if a.cfg.TGRich {
		if rs, ok := a.channel().(RichSender); ok {
			if err := rs.SendRich(ctx, chat, text); err != nil {
				slog.Warn("rich send failed", "err", err)
			}
			return
		}
	}
	a.send(ctx, chat, text)
}

// ---------------------------------------------------------------- one chat turn

// Image is an image attached to a request.
type Image struct {
	Data []byte
	Mime string
}

var (
	errVisionOff = errors.New("当前没有启用读图后端（设置 VISION_ENABLED=true，并确保模型支持图片输入）")
	errEmpty     = errors.New("模型没有返回内容，请再说一次")
)

// Respond runs one conversation turn for a chat (memory retrieval, prompt, model call, persona,
// persistence, background maintenance scheduling). Callers must hold chatLock(chat). Frontend-independent.
func (a *App) Respond(ctx context.Context, chat int64, text string, imgs []Image) (string, error) {
	r, err := a.RespondTools(ctx, chat, text, imgs, TurnOpts{})
	return r.Text, err
}

// TurnOpts carries the tool-calling state of an API request.
type TurnOpts struct {
	Tools json.RawMessage // tools declared by the client (OpenAI format)
	Tail  []llm.Message   // the client's messages after the user message: assistant tool_calls + tool results

	Deliver bool // the frontend can send files produced by plugin tools (Telegram)
	Voice   bool // the frontend can send voice messages, so the send_voice tool is offered (Telegram)

	// Instruction makes this a scheduled turn: nobody just spoke. The text is shown to the model as the latest
	// message but is never stored as something the user said; only the reply joins the conversation.
	Instruction string

	// Stream asks for the reply to be delivered as delta events while the model writes it (when the backend supports it).
	Stream bool

	// OnEvent, if set, is called for every tool call, tool result, produced file and the final text of the turn.
	OnEvent func(TurnEvent)

	// Outbox marks a turn started through the client API: files tools produce are kept for download (GET /v1/files/{id})
	// and plugin notices become events, instead of going to Telegram.
	Outbox bool

	// Model names the chat backend for this turn (see models.go); empty means the conversation's own choice.
	Model string

	// Voiceover, if set, is asked once the reply is final (before the text event goes out) whether to speak it. It gets the
	// reply and the function that delivers audio on this turn, and says whether the reply was spoken and whether the text
	// should be treated as only a transcript.
	Voiceover func(ctx context.Context, r Reply, send voiceFn) (spoken, voiceOnly bool)
}

// Reply is a final text answer, or (ToolCalls set) a request for the client to run tools and call again.
type Reply struct {
	Text      string
	ToolCalls json.RawMessage
	Reasoning string
	Files     []OutFile // produced by plugin tools during the turn, to be delivered by the frontend
	VoiceSent bool      // she already sent a voice message herself (send_voice) this turn
	VoiceLean int       // +1 / -1: she asked for voice / text with a leading [[语音]] / [[文字]] (a nudge for TTS_MODE=weighted)
	VoiceName string    // the voice she picked with a leading [[声:name]] (empty = default)
	Usage     llm.Usage // tokens spent by the model calls of this turn
}

func (a *App) describeImages(ctx context.Context, imgs []Image) (string, error) {
	if a.vision == nil {
		return "", errVisionOff
	}
	if a.visionState.Load() == visionBad {
		return "", errVisionBad
	}
	var parts []string
	for _, im := range imgs {
		desc, err := a.vision.Complete(ctx, []llm.Message{llm.Image(describePrompt, im.Data, im.Mime)}, 0.1)
		if err != nil {
			return "", fmt.Errorf("读图失败：%w", err)
		}
		parts = append(parts, "[用户发送了一张图片。图片内容转写：\n"+desc+"\n]")
	}
	return strings.Join(parts, "\n"), nil
}

func countRounds(tail []llm.Message) int {
	n := 0
	for _, m := range tail {
		if m.Role == "assistant" && len(m.ToolCalls) > 0 {
			n++
		}
	}
	return n
}

// finishNow is sent when the cap is reached: no tools are offered, so the model can only report. The report is stored like any
// reply, so it is what the next turn ("继续") starts from; tool results themselves are not carried over.
const finishNow = "本轮工具调用次数已用完，现在不能再调用任何工具。请直接汇报：已经完成了什么（含关键文件路径或结果）、目前卡在哪或做到哪一步、" +
	"下一步打算做什么。不要假装已经做完。用户回复“继续”后，你会在新的一轮里接着做。"

// graceNotice is sent once when the turn enters its last few rounds, so the model can wrap up instead of being cut off.
func graceNotice(left int) string {
	return fmt.Sprintf("提示：本轮最多还能再调用 %d 次工具。请把剩下的步骤合并成尽量少的调用；如果做不完，就在最后留出一次回复，"+
		"汇报已完成的部分、当前状态和下一步，用户说“继续”后再接着做。", left)
}

// RespondTools is Respond with tool calling. When opts.Tail is non-empty and the chat's last stored message is
// still the user message of this turn, the turn continues (the user message is not stored again).
func (a *App) RespondTools(ctx context.Context, chat int64, text string, imgs []Image, opts TurnOpts) (Reply, error) {
	own := opts.OnEvent // every turn, from any frontend, also goes to the subscribers of its conversation
	opts.OnEvent = func(e TurnEvent) {
		a.hub.publish(chat, e)
		if own != nil {
			own(e)
		}
	}
	tr := &turnTrace{}
	ctx, sink := llm.WithUsageSink(ctx)
	r, err := a.respondTools(ctx, chat, text, imgs, opts, tr)
	r.Usage, _ = sink.Total()
	a.finishTrace(chat, tr, err)
	if tr.turn != 0 && !tr.handoff && (tr.limited || err != nil) {
		a.resumeAfterInterruption(chat)
	}
	return r, err
}

func (a *App) respondTools(ctx context.Context, chat int64, text string, imgs []Image, opts TurnOpts, tr *turnTrace) (Reply, error) {
	var composed string
	var userID int64
	cont := false
	if len(opts.Tail) > 0 && opts.Instruction == "" {
		if u, ok := a.st.LastByRole(chat, "user", 0); ok {
			if as, hasA := a.st.LastByRole(chat, "assistant", 0); !hasA || as.ID < u.ID {
				composed, userID, cont = u.Content, u.ID, true
			}
		}
	}
	if opts.Instruction != "" {
		composed = opts.Instruction
	} else if !cont {
		composed = text
		if len(imgs) > 0 {
			desc, err := a.describeImages(ctx, imgs)
			if err != nil {
				return Reply{}, err
			}
			composed = strings.TrimSpace(desc + "\n" + text)
		}
		if composed == "" {
			return Reply{}, errors.New("empty message")
		}
		id, err := a.st.AddMessage(chat, "user", composed)
		if err != nil {
			return Reply{}, fmt.Errorf("无法保存消息：%w", err)
		}
		userID = id
		opts.emitTurn(TurnEvent{Kind: EvUser, Text: composed})
	}
	if tr.base = userID; tr.base == 0 {
		tr.base = a.lastMsgID(chat) // a scheduled turn follows whatever was said last
	}
	query := composed
	if len([]rune(composed)) < 12 {
		if prev, ok := a.st.LastByRole(chat, "user", userID); ok {
			query = prev.Content + "\n" + composed
		}
	}
	mems, err := a.mm.Retrieve(ctx, query, 0)
	if err != nil { // the embedding service being down must not stop the conversation
		slog.Warn("memory retrieval failed; continuing without memories", "err", err)
		mems = nil
	}
	persona := a.loadPersona()
	var recent []store.Message
	for _, m := range a.st.Unsummarized(chat) {
		if m.ID != userID {
			recent = append(recent, m)
		}
	}
	// Budget 1.5x: the window is trimmed in batches by RollSummary (at 1.25x, down to 0.6x) instead of by one
	// message per turn, which would change the prompt prefix every turn and defeat the provider's prefix cache.
	msgs := prompt.Build(prompt.Input{
		Persona: persona, Style: a.style.Text(), Core: a.st.Core(), Summary: a.st.Summary(chat), Pins: a.st.Pins(),
		Recent: recent, RecentBudget: a.cfg.RecentTokens * 3 / 2, Memories: mems, Learning: a.st.ListLearning(8),
		Tasks:    prompt.FormatTasks(a.tasks.List(chat, false), a.cfg.Loc),
		Progress: prompt.FormatProgress(a.st.ToolProgress(chat, 3)),
		Now:      a.now().In(a.cfg.Loc), UserText: composed,
	})
	msgs = append(msgs, opts.Tail...)

	a.ensurePlugins(ctx)
	ts := &turnState{chat: chat, deliver: (opts.Deliver && a.canSendFiles()) || opts.Outbox, outbox: opts.Outbox, voice: opts.Voice && (a.voiceReady() || opts.Outbox && a.tts != nil)}
	if opts.Outbox {
		ts.sendVoice = a.outboxVoice(chat, opts)
	}
	if opts.Deliver {
		ts.notify = func(s string) { a.send(ctx, chat, s) }
	}
	if opts.Outbox {
		ts.notify = func(s string) { opts.emitTurn(TurnEvent{Kind: EvNotice, Text: s}) }
	}
	tools, err := a.mergeTools(opts.Tools)
	if err != nil {
		return Reply{}, err
	}
	if ts.voice {
		var arr []json.RawMessage
		if len(tools) > 0 {
			_ = json.Unmarshal(tools, &arr)
		}
		tools, _ = json.Marshal(append(arr, a.voiceToolDef()))
	}
	if ts.voice && a.ttsMode.Load() == ttsWeighted && a.cfg.TTSAdapt {
		msgs = append(msgs, llm.Text("system", leanNote))
	}
	if ts.voice && len(a.cfg.TTSVoices) > 1 {
		msgs = append(msgs, llm.Text("system", a.voiceChoiceNote()))
	}
	be := a.backendFor(chat, opts.Model)
	tc, canTools := be.Chat.(llm.ToolCompleter)
	if len(tools) > 0 && !canTools {
		if len(opts.Tools) > 0 {
			return Reply{}, errors.New("the chat backend does not support tools")
		}
		tools = nil
	}
	rounds := countRounds(opts.Tail)
	var res llm.Result
	nudged, warned := false, false
	live := &liveSink{}
	for {
		limited := rounds >= a.cfg.MaxToolRounds
		if limited {
			tr.limited = true
			msgs = append(msgs, llm.Text("system", finishNow))
		} else if g := min(a.cfg.ToolGraceRounds, a.cfg.MaxToolRounds/2); len(tools) > 0 && !warned && g > 0 && rounds >= a.cfg.MaxToolRounds-g {
			warned = true // once per turn, so the prompt prefix stays stable afterwards
			msgs = append(msgs, llm.Text("system", graceNotice(a.cfg.MaxToolRounds-rounds)))
		}
		if live.sent {
			opts.emitTurn(TurnEvent{Kind: EvReset}) // the previous round's preview was not the final answer
			live = &liveSink{}
		}
		sc, canStream := be.Chat.(llm.StreamCompleter)
		streaming := opts.Stream && canStream
		onText := func(p string) {
			if v := live.lt.push(p); v != "" {
				live.sent = true
				opts.emitTurn(TurnEvent{Kind: EvDelta, Text: v})
			}
		}
		switch {
		case streaming && !limited: // tools are offered when there are any
			res, err = sc.CompleteStream(ctx, msgs, tools, a.cfg.Temperature, onText)
		case streaming: // at the cap no tools are offered
			res, err = sc.CompleteStream(ctx, msgs, nil, a.cfg.Temperature, onText)
			res.ToolCalls = nil
		case len(tools) > 0 && !limited: // at the cap no tools are offered, so the model can only answer
			res, err = tc.CompleteTools(ctx, msgs, tools, a.cfg.Temperature)
		default:
			res.Text, err = be.Chat.Complete(ctx, msgs, a.cfg.Temperature)
			res.ToolCalls = nil
		}
		if err != nil {
			return Reply{}, err
		}
		if len(res.ToolCalls) == 0 {
			if len(tools) > 0 && !nudged && !limited && promisesAction(res.Text) {
				nudged = true // once per turn; the announcement itself is never shown or stored
				slog.Info("model announced an action without calling a tool; nudging")
				msgs = append(msgs, llm.Message{Role: "assistant", Content: res.Text, ReasoningContent: res.Reasoning}, llm.Text("system", noActionNudge))
				continue
			}
			break
		}
		if limited {
			return Reply{}, errors.New("model kept requesting tools after the limit")
		}
		var calls []toolCall
		if err := json.Unmarshal(res.ToolCalls, &calls); err != nil || len(calls) == 0 {
			return Reply{}, errors.New("malformed tool_calls from model")
		}
		allBuiltin := true
		for _, c := range calls {
			if !a.isBuiltin(c.Function.Name) {
				allBuiltin = false
			}
		}
		if !allBuiltin { // the client runs these; it will call again with the results
			tr.handoff = true
			return Reply{Text: res.Text, ToolCalls: res.ToolCalls, Reasoning: res.Reasoning}, nil
		}
		msgs = append(msgs, llm.Message{Role: "assistant", Content: res.Text, ToolCalls: res.ToolCalls, ReasoningContent: res.Reasoning})
		for _, c := range calls {
			opts.emitTurn(TurnEvent{Kind: EvToolCall, CallID: c.ID, Name: c.Function.Name, Args: c.Function.Arguments})
			nfiles, began := len(ts.files), a.now()
			out := a.runTool(ctx, c, ts)
			a.recordCall(chat, tr, c, out, a.now().Sub(began))
			opts.emitTurn(TurnEvent{Kind: EvToolResult, CallID: c.ID, Name: c.Function.Name, Text: truncate(out, resultPreviewRunes), Elapsed: a.now().Sub(began)})
			for _, f := range ts.files[nfiles:] {
				opts.emitTurn(TurnEvent{Kind: EvFile, CallID: c.ID, Name: f.Name, Mime: f.Mime, Size: len(f.Data), FileID: a.out.add(chat, f)})
			}
			msgs = append(msgs, llm.Message{Role: "tool", ToolCallID: c.ID, Content: out})
		}
		rounds++
	}
	reply := prompt.StripProgress(a.rescueVoiceMarker(ctx, res.Text, ts))
	reply, vname := stripVoiceName(reply, a.voiceNames())
	reply, lean := stripLean(reply)
	if vname == "" { // the two markers may come in either order
		reply, vname = stripVoiceName(reply, a.voiceNames())
	}
	if reply == "" && len(ts.spoken) == 0 {
		return Reply{}, errEmpty
	}
	stored := reply
	if len(ts.spoken) > 0 { // keep what she said aloud in the history, so she remembers it
		stored = "（发了语音：" + strings.Join(ts.spoken, " / ") + "）"
		if reply != "" {
			stored += "\n" + reply
		}
	}
	if _, err := a.st.AddMessage(chat, "assistant", stored); err != nil {
		slog.Warn("saving reply failed", "err", err)
	}
	a.mm.Touch(mems)

	a.mu.Lock()
	a.turns[chat]++
	due := a.turns[chat] >= a.cfg.ExtractEvery
	if due {
		a.turns[chat] = 0
	}
	a.mu.Unlock()
	if due {
		a.goBG(func() {
			if _, err := a.runMaintenance(a.bg, chat, false); err != nil {
				slog.Warn("maintenance failed", "err", err)
			}
		})
	}
	final := Reply{Text: reply, Files: ts.files, VoiceSent: len(ts.spoken) > 0, VoiceLean: lean, VoiceName: vname}
	ev := TurnEvent{Kind: EvText, Text: reply}
	if opts.Voiceover != nil {
		ev.Spoken, ev.VoiceOnly = opts.Voiceover(ctx, final, ts.voiceSender(a))
	}
	opts.emitTurn(ev)
	return final, nil
}

func truncate(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// voiceMarkerRe matches the history note "（发了语音：……）" at the start of a reply. The history stores that note for the
// voice messages she sent, and she sometimes copies it into her text instead of calling send_voice.
var voiceMarkerRe = regexp.MustCompile(`(?s)^\s*[（(〔\[]\s*(?:send_voice\s*)?(?:已)?(?:发了?|发出)语音\s*[：:]\s*(.*?)\s*[）)〕\]]\s*`)

// rescueVoiceMarker turns a copied "（发了语音：X）" into what she meant: X is spoken (when she can speak and has not
// already) and the note never reaches the user as text. If speaking is impossible or fails, X is shown as text.
func (a *App) rescueVoiceMarker(ctx context.Context, text string, ts *turnState) string {
	m := voiceMarkerRe.FindStringSubmatch(text)
	if m == nil {
		return text
	}
	inner, rest := strings.TrimSpace(m[1]), strings.TrimSpace(text[len(m[0]):])
	switch {
	case inner == "":
		return rest
	case len(ts.spoken) > 0: // she did call the tool this turn; the note is just noise
		return rest
	case ts.voice && a.speakVia(ctx, ts.chat, inner, "", ts.voiceSender(a)):
		slog.Info("voice note written as text instead of calling send_voice; spoke it")
		ts.spoken = append(ts.spoken, inner)
		return rest
	}
	return strings.TrimSpace(inner + "\n" + rest)
}
