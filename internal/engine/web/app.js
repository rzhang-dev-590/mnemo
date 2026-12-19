'use strict';
// mnemo web page: talks to the same client API as any other frontend (see README, "Client API").
// Everything the model or a tool says is put on the page with textContent, never as HTML.
(function () {
  const $ = (id) => document.getElementById(id);
  const log = $('log'), box = $('box');
  const store = {
    get(k) { try { return localStorage.getItem(k) || ''; } catch (e) { return ''; } },
    set(k, v) { try { v ? localStorage.setItem(k, v) : localStorage.removeItem(k); } catch (e) {} },
  };
  let key = store.get('mnemo.key');
  let chat = store.get('mnemo.chat');
  let gen = 0;            // bumped to stop the running stream (chat switch, logout)
  let abort = null;
  let lastSeq = 0;        // last event id seen in this conversation
  let live = null;        // the assistant bubble being written
  let oldest = 0;         // smallest message id on the page, for paging back
  const tools = new Map(); // call id -> {sum, pre}

  function headers(extra) {
    const h = Object.assign({ Authorization: 'Bearer ' + key }, extra || {});
    if (chat) h['X-Mnemo-Chat'] = chat;
    return h;
  }
  async function api(path, opts) {
    opts = opts || {};
    opts.headers = headers(opts.headers);
    const r = await fetch(path, opts);
    if (r.status === 401) { logout(); throw new Error('密钥不对或已失效'); }
    return r;
  }

  // ---- rendering -----------------------------------------------------------
  function el(tag, cls, text) {
    const e = document.createElement(tag);
    if (cls) e.className = cls;
    if (text !== undefined) e.textContent = text;
    return e;
  }
  function nearBottom() { return log.scrollHeight - log.scrollTop - log.clientHeight < 80; }
  function add(node, stick) {
    const follow = stick !== false && nearBottom();
    log.appendChild(node);
    if (follow) log.scrollTop = log.scrollHeight;
    return node;
  }
  // Plain text with ``` code fences; nothing else is interpreted.
  function fill(node, text) {
    node.textContent = '';
    const parts = String(text).split(/```[^\n]*\n?/);
    parts.forEach((p, i) => {
      if (i % 2 === 1) node.appendChild(el('pre', 'code', p.replace(/\n$/, '')));
      else if (p) node.appendChild(document.createTextNode(p));
    });
  }
  function bubble(role, text) { const b = el('div', 'msg ' + role); fill(b, text); return b; }
  function say(text, err) { return add(el('div', 'sys' + (err ? ' err' : ''), text)); }
  function toolPreview(s, n) { s = String(s || ''); return s.length > n ? s.slice(0, n) + '…' : s; }

  // ---- history -------------------------------------------------------------
  async function loadHistory(before) {
    const q = '/v1/history?limit=30' + (before ? '&before=' + before : '');
    const r = await api(q);
    if (!r.ok) { say('读取历史失败（' + r.status + '）', true); return; }
    const page = await r.json();
    const old = document.getElementById('olderBtn');
    if (old) old.remove();
    const anchor = log.firstChild;
    const frag = document.createDocumentFragment();
    if (page.has_more) {
      const b = el('button', 'more', '加载更早的消息'); b.id = 'olderBtn';
      b.onclick = () => loadHistory(oldest);
      frag.appendChild(b);
    }
    (page.data || []).forEach((m) => {
      frag.appendChild(bubble(m.role === 'user' ? 'user' : 'bot', m.content));
    });
    if (page.data && page.data.length) oldest = page.data[0].id;
    const h = log.scrollHeight;
    log.insertBefore(frag, anchor);
    log.scrollTop = before ? log.scrollHeight - h : log.scrollHeight;
  }

  // ---- event stream --------------------------------------------------------
  function setStatus(on) { $('status').className = 'dot' + (on ? '' : ' off'); $('status').title = on ? '已连接' : '重连中…'; }
  const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

  function handleEvent(e) {
    switch (e.kind) {
      case 'user':
        live = null;
        add(bubble('user', e.text));
        break;
      case 'delta':
        if (!live) live = add(bubble('bot live', ''));
        live.dataset.raw = (live.dataset.raw || '') + e.text;
        fill(live, live.dataset.raw);
        if (nearBottom()) log.scrollTop = log.scrollHeight;
        break;
      case 'reset':
        if (live) { live.remove(); live = null; }
        break;
      case 'tool_call': {
        if (live) { live.remove(); live = null; } // a preview that led into a tool call is not part of the answer
        const d = el('details', 'tool');
        const sum = el('summary', '', '🔧 ' + e.name + ' …');
        const pre = el('pre', '', toolPreview(e.args, 600));
        d.append(sum, pre);
        tools.set(e.call_id, { sum, pre, name: e.name });
        add(d);
        break;
      }
      case 'tool_result': {
        const t = tools.get(e.call_id);
        if (t) {
          t.sum.textContent = '🔧 ' + t.name + ' · ' + ((e.elapsed_ms || 0) / 1000).toFixed(1) + 's';
          t.pre.textContent += '\n→ ' + e.text;
          if (t.name.indexOf('task_') === 0) loadTasks();
        }
        break;
      }
      case 'file': {
        if (e.voice) { playVoice(e); break; }
        const a = el('a', 'file', '📎 ' + e.name + (e.size ? ' (' + Math.ceil(e.size / 1024) + ' KB)' : ''));
        a.onclick = () => download(e.file_id, e.name);
        const s = el('div', 'sys'); s.appendChild(a); add(s);
        break;
      }
      case 'text':
        if (live) { live.classList.remove('live'); live.dataset.raw = e.text; fill(live, e.text); live = null; }
        else add(bubble('bot', e.text));
        break;
      case 'notice': say(e.text); break;
      case 'error': live = null; say(e.text, true); break;
    }
  }
  function handleFrame(frame) {
    let data = '', id = 0;
    frame.split('\n').forEach((l) => {
      if (l.startsWith('data:')) data += l.slice(5).trimStart();
      else if (l.startsWith('id:')) id = parseInt(l.slice(3), 10) || 0;
    });
    if (!data) return;
    let e; try { e = JSON.parse(data); } catch (x) { return; }
    if (id) lastSeq = Math.max(lastSeq, id);
    handleEvent(e);
  }
  async function follow(myGen) {
    let wait = 500;
    while (myGen === gen) {
      abort = new AbortController();
      try {
        // First connection: only what happens from now on (history comes from /v1/history).
        const first = lastSeq === 0;
        const h = headers(first ? {} : { 'Last-Event-ID': String(lastSeq) });
        const r = await fetch('/v1/stream' + (first ? '?after=9007199254740991' : ''), { headers: h, signal: abort.signal });
        if (r.status === 401) { logout(); return; }
        if (!r.ok || !r.body) throw new Error('HTTP ' + r.status);
        setStatus(true); wait = 500;
        const reader = r.body.getReader(), dec = new TextDecoder();
        let buf = '';
        for (;;) {
          const { value, done } = await reader.read();
          if (done) break;
          buf += dec.decode(value, { stream: true });
          let i;
          while ((i = buf.indexOf('\n\n')) >= 0) { handleFrame(buf.slice(0, i)); buf = buf.slice(i + 2); }
        }
      } catch (e) { if (myGen !== gen) return; }
      if (myGen !== gen) return;
      setStatus(false);
      await sleep(wait); wait = Math.min(wait * 2, 8000);
    }
  }
  function startStream() { gen++; if (abort) abort.abort(); lastSeq = 0; follow(gen); }

  // ---- actions -------------------------------------------------------------
  // A spoken reply: fetched with the key (the audio element cannot send a header), then played from a local URL.
  async function playVoice(e) {
    const row = el('div', 'sys', '🔊 ' + e.name);
    add(row);
    try {
      const r = await api('/v1/files/' + encodeURIComponent(e.file_id));
      if (!r.ok) throw new Error('下载语音失败（' + r.status + '）');
      const au = document.createElement('audio');
      au.controls = true; au.src = URL.createObjectURL(await r.blob());
      row.textContent = ''; row.appendChild(au);
    } catch (err) { row.textContent = err.message; row.classList.add('err'); }
  }
  async function download(id, name) {
    try {
      const r = await api('/v1/files/' + encodeURIComponent(id));
      if (!r.ok) { say('下载失败（' + r.status + '），文件可能已过期', true); return; }
      const url = URL.createObjectURL(await r.blob());
      const a = document.createElement('a'); a.href = url; a.download = name || 'file'; a.click();
      setTimeout(() => URL.revokeObjectURL(url), 10000);
    } catch (e) { say(e.message, true); }
  }
  async function send() {
    const text = box.value.trim();
    if (!text) return;
    box.value = ''; resize();
    try {
      if (text.startsWith('/')) {
        add(bubble('user', text));
        const r = await api('/v1/command', { method: 'POST', body: JSON.stringify({ text }) });
        const out = await r.json();
        if (!r.ok) say((out.error && out.error.message) || '命令失败', true);
        else add(bubble('bot', out.text || '（没有输出）'));
        return;
      }
      const r = await api('/v1/messages', { method: 'POST', body: JSON.stringify({ text }) });
      if (!r.ok) { const o = await r.json().catch(() => ({})); say((o.error && o.error.message) || '发送失败', true); }
    } catch (e) { say(e.message, true); }
  }
  async function upload(file) {
    if (!file) return;
    const fd = new FormData();
    fd.append('file', file); if (box.value.trim()) { fd.append('text', box.value.trim()); box.value = ''; resize(); }
    say('上传 ' + file.name + ' …');
    try {
      const r = await api('/v1/files', { method: 'POST', body: fd });
      if (!r.ok) { const o = await r.json().catch(() => ({})); say((o.error && o.error.message) || '上传失败（' + r.status + '）', true); }
    } catch (e) { say(e.message, true); }
  }
  function resize() { box.style.height = 'auto'; box.style.height = Math.min(box.scrollHeight, window.innerHeight * 0.4) + 'px'; }

  // ---- model choice: only shown when the server has more than one backend ----
  async function loadBackends() {
    const sel = $('modelSel');
    try {
      const o = await (await api('/v1/backends')).json();
      const list = o.data || [];
      sel.textContent = '';
      list.forEach((b) => {
        const op = el('option', '', b.label === b.name ? b.name : b.label + ' · ' + b.model);
        op.value = b.name; op.selected = !!b.current; sel.appendChild(op);
      });
      sel.hidden = list.length < 2;
    } catch (e) { sel.hidden = true; }
  }
  $('modelSel').onchange = async (ev) => {
    const r = await tapi('/v1/backends', 'PUT', { name: ev.target.value });
    if (!r.ok) { const o = await r.json().catch(() => ({})); say((o.error && o.error.message) || '切换失败', true); }
    else say('这个会话现在用：' + ev.target.selectedOptions[0].textContent);
    loadBackends();
  };

  // ---- tasks (same rules as the model's task tools: the server refuses what they refuse) ----
  function tapi(path, method, body) {
    return api(path, { method, headers: { 'Content-Type': 'application/json' }, body: body ? JSON.stringify(body) : undefined });
  }
  async function patchTask(id, body) {
    const r = await tapi('/v1/tasks/' + id, 'PATCH', body);
    if (!r.ok) { const o = await r.json().catch(() => ({})); say((o.error && o.error.message) || '任务操作失败（' + r.status + '）', true); }
    loadTasks();
  }
  function taskNode(t) {
    const n = el('div', 'task');
    const head = el('div', 'ttl');
    head.append(el('strong', '', '#' + t.id + ' ' + t.title), el('span', 'st ' + t.status, t.status));
    if (t.status === 'open' || t.status === 'blocked') {
      const c = el('button', '', '取消'); c.onclick = () => patchTask(t.id, { status: 'cancelled' }); head.append(c);
    } else {
      const c = el('button', '', '重开'); c.onclick = () => patchTask(t.id, { status: 'open' }); head.append(c);
    }
    n.appendChild(head);
    if (t.goal) n.appendChild(el('div', 'note', t.goal));
    const ul = el('ul');
    (t.steps || []).forEach((s, i) => {
      const li = el('li', s.done ? 'done' : '');
      const cb = el('input'); cb.type = 'checkbox'; cb.checked = s.done; cb.disabled = s.done;
      cb.onchange = () => patchTask(t.id, { done_steps: [i + 1] });
      li.append(cb, document.createTextNode(' '), el('span', '', s.text));
      ul.appendChild(li);
    });
    n.appendChild(ul);
    const notes = t.notes || [];
    if (notes.length) n.appendChild(el('div', 'note', notes[notes.length - 1].text));
    return n;
  }
  async function loadTasks() {
    if ($('tasks').hidden) return;
    try {
      const r = await api('/v1/tasks' + ($('closedBox').checked ? '?closed=1' : ''));
      const o = await r.json();
      const holder = $('taskList'); holder.textContent = '';
      const list = o.data || [];
      if (!list.length) holder.appendChild(el('div', 'sys', '没有任务'));
      list.forEach((t) => holder.appendChild(taskNode(t)));
    } catch (e) { /* the page already shows connection problems */ }
  }
  $('tasksBtn').onclick = () => { $('tasks').hidden = !$('tasks').hidden; loadTasks(); };
  $('closedBox').onchange = loadTasks;
  $('taskForm').onsubmit = async (ev) => {
    ev.preventDefault();
    const title = $('taskTitle').value.trim();
    if (!title) return;
    const r = await tapi('/v1/tasks', 'POST', { title });
    if (!r.ok) { const o = await r.json().catch(() => ({})); say((o.error && o.error.message) || '创建失败', true); return; }
    $('taskTitle').value = '';
    loadTasks();
  };
  setInterval(loadTasks, 20000);

  // ---- context: what the next turn would send to the model (read-only) ----
  function ctxPart(title, tokens, content, open) {
    const d = el('details'); if (open) d.open = true;
    d.appendChild(el('summary', '', title + ' · ' + tokens + ' tok'));
    d.appendChild(el('pre', 'ctxText', content));
    return d;
  }
  async function loadContext() {
    if ($('ctx').hidden) return;
    const body = $('ctxBody'); body.textContent = '读取中…';
    try {
      const r = await api('/v1/context');
      const o = await r.json();
      body.textContent = '';
      $('ctxSum').textContent = '约 ' + o.tokens + ' tok（消息）+ ' + o.tool_tokens + ' tok（工具）；记忆检索用：' + (o.query || '无').slice(0, 40);
      const ms = o.messages || [];
      ms.forEach((m, i) => {
        if (m.sections) m.sections.forEach((s) => body.appendChild(ctxPart('系统 · ' + s.title, s.tokens, s.content, false)));
        else body.appendChild(ctxPart(i === ms.length - 1 ? '下一条消息（含记忆、任务、时间等上下文块）' : (m.role === 'user' ? '历史 · 你' : '历史 · 它'), m.tokens, m.content, i === ms.length - 1));
      });
      const names = (o.tools || []).map((t) => t.name + '(' + t.tokens + ')').join('  ');
      body.appendChild(ctxPart('工具 · ' + (o.tools || []).length + ' 个', o.tool_tokens, names || '无', false));
    } catch (e) { body.textContent = '读取失败'; }
  }
  $('ctxBtn').onclick = () => { $('ctx').hidden = !$('ctx').hidden; loadContext(); };
  $('ctxReload').onclick = loadContext;

  // ---- start / stop --------------------------------------------------------
  function show(loggedIn) { $('login').hidden = loggedIn; $('app').hidden = !loggedIn; }
  function logout() { gen++; if (abort) abort.abort(); key = ''; store.set('mnemo.key', ''); show(false); }
  async function open() {
    log.textContent = ''; tools.clear(); live = null; oldest = 0;
    $('chatInput').value = chat;
    $('tasks').hidden = true;
    $('ctx').hidden = true;
    show(true);
    loadBackends();
    try { await loadHistory(0); } catch (e) { say(e.message, true); }
    startStream();
  }
  $('loginForm').onsubmit = async (ev) => {
    ev.preventDefault();
    const k = $('keyInput').value.trim();
    $('loginError').textContent = '';
    try {
      const r = await fetch('/v1/models', { headers: { Authorization: 'Bearer ' + k } });
      if (r.status === 401) { $('loginError').textContent = '密钥不对'; return; }
      if (!r.ok) { $('loginError').textContent = '服务返回 ' + r.status; return; }
    } catch (e) { $('loginError').textContent = '连不上服务'; return; }
    key = k; store.set('mnemo.key', k); $('keyInput').value = '';
    open();
  };
  $('logout').onclick = logout;
  $('send').onclick = send;
  $('attach').onclick = () => $('fileInput').click();
  $('fileInput').onchange = (ev) => { upload(ev.target.files[0]); ev.target.value = ''; };
  box.addEventListener('input', resize);
  box.addEventListener('keydown', (ev) => {
    if (ev.key === 'Enter' && !ev.shiftKey && !ev.isComposing) { ev.preventDefault(); send(); }
  });
  $('chatInput').addEventListener('change', (ev) => {
    chat = ev.target.value.trim(); store.set('mnemo.chat', chat); open();
  });
  if (key) open(); else show(false);
})();
