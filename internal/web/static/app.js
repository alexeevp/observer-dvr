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
// tpl clones the first element of a <template> in index.html.
function tpl(id) { return $(`#${id}`).content.firstElementChild.cloneNode(true); }
// fillSelect replaces a select's options with [value, text] pairs.
function fillSelect(sel, items, selected) {
  sel.replaceChildren(...items.map(([v, t]) => new Option(t, v, false, String(v) === String(selected))));
}
// tempMuteEnd returns the end of a camera's temporary alert mute (set from
// the messenger buttons), or 0 if there is none.
function tempMuteEnd(s) { return s.mutedUntil > Date.now() ? s.mutedUntil : 0; }
// alertsOff reports whether motion alerts are off, permanently or temporarily.
function alertsOff(s) { return !!s.muted || tempMuteEnd(s) > 0; }
// paintMuted updates the "Alerts off" badge of a camera settings card.
function paintMuted(card, s) {
  const b = $('.muted', card);
  b.classList.toggle('d-none', !!s.paused || !alertsOff(s));
  const end = !s.muted && tempMuteEnd(s);
  b.textContent = end ? `Alerts off until ${fmtTime(end).slice(0, 16)}` : 'Alerts off';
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
  // Eye (motion detection) and bell (motion alerts) buttons in the
  // bottom-right corner of a tile or the full view. The bell is inactive while
  // detection is off; its own setting is kept on the server.
  bindToggle(el) {
    const box = $('.mon', el);
    box.addEventListener('click', async e => {
      e.stopPropagation();
      const btn = e.target.closest('.mon-btn');
      if (!btn || box.dataset.busy || btn.getAttribute('aria-disabled') === 'true') return;
      const cam = this.cams.find(c => c.id === el.dataset.id);
      if (!cam) return;
      const s = cam.settings;
      const body = btn.classList.contains('mon-detect') ? { detect: !!s.paused } : { notify: alertsOff(s) };
      const next = { ...s };
      if ('detect' in body) next.paused = !body.detect; else { next.muted = !body.notify; next.mutedUntil = 0; }
      box.dataset.busy = '1';
      btn.dataset.busy = '1';
      this.paintToggle(el, next);
      try {
        const info = await api('PUT', `/api/cameras/${encodeURIComponent(cam.id)}/monitoring`, body);
        cam.settings = info.settings;
      } catch (err) {
        toast(err.message, false);
      } finally {
        delete box.dataset.busy;
        delete btn.dataset.busy;
        this.paintToggle(el, cam.settings);
      }
    });
  },
  paintToggle(el, s) {
    const box = $('.mon', el);
    const detect = !s.paused, notify = detect && !alertsOff(s);
    const end = !s.muted && tempMuteEnd(s);
    const eye = $('.mon-detect', box), bell = $('.mon-notify', box);
    eye.classList.toggle('off', !detect);
    eye.setAttribute('aria-pressed', String(detect));
    eye.title = detect ? 'Motion detection is on. Click to turn it off' : 'Motion detection is off. Click to turn it on';
    eye.setAttribute('aria-label', 'Detect motion');
    bell.classList.toggle('off', !notify);
    bell.setAttribute('aria-pressed', String(notify));
    bell.setAttribute('aria-disabled', String(!detect));
    bell.title = !detect ? 'Motion notifications are off because motion detection is off'
      : notify ? 'Motion notifications are on. Click to turn them off'
        : end ? `Motion notifications are muted until ${fmtTime(end).slice(0, 16)}. Click to turn them on`
          : 'Motion notifications are off. Click to turn them on';
    bell.setAttribute('aria-label', 'Notify on motion');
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
        el = tpl('tpl-live-tile');
        el.dataset.id = c.id;
        el.addEventListener('click', () => { this.full = c.id; this.render(); });
        this.bindToggle(el);
        this.tiles.set(c.id, el);
        grid.appendChild(el);
      }
      $('.name', el).textContent = c.title;
      $('.mon', el).classList.toggle('d-none', !c.settings.enabled);
      if (!$('.mon', el).dataset.busy) this.paintToggle(el, c.settings);
      $('.rec', el).classList.toggle('d-none', !c.recording || !c.online);
      if (!c.online) this.setNoSignal(el, c);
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
      $('.mon', fullEl).classList.toggle('d-none', !c.settings.enabled);
      if (!$('.mon', fullEl).dataset.busy) this.paintToggle(fullEl, c.settings);
      $('.rec', fullEl).classList.toggle('d-none', !c.recording || !c.online);
      if (!c.online) this.setNoSignal(fullEl, c);
    } else {
      fullEl.dataset.id = '';
    }
  },
  // A network camera without a stream stays in the list until it is removed
  // in Settings, so a phone that went to sleep is noticed.
  setNoSignal(el, cam) {
    const ns = $('.nosignal', el);
    const head = document.createElement('div');
    const off = !cam.settings.enabled;
    head.textContent = off ? 'Camera off' : cam.network ? 'No stream' : 'No signal';
    ns.replaceChildren(head);
    if (off) {
      const why = document.createElement('div');
      why.className = 'why';
      why.textContent = 'Turn it on in Settings';
      ns.append(why);
    } else if (cam.error) {
      const why = document.createElement('div');
      why.className = 'why';
      why.textContent = cam.error;
      ns.append(why);
    }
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
        .catch(() => this.setNoSignal(t.el, t.cam))
        .finally(() => { this.inflight[t.key] = false; });
    }
  },
};

