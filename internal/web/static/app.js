'use strict';

// ---------- helpers ----------
const $ = (s, el = document) => el.querySelector(s);
const $$ = (s, el = document) => [...el.querySelectorAll(s)];
const pad = (n, w = 2) => String(n).padStart(w, '0');

function fmtTime(ms) {
  const d = new Date(ms);
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ` +
    `${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`;
}
function fmtDur(ms) {
  const s = Math.max(0, Math.round(ms / 1000));
  return `${Math.floor(s / 60)}:${pad(s % 60)}`;
}
function fmtBytes(b) {
  if (b < 0) return '?';
  const u = ['B', 'KB', 'MB', 'GB', 'TB'];
  let i = 0;
  while (b >= 1024 && i < u.length - 1) { b /= 1024; i++; }
  return `${b.toFixed(i ? 1 : 0)} ${u[i]}`;
}
function esc(s) {
  return String(s ?? '').replace(/[&<>"']/g, c => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]));
}
function frameName(ms) { return `${pad(ms, 13)}.jpg`; }

// The session has expired or the password was changed elsewhere.
function toLogin() { location.replace('/login'); }

async function api(method, url, body) {
  const opt = { method, headers: {} };
  if (body !== undefined) {
    opt.headers['Content-Type'] = 'application/json';
    opt.body = JSON.stringify(body);
  }
  const r = await fetch(url, opt);
  if (r.status === 401) toLogin();
  const isJSON = (r.headers.get('Content-Type') || '').includes('json');
  const data = isJSON ? await r.json() : null;
  if (!r.ok) throw new Error((data && data.error) || `${r.status} ${r.statusText}`);
  return data;
}

let toastObj = null;
function toast(msg, ok = true) {
  const el = $('#toast');
  el.classList.toggle('text-bg-success', ok);
  el.classList.toggle('text-bg-danger', !ok);
  $('.toast-body', el).textContent = msg;
  if (window.bootstrap) {
    toastObj = toastObj || bootstrap.Toast.getOrCreateInstance(el, { delay: ok ? 2500 : 6000 });
    toastObj._config.delay = ok ? 2500 : 6000;
    toastObj.show();
  } else {
    alert(msg);
  }
}

// Loads a JPEG into an <img> through fetch so the frame headers can be read.
// Returns the frame time and whether the camera is recording an incident.
async function loadFrame(img, url) {
  const r = await fetch(url, { cache: 'no-store' });
  if (r.status === 401) toLogin();
  if (!r.ok) throw new Error(String(r.status));
  const t = Number(r.headers.get('X-Frame-Time')) || Date.now();
  const rec = r.headers.get('X-Recording') === '1';
  const u = URL.createObjectURL(await r.blob());
  await new Promise(res => { img.onload = res; img.onerror = res; img.src = u; });
  if (img._url) URL.revokeObjectURL(img._url);
  img._url = u;
  return { t, rec };
}

// zoneArea returns the share of the frame, in percent, covered by zones,
// counted on the 160x120 analysis grid like the server does.
function zoneArea(zones) {
  const W = 160, H = 120, grid = new Uint8Array(W * H);
  const span = (p, size, n) => {
    const lo = Math.max(0, Math.min(Math.floor(p * n + 0.5), n - 1));
    return [lo, Math.max(lo + 1, Math.min(Math.floor((p + size) * n + 0.5), n))];
  };
  for (const z of zones) {
    const [x0, x1] = span(z.x, z.w, W), [y0, y1] = span(z.y, z.h, H);
    for (let y = y0; y < y1; y++) grid.fill(1, y * W + x0, y * W + x1);
  }
  return grid.reduce((a, v) => a + v, 0) * 100 / (W * H);
}

// ---------- Live ----------
const MON_TOGGLE = '<label class="mon form-switch" title="Motion monitoring: detection, recording and alerts"><input type="checkbox" class="form-check-input" role="switch" aria-label="Motion monitoring"><svg xmlns="http://www.w3.org/2000/svg" width="14" height="14" fill="currentColor" viewBox="0 0 16 16" aria-hidden="true"><path d="M8 16a2 2 0 0 0 2-2H6a2 2 0 0 0 2 2M8 1.918l-.797.161A4 4 0 0 0 4 6c0 .628-.134 2.197-.459 3.742-.16.767-.376 1.566-.663 2.258h10.244c-.287-.692-.502-1.49-.663-2.258C12.134 8.197 12 6.628 12 6a4 4 0 0 0-3.203-3.92zM14.22 12c.223.447.481.801.78 1H1c.299-.199.557-.553.78-1C2.68 10.2 3 6.88 3 6c0-2.42 1.72-4.44 4.005-4.901a1 1 0 1 1 1.99 0A5 5 0 0 1 13 6c0 .88.32 4.2 1.22 6"/></svg></label>';

const Live = {
  cams: [],
  tiles: new Map(),
  full: null,        // id of the camera shown full size
  userGrid: false,   // user left the auto full view of a single camera
  inflight: {},
  due: {},
  active: false,

  init() {
    $('#live-full').addEventListener('click', () => {
      this.full = null;
      this.userGrid = true;
      this.render();
    });
    this.bindToggle($('#live-full'));
  },
  // Monitoring switch in the bottom-right corner of a tile or the full view.
  bindToggle(el) {
    const label = $('.mon', el);
    const input = $('input', label);
    label.addEventListener('click', e => e.stopPropagation());
    input.addEventListener('change', async () => {
      const id = el.dataset.id;
      const on = input.checked;
      label.dataset.busy = '1';
      this.paintToggle(el, on);
      try {
        const info = await api('PUT', `/api/cameras/${encodeURIComponent(id)}/monitoring`, { enabled: on });
        const cam = this.cams.find(c => c.id === id);
        if (cam) cam.settings = info.settings;
      } catch (e) {
        input.checked = !on;
        this.paintToggle(el, !on);
        toast(e.message, false);
      } finally {
        delete label.dataset.busy;
      }
    });
  },
  paintToggle(el, on) {
    const label = $('.mon', el);
    if (!label.dataset.busy) $('input', label).checked = on;
  },
  enter() {
    this.active = true;
    this.refresh();
    this.camTimer = setInterval(() => this.refresh(), 3000);
    this.tickTimer = setInterval(() => this.tick(), 200);
  },
  leave() {
    this.active = false;
    clearInterval(this.camTimer);
    clearInterval(this.tickTimer);
  },
  async refresh() {
    try { this.cams = await api('GET', '/api/cameras'); } catch { return; }
    if (this.active) this.render();
  },
  render() {
    const grid = $('#live-grid');
    const ids = new Set(this.cams.map(c => c.id));
    for (const [id, el] of this.tiles) {
      if (!ids.has(id)) { el.remove(); this.tiles.delete(id); }
    }
    if (this.cams.length !== 1) this.userGrid = false;
    if (this.full && !ids.has(this.full)) this.full = null;
    if (this.cams.length === 1 && !this.userGrid) this.full = this.cams[0].id;

    for (const c of this.cams) {
      let el = this.tiles.get(c.id);
      if (!el) {
        el = document.createElement('div');
        el.className = 'tile';
        el.dataset.id = c.id;
        el.innerHTML = '<img alt=""><div class="nosignal d-none">No signal</div>' +
          '<span class="ov ov-tl name"></span><span class="ov ov-tr rec d-none">REC</span>' +
          '<span class="ov ov-bl ts"></span>' + MON_TOGGLE;
        el.addEventListener('click', () => { this.full = c.id; this.render(); });
        this.bindToggle(el);
        this.tiles.set(c.id, el);
        grid.appendChild(el);
      }
      $('.name', el).textContent = c.title;
      if (!$('.mon', el).dataset.busy) this.paintToggle(el, !c.settings.paused);
      $('.rec', el).classList.toggle('d-none', !c.recording || !c.online);
      if (!c.online) this.setNoSignal(el, c.error || 'No signal');
    }
    $('#live-empty').classList.toggle('d-none', this.cams.length > 0);
    grid.classList.toggle('d-none', !!this.full);
    const fullEl = $('#live-full');
    fullEl.classList.toggle('d-none', !this.full);
    if (this.full) {
      const c = this.cams.find(x => x.id === this.full);
      if (fullEl.dataset.id !== c.id) {
        fullEl.dataset.id = c.id;
        $('img', fullEl).removeAttribute('src');
        $('.ts', fullEl).textContent = '';
        this.due['full'] = 0;
      }
      $('.name', fullEl).textContent = c.title;
      if (!$('.mon', fullEl).dataset.busy) this.paintToggle(fullEl, !c.settings.paused);
      $('.rec', fullEl).classList.toggle('d-none', !c.recording || !c.online);
      if (!c.online) this.setNoSignal(fullEl, c.error || 'No signal');
    } else {
      fullEl.dataset.id = '';
    }
  },
  setNoSignal(el, text) {
    const ns = $('.nosignal', el);
    ns.textContent = text;
    ns.classList.remove('d-none');
    $('img', el).classList.add('invisible');
  },
  clearNoSignal(el) {
    $('.nosignal', el).classList.add('d-none');
    $('img', el).classList.remove('invisible');
  },
  tick() {
    if (document.hidden) return;
    const now = Date.now();
    const targets = [];
    if (this.full) {
      const c = this.cams.find(x => x.id === this.full);
      if (c) targets.push({ key: 'full', cam: c, el: $('#live-full'), every: 1000 / Math.max(1, c.settings.fps) });
    } else {
      for (const c of this.cams) {
        const el = this.tiles.get(c.id);
        if (el) targets.push({ key: c.id, cam: c, el, every: 1000 });
      }
    }
    for (const t of targets) {
      if (this.inflight[t.key] || now < (this.due[t.key] || 0) || !t.cam.online) continue;
      this.inflight[t.key] = true;
      this.due[t.key] = now + t.every;
      const camId = t.cam.id;
      loadFrame($('img', t.el), `/api/cameras/${camId}/snapshot`)
        .then(fr => {
          if (t.key === 'full' && this.full !== camId) return;
          $('.ts', t.el).textContent = fmtTime(fr.t);
          $('.rec', t.el).classList.toggle('d-none', !fr.rec);
          this.clearNoSignal(t.el);
        })
        .catch(() => this.setNoSignal(t.el, 'No signal'))
        .finally(() => { this.inflight[t.key] = false; });
    }
  },
};

// ---------- Records ----------
const TRASH_ICON = '<svg xmlns="http://www.w3.org/2000/svg" width="16" height="16" fill="currentColor" viewBox="0 0 16 16" aria-hidden="true">' +
  '<path d="M5.5 5.5A.5.5 0 0 1 6 6v6a.5.5 0 0 1-1 0V6a.5.5 0 0 1 .5-.5m2.5 0a.5.5 0 0 1 .5.5v6a.5.5 0 0 1-1 0V6a.5.5 0 0 1 .5-.5m3 .5a.5.5 0 0 0-1 0v6a.5.5 0 0 0 1 0z"/>' +
  '<path d="M14.5 3a1 1 0 0 1-1 1H13v9a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2V4h-.5a1 1 0 0 1-1-1V2a1 1 0 0 1 1-1H6a1 1 0 0 1 1-1h2a1 1 0 0 1 1 1h3.5a1 1 0 0 1 1 1zM4.118 4 4 4.059V13a1 1 0 0 0 1 1h6a1 1 0 0 0 1-1V4.059L11.882 4zM2.5 3h11V2h-11z"/></svg>';

const Records = {
  limit: 60,
  items: [],
  rec: null,       // { meta, frames }
  idx: 0,
  playing: false,
  timer: null,
  knownCams: new Map(),

  init() {
    $('#rec-camera').addEventListener('change', () => { this.limit = 60; this.load(); });
    $('#rec-date').addEventListener('change', () => { this.limit = 60; this.load(); });
    $('#rec-reset').addEventListener('click', () => {
      $('#rec-camera').value = '';
      $('#rec-date').value = '';
      this.limit = 60;
      this.load();
    });
    $('#rec-more').addEventListener('click', () => { this.limit += 60; this.load(); });
    $('#pl-play').addEventListener('click', () => this.toggle());
    $('.player-frame').addEventListener('click', () => this.toggle());
    $('#pl-prev').addEventListener('click', () => { this.pause(); this.show(this.idx - 1); });
    $('#pl-next').addEventListener('click', () => { this.pause(); this.show(this.idx + 1); });
    $('#pl-seek').addEventListener('input', e => { this.pause(); this.show(Number(e.target.value)); });
    $('#pl-close').addEventListener('click', () => this.closePlayer());
    $('#pl-delete').addEventListener('click', () => this.remove());
    document.addEventListener('keydown', e => {
      if (!this.rec || current !== 'records' || e.target.matches('input, select, textarea')) return;
      if (e.key === ' ') { e.preventDefault(); this.toggle(); }
      if (e.key === 'ArrowLeft') { this.pause(); this.show(this.idx - 1); }
      if (e.key === 'ArrowRight') { this.pause(); this.show(this.idx + 1); }
      if (e.key === 'Escape') this.closePlayer();
    });
    $('.player-frame img').addEventListener('load', () => this.scheduleNext());
  },
  enter() {
    this.load();
    this.refreshTimer = setInterval(() => { if (!this.rec && !document.hidden) this.load(); }, 15000);
  },
  leave() {
    clearInterval(this.refreshTimer);
    this.pause();
  },
  async load() {
    const cam = $('#rec-camera').value;
    const date = $('#rec-date').value;
    const q = new URLSearchParams({ limit: this.limit });
    if (cam) q.set('camera', cam);
    if (date) {
      const [y, m, d] = date.split('-').map(Number);
      q.set('from', new Date(y, m - 1, d).getTime());
      q.set('to', new Date(y, m - 1, d + 1).getTime());
    }
    let list, cams, status;
    try {
      [list, cams, status] = await Promise.all([
        api('GET', `/api/records?${q}`), api('GET', '/api/cameras'), api('GET', '/api/status'),
      ]);
    } catch (e) { toast(`Cannot load records: ${e.message}`, false); return; }
    this.items = list;
    for (const c of cams) this.knownCams.set(c.id, c.title);
    for (const r of list) if (!this.knownCams.has(r.cameraId)) this.knownCams.set(r.cameraId, r.camera);
    this.fillCameraSelect();
    $('#rec-usage').textContent = `${status.records} record${status.records === 1 ? '' : 's'}, ` +
      `${fmtBytes(status.recordsBytes)} · ${fmtBytes(status.diskFree)} free`;
    this.renderGrid();
    $('#rec-more').classList.toggle('d-none', list.length < this.limit);
  },
  fillCameraSelect() {
    const sel = $('#rec-camera');
    const cur = sel.value;
    sel.innerHTML = '<option value="">All cameras</option>' +
      [...this.knownCams].map(([id, t]) => `<option value="${esc(id)}">${esc(t)}</option>`).join('');
    sel.value = cur;
  },
  renderGrid() {
    const grid = $('#rec-grid');
    grid.innerHTML = this.items.map(r => `
      <div class="tile" data-id="${esc(r.id)}" title="Play">
        <img loading="lazy" alt="" src="/api/records/${encodeURIComponent(r.id)}/thumb?v=${r.done ? 1 : 0}">
        <span class="ov ov-tl">${esc(r.camera)}</span>
        <span class="ov ov-tr ${r.done ? '' : 'rec'}">${r.done ? fmtDur(r.end - r.start) : 'REC'}</span>
        <span class="ov ov-bl">${fmtTime(r.alertAt || r.start)}</span>
        ${r.done ? `<button type="button" class="tile-del" title="Delete record" aria-label="Delete record">${TRASH_ICON}</button>` : ''}
      </div>`).join('');
    $$('.tile', grid).forEach(el => el.addEventListener('click', () => this.open(el.dataset.id)));
    $$('.tile-del', grid).forEach(btn => btn.addEventListener('click', e => {
      e.stopPropagation();
      this.quickDelete(btn.closest('.tile'), btn);
    }));
    $('#rec-empty').classList.toggle('d-none', this.items.length > 0);
  },
  async quickDelete(tile, btn) {
    const id = tile.dataset.id;
    btn.disabled = true;
    try {
      await api('DELETE', `/api/records/${encodeURIComponent(id)}`);
    } catch (e) {
      btn.disabled = false;
      toast(e.message, false);
      return;
    }
    tile.remove();
    this.items = this.items.filter(r => r.id !== id);
    $('#rec-empty').classList.toggle('d-none', this.items.length > 0);
    try {
      const st = await api('GET', '/api/status');
      $('#rec-usage').textContent = `${st.records} record${st.records === 1 ? '' : 's'}, ` +
        `${fmtBytes(st.recordsBytes)} · ${fmtBytes(st.diskFree)} free`;
    } catch { /* usage line refreshes with the next list load */ }
  },
  async open(id) {
    let data;
    try { data = await api('GET', `/api/records/${encodeURIComponent(id)}`); } catch (e) { toast(e.message, false); return; }
    if (!data.frames.length) { toast('This record has no frames', false); return; }
    this.rec = data;
    $('#rec-list').classList.add('d-none');
    $('#rec-player').classList.remove('d-none');
    $('.player-frame .name').textContent = data.meta.camera;
    const seek = $('#pl-seek');
    seek.max = data.frames.length - 1;
    const ai = data.frames.findIndex(t => t >= data.meta.alertAt);
    this.alertIdx = ai;
    const mk = $('#pl-marker');
    if (ai >= 0 && data.frames.length > 1) {
      mk.style.left = `${(ai / (data.frames.length - 1)) * 100}%`;
      mk.classList.remove('d-none');
    } else {
      mk.classList.add('d-none');
    }
    this.playing = true;
    $('#pl-play').textContent = 'Pause';
    this.show(0);
  },
  url(i) { return `/api/records/${encodeURIComponent(this.rec.meta.id)}/frames/${frameName(this.rec.frames[i])}`; },
  show(i) {
    if (!this.rec) return;
    const n = this.rec.frames.length;
    i = Math.max(0, Math.min(n - 1, i));
    this.idx = i;
    clearTimeout(this.timer);
    const img = $('.player-frame img');
    img.src = this.url(i);
    const t = this.rec.frames[i];
    $('.player-frame .ts').textContent = fmtTime(t);
    $('.player-frame .alert-badge').classList.toggle('d-none', i !== this.alertIdx);
    $('#pl-seek').value = i;
    $('#pl-pos').textContent = `${fmtTime(t).slice(11)} · ${i + 1} / ${n}`;
    for (let k = 1; k <= 5 && i + k < n; k++) new Image().src = this.url(i + k);
  },
  scheduleNext() {
    clearTimeout(this.timer);
    if (!this.playing || !this.rec) return;
    const f = this.rec.frames;
    if (this.idx >= f.length - 1) { this.pause(); return; }
    const speed = Number($('#pl-speed').value) || 1;
    const gap = Math.min(2000, Math.max(30, (f[this.idx + 1] - f[this.idx]) / speed));
    this.timer = setTimeout(() => this.show(this.idx + 1), gap);
  },
  toggle() {
    if (!this.rec) return;
    if (this.playing) { this.pause(); return; }
    this.playing = true;
    $('#pl-play').textContent = 'Pause';
    if (this.idx >= this.rec.frames.length - 1) this.show(0); else this.scheduleNext();
  },
  pause() {
    this.playing = false;
    clearTimeout(this.timer);
    $('#pl-play').textContent = 'Play';
  },
  closePlayer() {
    this.pause();
    this.rec = null;
    $('#rec-player').classList.add('d-none');
    $('#rec-list').classList.remove('d-none');
  },
  async remove() {
    if (!this.rec || !confirm('Delete this record? This cannot be undone.')) return;
    try {
      await api('DELETE', `/api/records/${encodeURIComponent(this.rec.meta.id)}`);
      toast('Record deleted');
      this.closePlayer();
      this.load();
    } catch (e) { toast(e.message, false); }
  },
};

// ---------- Settings ----------
const Settings = {
  init() {
    $$('.save-settings').forEach(b => b.addEventListener('click', () => this.save()));
    $('#test-alert').addEventListener('click', async () => {
      const b = $('#test-alert');
      b.disabled = true;
      try {
        await this.save(true);
        await api('POST', '/api/notify/test');
        toast('Test alert sent');
      } catch (e) { toast(`Test failed: ${e.message}`, false); }
      b.disabled = false;
    });
  },
  enter() { this.load(); },
  leave() {},
  async load() {
    let cams, s, st;
    try {
      [cams, s, st] = await Promise.all([api('GET', '/api/cameras'), api('GET', '/api/settings'), api('GET', '/api/status')]);
    } catch (e) { toast(`Cannot load settings: ${e.message}`, false); return; }
    this.status = st;
    this.renderCameras(cams);
    $('#tg-token').value = s.telegram.token;
    $('#tg-chat').value = s.telegram.chatId;
    $('#tg-proxy').value = s.telegram.proxy;
    $('#mx-host').value = s.matrix.homeserver;
    $('#mx-user').value = s.matrix.user;
    $('#mx-pass').value = s.matrix.password;
    $('#mx-room').value = s.matrix.roomId;
    $('#alert-cooldown').value = s.alertCooldownSec;
    $('#web-alerts').checked = s.webAccessAlerts;
    $('#st-max').value = s.storage.maxGB;
    $('#st-days').value = s.storage.keepDays;
    $('#au-user').value = s.authUser;
    $('#au-pass').value = '';
    $('#au-pass2').value = '';
    $('#st-usage').textContent = `Records: ${st.records}, ${fmtBytes(st.recordsBytes)}. ` +
      `Disk: ${fmtBytes(st.diskFree)} free of ${fmtBytes(st.diskTotal)}. ` +
      `The oldest records are removed automatically; at least 1 GB of disk is always kept free.`;
  },
  renderCameras(cams) {
    const box = $('#set-cameras');
    $('#set-nocams').classList.toggle('d-none', cams.length > 0);
    const st = this.status;
    box.innerHTML = cams.map(c => {
      const s = c.settings;
      const cur = `${c.width}x${c.height}`;
      const res = (c.resolutions.length ? c.resolutions : [cur])
        .map(r => `<option ${r === cur ? 'selected' : ''}>${esc(r)}</option>`).join('');
      const dev = c.node ? `${c.device} → ${c.node}` : c.device;
      return `
      <div class="card mb-3" data-id="${esc(c.id)}">
        <div class="card-header d-flex align-items-center gap-2">
          <input class="form-control fw-semibold title" value="${esc(s.title)}" maxlength="64" aria-label="Camera title" style="max-width: 28rem">
          <span class="badge ${c.online ? 'text-bg-success' : 'text-bg-secondary'}">${c.online ? 'Online' : 'Offline'}</span>
          ${s.paused ? '<span class="badge text-bg-warning" title="Turn it back on in the Live tab">Monitoring off</span>' : ''}
        </div>
        <div class="card-body">
          <dl class="row small mb-3">
            <dt class="col-sm-3 col-lg-2">Camera Device</dt><dd class="col-sm-9 col-lg-10 font-monospace text-break">${esc(dev)}</dd>
            <dt class="col-sm-3 col-lg-2">Camera Type</dt><dd class="col-sm-9 col-lg-10">${esc(c.type)}${c.format ? ` · ${esc(c.format)} ${esc(cur)}` : ''}</dd>
            ${c.error ? `<dt class="col-sm-3 col-lg-2 text-danger">Error</dt><dd class="col-sm-9 col-lg-10 text-danger">${esc(c.error)}</dd>` : ''}
          </dl>
          <div class="row g-3">
            <div class="col-md-6">
              <label class="form-label mb-1">Frame Rate: <b class="fps-val">${s.fps} fps</b></label>
              <input type="range" class="form-range fps" min="${st.minFPS}" max="${st.maxFPS}" step="1" value="${s.fps}">
              <div class="d-flex justify-content-between small text-secondary">${Array.from({ length: st.maxFPS - st.minFPS + 1 }, (_, i) => `<span>${i + st.minFPS}</span>`).join('')}</div>
            </div>
            <div class="col-md-6">
              <label class="form-label mb-1">Resolution</label>
              <select class="form-select res">${res}</select>
            </div>
            <div class="col-md-6">
              <div class="form-check form-switch mt-md-4">
                <input class="form-check-input auto" type="checkbox" id="auto-${esc(c.id)}" ${s.autoBrightness ? 'checked' : ''}>
                <label class="form-check-label" for="auto-${esc(c.id)}">AutoBrightness</label>
              </div>
            </div>
            <div class="col-md-6">
              <label class="form-label mb-1">Brightness: <b class="br-val">${s.brightness}%</b></label>
              <input type="range" class="form-range br" min="0" max="100" step="1" value="${s.brightness}">
              ${c.hasBrightness ? '' : '<div class="form-text">This camera has no brightness control.</div>'}
            </div>
            <div class="col-md-6">
              <label class="form-label mb-1">Motion threshold, %</label>
              <input type="number" class="form-control mp" min="${st.minMotionPercent}" max="${st.maxMotionPercent}" step="0.1" value="${s.motionPercent}">
              <div class="form-text">Share of the detection area (the zones, or the whole frame without zones) that must change to raise an alert. 1–2% suits most scenes.</div>
            </div>
            <div class="col-md-6">
              <label class="form-label mb-1">Sensitivity: <b class="sens-val">${s.sensitivity}</b></label>
              <input type="range" class="form-range sens" min="5" max="100" step="1" value="${s.sensitivity}">
              <div class="form-text">Brightness change (0–255) for a pixel to count as changed. Lower values are more sensitive.</div>
            </div>
            <div class="col-md-6">
              <label class="form-label mb-1">Motion analysis</label>
              <select class="form-select afps">${Array.from({ length: st.maxAnalysisFPS }, (_, i) => i + 1)
                .map(v => `<option value="${v}" ${v === s.analysisFps ? 'selected' : ''}>${v} frame${v > 1 ? 's' : ''} per second</option>`).join('')}</select>
              <div class="form-text">How often frames are checked for motion. Each check costs one JPEG decode, the main CPU cost.</div>
            </div>
            <div class="col-12">
              <label class="form-label mb-1">Detection zones</label>
              <div class="zone-editor"><img alt=""><div class="zone-layer" title="Drag to add a zone"></div></div>
              <div class="d-flex flex-wrap gap-2 align-items-center mt-1" style="max-width: 640px">
                <span class="form-text m-0 zone-hint"></span>
                <button type="button" class="btn btn-sm btn-outline-secondary ms-auto zone-clear">Clear zones</button>
              </div>
            </div>
          </div>
          <button class="btn btn-primary mt-3 save-cam">Save</button>
        </div>
      </div>`;
    }).join('');

    $$('.card[data-id]', box).forEach(card => {
      const cam = cams.find(c => c.id === card.dataset.id);
      const syncBr = () => { $('.br', card).disabled = $('.auto', card).checked || !cam.hasBrightness; };
      syncBr();
      $('.auto', card).addEventListener('change', syncBr);
      $('.fps', card).addEventListener('input', e => { $('.fps-val', card).textContent = `${e.target.value} fps`; });
      $('.br', card).addEventListener('input', e => { $('.br-val', card).textContent = `${e.target.value}%`; });
      $('.sens', card).addEventListener('input', e => { $('.sens-val', card).textContent = e.target.value; });
      $('.save-cam', card).addEventListener('click', () => this.saveCamera(card));
      this.initZones(card, cam);
    });
  },
  // Zone editor: drag on the frame to add a rectangle, × removes one.
  // Zones are stored in frame-relative coordinates (0..1).
  initZones(card, cam) {
    const max = this.status.maxZones;
    const editor = $('.zone-editor', card), layer = $('.zone-layer', card), img = $('img', editor);
    card._zones = (cam.settings.zones || []).map(z => ({ ...z }));
    const render = () => {
      layer.innerHTML = card._zones.map((z, i) => `<div class="zone" style="left:${z.x * 100}%;top:${z.y * 100}%;width:${z.w * 100}%;height:${z.h * 100}%">` +
        `<button type="button" class="zone-del" data-i="${i}" aria-label="Remove zone ${i + 1}">×</button></div>`).join('');
      const n = card._zones.length;
      $('.zone-hint', card).textContent = n
        ? `${n} zone${n > 1 ? 's' : ''}, ${zoneArea(card._zones).toFixed(1)}% of the frame. Motion outside the zones is ignored.` +
          (n >= max ? ` Maximum ${max} zones.` : ' Drag to add another.')
        : 'No zones: the whole frame is analysed. Drag on the image to limit detection to an area.';
      $('.zone-clear', card).disabled = !n;
    };
    const pos = e => {
      const r = layer.getBoundingClientRect();
      return { x: Math.min(Math.max((e.clientX - r.left) / r.width, 0), 1), y: Math.min(Math.max((e.clientY - r.top) / r.height, 0), 1) };
    };
    let start = null, draft = null;
    const rect = (a, b) => ({ x: Math.min(a.x, b.x), y: Math.min(a.y, b.y), w: Math.abs(a.x - b.x), h: Math.abs(a.y - b.y) });
    layer.addEventListener('click', e => {
      const del = e.target.closest('.zone-del');
      if (!del) return;
      card._zones.splice(Number(del.dataset.i), 1);
      render();
    });
    layer.addEventListener('pointerdown', e => {
      if (e.button !== 0 || e.target.closest('.zone-del')) return;
      if (card._zones.length >= max) { toast(`At most ${max} zones`, false); return; }
      start = pos(e);
      draft = document.createElement('div');
      draft.className = 'zone draft';
      layer.append(draft);
      layer.setPointerCapture(e.pointerId);
      e.preventDefault();
    });
    layer.addEventListener('pointermove', e => {
      if (!start) return;
      const z = rect(start, pos(e));
      Object.assign(draft.style, { left: `${z.x * 100}%`, top: `${z.y * 100}%`, width: `${z.w * 100}%`, height: `${z.h * 100}%` });
    });
    const finish = e => {
      if (!start) return;
      const z = rect(start, pos(e));
      start = null;
      draft.remove();
      if (e.type === 'pointerup' && z.w >= 0.02 && z.h >= 0.02) card._zones.push(z);
      render();
    };
    layer.addEventListener('pointerup', finish);
    layer.addEventListener('pointercancel', finish);
    $('.zone-clear', card).addEventListener('click', () => { card._zones = []; render(); });
    render();
    if (cam.online) {
      loadFrame(img, `/api/cameras/${cam.id}/snapshot`).then(() => editor.classList.add('loaded')).catch(() => {});
    }
  },
  async saveCamera(card) {
    const [w, h] = $('.res', card).value.split('x').map(Number);
    const body = {
      title: $('.title', card).value.trim(),
      fps: Number($('.fps', card).value),
      autoBrightness: $('.auto', card).checked,
      brightness: Number($('.br', card).value),
      width: w || 0,
      height: h || 0,
      motionPercent: Number($('.mp', card).value),
      zones: card._zones,
      sensitivity: Number($('.sens', card).value),
      analysisFps: Number($('.afps', card).value),
    };
    if (!body.title) { toast('Enter a camera title', false); return; }
    try {
      await api('PUT', `/api/cameras/${card.dataset.id}`, body);
      toast('Camera settings saved');
    } catch (e) { toast(e.message, false); }
  },
  async save(quiet = false) {
    const p1 = $('#au-pass').value, p2 = $('#au-pass2').value;
    if (p1 !== p2) { toast('Passwords do not match', false); throw new Error('Passwords do not match'); }
    const body = {
      alertCooldownSec: Number($('#alert-cooldown').value) || 0,
      webAccessAlerts: $('#web-alerts').checked,
      storage: { maxGB: Number($('#st-max').value) || 20, keepDays: Number($('#st-days').value) || 0 },
      telegram: { token: $('#tg-token').value.trim(), chatId: $('#tg-chat').value.trim(), proxy: $('#tg-proxy').value.trim() },
      matrix: { homeserver: $('#mx-host').value.trim(), user: $('#mx-user').value.trim(), password: $('#mx-pass').value, roomId: $('#mx-room').value.trim() },
      authUser: $('#au-user').value.trim(),
      authPassword: p1,
    };
    try {
      await api('PUT', '/api/settings', body);
      $('#au-pass').value = '';
      $('#au-pass2').value = '';
      if (!quiet) toast('Settings saved');
    } catch (e) {
      toast(e.message, false);
      throw e;
    }
  },
};

// ---------- Logs ----------
const Logs = {
  lastId: 0,
  init() {
    $('#log-level').addEventListener('change', () => this.reset());
    $('#log-clear').addEventListener('click', () => { $('#log-box').innerHTML = ''; });
    $('#log-auto').addEventListener('change', () => this.schedule());
  },
  enter() { this.reset(); },
  leave() { clearInterval(this.timer); },
  reset() {
    this.lastId = 0;
    $('#log-box').innerHTML = '';
    this.fetch();
    this.schedule();
  },
  schedule() {
    clearInterval(this.timer);
    if ($('#log-auto').checked) this.timer = setInterval(() => { if (!document.hidden) this.fetch(); }, 2000);
  },
  async fetch() {
    if (this.busy) return;
    this.busy = true;
    try {
      const level = $('#log-level').value;
      const rows = await api('GET', `/api/logs?after=${this.lastId}&level=${level}`);
      if (!rows.length) return;
      const box = $('#log-box');
      const atBottom = box.scrollHeight - box.scrollTop - box.clientHeight < 40;
      const html = rows.map(e => {
        const t = fmtTime(Date.parse(e.time));
        return `<div><span class="lt">${t}</span> <span class="lv lv-${e.level}">${e.level}</span> ${esc(e.message)}</div>`;
      }).join('');
      box.insertAdjacentHTML('beforeend', html);
      while (box.childElementCount > 2000) box.firstElementChild.remove();
      this.lastId = rows[rows.length - 1].id;
      if (atBottom) box.scrollTop = box.scrollHeight;
    } catch { /* server unreachable; retry on the next tick */ } finally {
      this.busy = false;
    }
  },
};

// ---------- tabs ----------
const tabs = { live: Live, records: Records, settings: Settings, logs: Logs };
let current = null;

function showTab(name) {
  if (!tabs[name]) name = 'live';
  if (current === name) return;
  if (current) tabs[current].leave();
  $$('.tab').forEach(s => s.classList.toggle('d-none', s.id !== `tab-${name}`));
  $$('.nav-link[data-tab]').forEach(a => {
    const on = a.dataset.tab === name;
    a.classList.toggle('active', on);
    if (on) a.setAttribute('aria-current', 'page'); else a.removeAttribute('aria-current');
  });
  current = name;
  tabs[name].enter();
  const nav = $('#nav');
  if (nav.classList.contains('show') && window.bootstrap) bootstrap.Collapse.getOrCreateInstance(nav).hide();
}

async function updateStatus() {
  try {
    const s = await api('GET', '/api/status');
    $('#status-line').textContent = `v${s.version} · ${fmtBytes(s.diskFree)} free`;
    $('#logout').classList.toggle('d-none', !s.auth);
  } catch { $('#status-line').textContent = 'offline'; }
}

Object.values(tabs).forEach(t => t.init());
$('#logout').addEventListener('click', async () => {
  try { await api('POST', '/api/logout'); } catch { /* the cookie is cleared anyway */ }
  toLogin();
});
window.addEventListener('hashchange', () => showTab(location.hash.slice(1)));
showTab(location.hash.slice(1));
updateStatus();
setInterval(updateStatus, 60000);
