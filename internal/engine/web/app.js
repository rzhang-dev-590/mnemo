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
        }
        break;
      }
      case 'file': {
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

  // ---- start / stop --------------------------------------------------------
  function show(loggedIn) { $('login').hidden = loggedIn; $('app').hidden = !loggedIn; }
  function logout() { gen++; if (abort) abort.abort(); key = ''; store.set('mnemo.key', ''); show(false); }
  async function open() {
    log.textContent = ''; tools.clear(); live = null; oldest = 0;
    $('chatInput').value = chat;
    show(true);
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