// ---------- Records ----------

const Records = {
  limit: 60,
  items: [],
  rec: null,       // { meta, frames }
  idx: 0,
  playing: false,
  timer: null,
  openSeq: 0,      // drops a record that arrives after a newer open or a close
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
    $('.player-frame').addEventListener('click', () => this.closePlayer());
    $('#pl-prev').addEventListener('click', () => { this.pause(); this.show(this.idx - 1); });
    $('#pl-next').addEventListener('click', () => { this.pause(); this.show(this.idx + 1); });
    // The areas lie over the picture: a click there must not close the player,
    // even when there is no video to switch to.
    $('#pl-prev-rec').addEventListener('click', e => { e.stopPropagation(); this.openNeighbour(-1); });
    $('#pl-next-rec').addEventListener('click', e => { e.stopPropagation(); this.openNeighbour(1); });
    $('#pl-seek').addEventListener('input', e => { this.pause(); this.show(Number(e.target.value)); });
    $('#pl-delete').addEventListener('click', () => this.remove());
    document.addEventListener('keydown', e => {
      if (!this.rec || current !== 'records' || e.target.matches('input, select, textarea')) return;
      if (e.key === ' ') { e.preventDefault(); this.toggle(); }
      if (e.key === 'ArrowLeft') { this.pause(); this.show(this.idx - 1); }
      if (e.key === 'ArrowRight') { this.pause(); this.show(this.idx + 1); }
      if (e.key === 'Escape') this.closePlayer();
    });
    $('.player-frame img').addEventListener('load', e => {
      const { naturalWidth: w, naturalHeight: h } = e.target;
      if (w && h) $('.player-frame .picture').style.setProperty('--ar', w / h);
      this.scheduleNext();
    });
  },
  enter() {
    this.load();
    this.refreshTimer = setInterval(() => { if (!document.hidden) this.load(); }, 15000);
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
    this.showUsage(status);
    this.renderGrid();
    this.paintNeighbours();
    $('#rec-more').classList.toggle('d-none', list.length < this.limit);
  },
  showUsage(st) {
    // Under 10% of the limit left: flag it, the oldest records go soon.
    const low = st.recordsAvailable < st.recordsLimit * 0.1;
    const avail = document.createElement('span');
    avail.textContent = `${fmtBytes(st.recordsAvailable)} available`;
    if (low) {
      avail.className = 'badge text-bg-danger';
      avail.title = 'Less than 10% of the storage limit is left; the oldest records will be removed first';
    }
    $('#rec-usage').replaceChildren(
      `${st.records} record${st.records === 1 ? '' : 's'}, ${fmtBytes(st.recordsBytes)} · `, avail);
  },
  fillCameraSelect() {
    const sel = $('#rec-camera');
    const cur = sel.value;
    fillSelect(sel, [['', 'All cameras'], ...this.knownCams], cur);
  },
  renderGrid() {
    const grid = $('#rec-grid');
    grid.replaceChildren(...this.items.map(r => {
      const el = tpl('tpl-rec-tile');
      el.dataset.id = r.id;
      $('img', el).src = `/api/records/${encodeURIComponent(r.id)}/thumb?v=${r.done ? 1 : 0}`;
      $('.cam', el).textContent = r.camera;
      $('.dur', el).textContent = r.done ? fmtDur(r.end - r.start) : 'REC';
      $('.dur', el).classList.toggle('rec', !r.done);
      $('.ts', el).textContent = fmtTime(r.alertAt || r.start);
      if (!r.done) $('.tile-del', el).remove();
      return el;
    }));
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
      this.showUsage(st);
    } catch { /* usage line refreshes with the next list load */ }
  },
  // neighbour returns the listed record before (-1) or after (1) the open one
  // in time. The list is sorted newest first.
  neighbour(dir) {
    const i = this.rec ? this.items.findIndex(r => r.id === this.rec.meta.id) : -1;
    return i < 0 ? undefined : this.items[i - dir];
  },
  openNeighbour(dir) {
    const r = this.neighbour(dir);
    if (r) this.open(r.id);
  },
  paintNeighbours() {
    $('#pl-prev-rec').setAttribute('aria-disabled', String(!this.neighbour(-1)));
    $('#pl-next-rec').setAttribute('aria-disabled', String(!this.neighbour(1)));
  },
  async open(id) {
    const seq = ++this.openSeq;
    let data;
    try { data = await api('GET', `/api/records/${encodeURIComponent(id)}`); } catch (e) { toast(e.message, false); return; }
    if (seq !== this.openSeq) return;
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
    this.paintNeighbours();
    // The oldest listed record is open: fetch more so "previous" can go on.
    if (!this.neighbour(-1) && this.items.length >= this.limit) { this.limit += 60; this.load(); }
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
    this.openSeq++;
    this.pause();
    this.rec = null;
    $('#rec-player').classList.add('d-none');
    $('#rec-list').classList.remove('d-none');
  },
  async remove() {
    if (!this.rec) return;
    const btn = $('#pl-delete');
    btn.disabled = true;
    try {
      await api('DELETE', `/api/records/${encodeURIComponent(this.rec.meta.id)}`);
      toast('Record deleted');
      this.closePlayer();
      this.load();
    } catch (e) { toast(e.message, false); }
    btn.disabled = false;
  },
};

// ---------- Settings ----------
const Settings = {
  init() {
    $$('.save-settings').forEach(b => b.addEventListener('click', () => this.save()));
    const netForm = $('#net-add');
    const showNet = on => {
      netForm.classList.toggle('d-none', !on);
      $('#net-show').classList.toggle('d-none', on);
      if (on) $('#net-url').focus();
    };
    $('#net-show').addEventListener('click', () => showNet(true));
    $('#net-cancel').addEventListener('click', () => showNet(false));
    $('#net-add-btn').addEventListener('click', async () => {
      const body = {
        title: $('#net-title').value.trim(),
        url: $('#net-url').value.trim(),
        user: $('#net-user').value.trim(),
        password: $('#net-pass').value,
      };
      if (!body.url) { toast('Enter the stream URL', false); return; }
      const b = $('#net-add-btn');
      b.disabled = true;
      try {
        await api('POST', '/api/cameras', body);
        ['#net-title', '#net-url', '#net-user', '#net-pass'].forEach(id => { $(id).value = ''; });
        showNet(false);
        toast('Network camera added');
        this.load();
      } catch (e) { toast(e.message, false); }
      b.disabled = false;
    });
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
    box.replaceChildren(...cams.map(c => this.cameraCard(c, st)));
  },
  cameraCard(c, st) {
    const s = c.settings;
    const card = tpl('tpl-camera');
    const cur = `${c.width}x${c.height}`;
    const set = (sel, v) => { $(sel, card).textContent = v; };
    card.dataset.id = c.id;
    $('.title', card).value = s.title;
    this.paintHeader(card, c);
    const enabled = $('.enabled', card);
    enabled.addEventListener('change', () => this.setEnabled(card, enabled));
    set('.dev', c.node ? `${c.device} → ${c.node}` : c.device);
    set('.type', c.format ? `${c.type} · ${c.format} ${cur}` : c.type);
    if (c.error) {
      $$('.err', card).forEach(el => el.classList.toggle('d-none', false));
      set('.err-text', c.error);
    }

    const fps = $('.fps', card);
    Object.assign(fps, { min: st.minFPS, max: st.maxFPS, value: s.fps });
    set('.fps-val', `${s.fps} fps`);
    $('.fps-ticks', card).replaceChildren(...Array.from({ length: st.maxFPS - st.minFPS + 1 }, (_, i) => {
      const t = document.createElement('span');
      t.textContent = i + st.minFPS;
      return t;
    }));
    fillSelect($('.res', card), (c.resolutions.length ? c.resolutions : [cur]).map(r => [r, r]), cur);
    if (c.network) {
      // Resolution and brightness are set on the camera itself.
      $('.net-box', card).classList.remove('d-none');
      $('.res-box', card).classList.add('d-none');
      $('.bright-box', card).classList.add('d-none');
      $('.net-url', card).value = s.url || '';
      $('.net-user', card).value = s.user || '';
      $('.net-pass', card).value = s.password || '';
      const removeBtn = $('.remove-cam', card);
      removeBtn.classList.remove('d-none');
      removeBtn.addEventListener('click', () => this.removeCamera(card, s.title));
    }

    const auto = $('.auto', card), br = $('.br', card);
    auto.id = `auto-${c.id}`;
    $('label', auto.parentElement).htmlFor = auto.id;
    auto.checked = s.autoBrightness;
    br.value = s.brightness;
    set('.br-val', `${s.brightness}%`);
    $('.no-br', card).classList.toggle('d-none', c.hasBrightness);

    Object.assign($('.mp', card), { min: st.minMotionPercent, max: st.maxMotionPercent, value: s.motionPercent });
    $('.sens', card).value = s.sensitivity;
    set('.sens-val', s.sensitivity);
    fillSelect($('.afps', card), Array.from({ length: st.maxAnalysisFPS }, (_, i) => i + 1)
      .map(v => [v, `${v} frame${v > 1 ? 's' : ''} per second`]), s.analysisFps);

    // Notify depends on Detect: with detection off it is shown unchecked and
    // disabled, but its own value is kept and saved.
    const detect = $('.detect', card), notify = $('.notify', card);
    detect.id = `detect-${c.id}`;
    notify.id = `notify-${c.id}`;
    $('label', detect.parentElement).htmlFor = detect.id;
    $('label', notify.parentElement).htmlFor = notify.id;
    detect.checked = !s.paused;
    card._notify = !s.muted;
    const syncNotify = () => {
      notify.disabled = !detect.checked;
      notify.checked = detect.checked && card._notify;
    };
    syncNotify();
    detect.addEventListener('change', syncNotify);
    notify.addEventListener('change', () => { card._notify = notify.checked; });

    const syncBr = () => {
      $('.br-box', card).classList.toggle('d-none', auto.checked);
      br.disabled = auto.checked || !c.hasBrightness;
    };
    syncBr();
    auto.addEventListener('change', syncBr);
    fps.addEventListener('input', e => set('.fps-val', `${e.target.value} fps`));
    br.addEventListener('input', e => set('.br-val', `${e.target.value}%`));
    $('.sens', card).addEventListener('input', e => set('.sens-val', e.target.value));
    $('.save-cam', card).addEventListener('click', () => this.saveCamera(card));
    this.initZones(card, c);
    return card;
  },
  // Header of a camera card: on/off switch and badges. A camera that is off
  // is collapsed to its header.
  paintHeader(card, c) {
    const s = c.settings, on = !!s.enabled;
    $('.enabled', card).checked = on;
    card.classList.toggle('cam-off', !on);
    const online = $('.online', card);
    online.textContent = !on ? 'Off' : c.online ? 'Online' : 'Offline';
    online.classList.remove('text-bg-success', 'text-bg-secondary');
    online.classList.add(on && c.online ? 'text-bg-success' : 'text-bg-secondary');
    $('.paused', card).classList.toggle('d-none', !on || !s.paused);
    paintMuted(card, s);
    if (!on) $('.muted', card).classList.add('d-none');
  },
  // The switch applies at once, without the Save button.
  async setEnabled(card, input) {
    input.disabled = true;
    try {
      const info = await api('PUT', `/api/cameras/${encodeURIComponent(card.dataset.id)}/monitoring`, { enabled: input.checked });
      this.paintHeader(card, info);
      toast(info.settings.enabled ? 'Camera turned on' : 'Camera turned off');
    } catch (e) {
      input.checked = !input.checked;
      toast(e.message, false);
    }
    input.disabled = false;
  },
  // Zone editor: drag on the frame to add a rectangle, × removes one.
  // Zones are stored in frame-relative coordinates (0..1).
  initZones(card, cam) {
    const max = this.status.maxZones;
    const editor = $('.zone-editor', card), layer = $('.zone-layer', card), img = $('img', editor);
    card._zones = (cam.settings.zones || []).map(z => ({ ...z }));
    const render = () => {
      layer.replaceChildren(...card._zones.map((z, i) => {
        const el = tpl('tpl-zone');
        Object.assign(el.style, { left: `${z.x * 100}%`, top: `${z.y * 100}%`, width: `${z.w * 100}%`, height: `${z.h * 100}%` });
        const del = $('.zone-del', el);
        del.dataset.i = i;
        del.setAttribute('aria-label', `Remove zone ${i + 1}`);
        return el;
      }));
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
      paused: !$('.detect', card).checked,
      muted: !card._notify,
    };
    if (card.querySelector('.net-box:not(.d-none)')) {
      body.url = $('.net-url', card).value.trim();
      body.user = $('.net-user', card).value.trim();
      body.password = $('.net-pass', card).value;
      if (!body.url) { toast('Enter the stream URL', false); return; }
    }
    if (!body.title) { toast('Enter a camera title', false); return; }
    try {
      const info = await api('PUT', `/api/cameras/${card.dataset.id}`, body);
      this.paintHeader(card, info);
      toast('Camera settings saved');
    } catch (e) { toast(e.message, false); }
  },
  async removeCamera(card, title) {
    if (!confirm(`Remove the network camera "${title}"? Its records are kept.`)) return;
    try {
      await api('DELETE', `/api/cameras/${card.dataset.id}`);
      toast('Camera removed');
      this.load();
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
    $('#log-clear').addEventListener('click', () => { $('#log-box').replaceChildren(); });
    $('#log-auto').addEventListener('change', () => this.schedule());
  },
  enter() { this.reset(); },
  leave() { clearInterval(this.timer); },
  reset() {
    this.lastId = 0;
    $('#log-box').replaceChildren();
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
      box.append(...rows.map(e => {
        const el = tpl('tpl-log-row');
        $('.lt', el).textContent = fmtTime(Date.parse(e.time));
        const lv = $('.lv', el);
        lv.textContent = e.level;
        lv.classList.add(`lv-${e.level}`);
        $('.msg', el).textContent = e.message;
        return el;
      }));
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
