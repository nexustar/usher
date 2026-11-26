// usher SPA: the terminal layer, one shell per working directory, reached
// through any of its sessions at `#/s/<id>/terminal`. The hash is the source of
// truth: route() opens and closes it, and every exit goes through hide().

import { imeKey } from './state.js';

// Base 16-colour ANSI palette (30-37 normal, 90-97 bright), toned to read on
// the dark terminal background.
const ANSI_COLORS = [
  '#4e4e4e', '#ff7b72', '#3fb950', '#d29922', '#58a6ff', '#bc8cff', '#39c5cf', '#b9b9b9',
  '#757575', '#ffa198', '#56d364', '#e3b341', '#79c0ff', '#d2a8ff', '#56d4dd', '#f5f5f5',
];
const TERM_BG = 'var(--code-block-bg)';
const TERM_FG = 'var(--code-block-text)';
const TERM_ROW_PX = 16.25; // .term-grid 13px × line-height 1.25 (keep in sync with CSS)

function color256(n) {
  if (n < 16) return ANSI_COLORS[n];
  if (n >= 232) { const v = 8 + (n - 232) * 10; return `rgb(${v},${v},${v})`; }
  n -= 16;
  const r = Math.floor(n / 36), g = Math.floor((n % 36) / 6), b = n % 6;
  const c = (x) => (x === 0 ? 0 : 55 + x * 40);
  return `rgb(${c(r)},${c(g)},${c(b)})`;
}

const layer = document.getElementById('terminal-layer');
const screenBox = document.getElementById('term-screen');
const grid = document.getElementById('term-grid');
const input = document.getElementById('term-input');
const send = document.getElementById('term-send');
const endButton = document.getElementById('term-end');
const ctrlToggle = document.getElementById('term-ctrl-toggle');
const ctrlMenu = document.getElementById('term-ctrl-menu');

let sessionID = '';
let onRequestClose = null;
let feed = null;
let alive = false;
let requestID = null;
let epoch = 0; // discards an open outlived by a reopened or closed layer
let fitted = { cols: 0, rows: 0 }; // the size the pane was last fitted to

const base = () => '/internal/sessions/' + encodeURIComponent(sessionID) + '/terminal';

async function post(path, body) {
  const res = await fetch(base() + path, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(body),
  });
  if (!res.ok) {
    const err = await res.json().catch(() => ({}));
    throw new Error(err.error?.message || ('HTTP ' + res.status));
  }
}

function size() {
  return {
    cols: measureCols(screenBox),
    rows: Math.max(4, Math.floor((screenBox.clientHeight - 12) / TERM_ROW_PX)),
  };
}

function status(text) {
  grid.classList.add('muted');
  grid.textContent = text;
}

function setAlive(v) {
  alive = v;
  send.disabled = !v;
  endButton.disabled = !v;
}

function closeFeed() {
  if (feed) { feed.close(); feed = null; }
}

// Subscribe to changed screen snapshots, following output while near the bottom.
function openFeed() {
  closeFeed();
  fitted = size();
  const { cols, rows } = fitted;
  const es = new EventSource(base() + '/screen?cols=' + cols + '&rows=' + rows);
  feed = es;
  let last = null;
  es.addEventListener('screen', (ev) => {
    let frame;
    try { frame = JSON.parse(ev.data); } catch { return; }
    if (frame === last) return;
    last = frame;
    const atBottom = screenBox.scrollHeight - screenBox.scrollTop - screenBox.clientHeight < 40;
    grid.classList.remove('muted');
    grid.innerHTML = ansiToHtml(trimTerminalFrame(frame));
    if (atBottom) screenBox.scrollTop = screenBox.scrollHeight;
  });
  es.addEventListener('closed', () => {
    if (feed !== es) return;
    closeFeed();
    setAlive(false);
    status('terminal closed.');
  });
  es.onerror = () => {/* SSE auto-reconnects; no user-visible noise */};
}

export async function showTerminal(id, requestClose) {
  onRequestClose = requestClose;
  if (!layer.hidden && id === sessionID) return;
  const mine = ++epoch;
  closeFeed();
  sessionID = id;
  requestID = null;
  input.value = '';
  showCtrl(false);
  setAlive(false);
  status('connecting…');
  layer.hidden = false; // before measuring: a hidden layer has no size
  input.focus();
  try {
    await post('', size());
  } catch (e) {
    if (mine === epoch) status(String(e.message || e));
    return;
  }
  if (mine !== epoch) return;
  setAlive(true);
  openFeed();
}

// hide leaves the shell running. The hash follows unless route() asked.
export function dismissTerminal() { if (!layer.hidden) hide(); }
function hide() {
  layer.hidden = true;
  epoch++;
  closeFeed();
  const requestClose = onRequestClose;
  onRequestClose = null;
  requestClose?.();
}

document.getElementById('terminal-hide').addEventListener('click', hide);

export function hideTerminal() {
  if (layer.hidden) return false;
  onRequestClose = null; // closing to follow the hash; don't bounce it back
  hide();
  return true;
}

endButton.addEventListener('click', async () => {
  if (!confirm('Kill this terminal? Anything running in it stops. It is shared by every session in this directory.')) return;
  try {
    const res = await fetch(base(), { method: 'DELETE' });
    if (!res.ok) throw new Error('HTTP ' + res.status);
  } catch (e) {
    status(String(e.message || e));
    return;
  }
  setAlive(false);
  hide();
});

async function submit() {
  const text = input.value;
  if (!text || send.disabled || !alive) return;
  send.disabled = true;
  try {
    // A retry of the same text reuses the id, so the server pastes it once.
    requestID = requestID || crypto.randomUUID();
    await post('/input', { text, request_id: requestID });
    input.value = '';
    requestID = null;
  } catch (e) {
    flashError(send);
  } finally {
    send.disabled = !alive;
    input.focus();
  }
}
send.addEventListener('click', submit);
input.addEventListener('input', () => { requestID = null; });
// With nothing typed, the keyboard's own keys stand in for the buttons below.
// Text in the input keeps every key's editing meaning.
const PLAIN_KEYS = {
  ArrowUp: 'up', ArrowDown: 'down', ArrowLeft: 'left', ArrowRight: 'right',
  Tab: 'tab', Escape: 'escape', Enter: 'enter',
};
const CTRL_KEYS = 'czdxowku';
function controlFor(e) {
  if (e.metaKey || e.altKey || e.shiftKey) return '';
  if (!e.ctrlKey) return PLAIN_KEYS[e.key] || '';
  const letter = e.key.toLowerCase();
  return letter.length === 1 && CTRL_KEYS.includes(letter) ? 'ctrl-' + letter : '';
}

input.addEventListener('keydown', (e) => {
  if (imeKey(e)) return;
  const control = input.value === '' && alive ? controlFor(e) : '';
  if (control) {
    e.preventDefault();
    sendControl(control);
    return;
  }
  if (e.key === 'Enter' && !e.shiftKey) {
    e.preventDefault();
    submit();
  }
});

async function sendControl(control) {
  try {
    await post('/control', { control });
  } catch {
    const key = layer.querySelector('button[data-control="' + control + '"]');
    if (key) flashError(key);
  }
}

function flashError(el) {
  el.classList.add('term-key-err');
  setTimeout(() => el.classList.remove('term-key-err'), 500);
}

function showCtrl(open) {
  ctrlMenu.hidden = !open;
  ctrlToggle.setAttribute('aria-expanded', open ? 'true' : 'false');
}

// The ctrl-key menu closes after a pick or a click anywhere else.
layer.addEventListener('click', (e) => {
  const opening = e.target.closest('#term-ctrl-toggle') && ctrlMenu.hidden;
  showCtrl(Boolean(opening));
  const key = e.target.closest('button[data-control]');
  if (key) sendControl(key.dataset.control);
});

// Re-fit the pane when the box changes size, but not for the on-screen
// keyboard: resizing the shell on every tap into the command line would
// reflow whatever is running.
let resizeTimer = 0;
new ResizeObserver(() => {
  if (layer.hidden || !feed) return;
  screenBox.scrollTop = screenBox.scrollHeight;
  clearTimeout(resizeTimer);
  resizeTimer = setTimeout(() => {
    if (layer.hidden || !feed) return;
    const next = size();
    const typing = document.activeElement === input;
    if (next.cols === fitted.cols && (next.rows === fitted.rows || typing)) return;
    openFeed();
  }, 250);
}).observe(screenBox);
// Leaving the command line gives the height back; fit to whatever it is now.
input.addEventListener('blur', () => {
  setTimeout(() => {
    if (layer.hidden || !feed) return;
    const next = size();
    if (next.cols !== fitted.cols || next.rows !== fitted.rows) openFeed();
  }, 400);
});

// Measure terminal columns with a hidden monospace ruler.
function measureCols(boxEl) {
  const ruler = document.createElement('span');
  ruler.textContent = '0'.repeat(100);
  ruler.style.cssText =
    'position:absolute;visibility:hidden;white-space:pre;' +
    // must match the grid's font, or cols mis-measure
    'font-size:var(--term-size);font-family:var(--term-font)';
  document.body.appendChild(ruler);
  const charPx = ruler.getBoundingClientRect().width / 100;
  ruler.remove();
  if (!charPx || !boxEl) return 80;
  // clientWidth includes the side padding; trim a little so a full-width line
  // doesn't trip horizontal scroll.
  const cols = Math.floor((boxEl.clientWidth - 24) / charPx);
  return cols > 0 ? cols : 80;
}

// trimTerminalFrame drops tmux's trailing blank pad.
function trimTerminalFrame(s) {
  const lines = String(s).split('\n');
  while (lines.length &&
         lines[lines.length - 1].replace(/\x1b\[[0-9;]*m/g, '').trim() === '') {
    lines.pop();
  }
  return lines.join('\n');
}

// ansiToHtml converts a `capture-pane -e` frame (plain text + SGR colour
// escapes) into HTML spans. We style SGR (`ESC [ … m`): bold/dim/italic/
// underline/inverse, the 16 base colours, 256-colour, and truecolour. Inverse
// swaps fg/bg — that's how a TUI paints its selected menu row, the whole reason
// this mirror exists. OSC sequences (e.g. OSC 8 hyperlinks) also slip into the
// frame; we strip those whole rather than render them.
function ansiToHtml(s) {
  const str = String(s);
  let fg = null, bg = null, bold = false, dim = false, ital = false, ul = false, inv = false;
  let out = '', open = false;
  const closeSpan = () => { if (open) { out += '</span>'; open = false; } };
  const openSpan = () => {
    let f = fg, b = bg;
    if (inv) { f = bg === null ? TERM_BG : bg; b = fg === null ? TERM_FG : fg; }
    const st = [];
    if (f !== null) st.push('color:' + f);
    if (b !== null) st.push('background:' + b);
    if (bold) st.push('font-weight:600');
    if (dim) st.push('opacity:0.6');
    if (ital) st.push('font-style:italic');
    if (ul) st.push('text-decoration:underline');
    if (!st.length) return;
    out += '<span style="' + st.join(';') + '">';
    open = true;
  };
  const esc1 = (c) => (c === '&' ? '&amp;' : c === '<' ? '&lt;' : c === '>' ? '&gt;' : c);
  let i = 0;
  while (i < str.length) {
    const ch = str[i];
    if (ch === '\x1b' && str[i + 1] === '[') {
      const m = /^\x1b\[([0-9;]*)m/.exec(str.slice(i));
      if (m) {
        closeSpan();
        const ps = m[1] === '' ? [0] : m[1].split(';').map(Number);
        for (let k = 0; k < ps.length; k++) {
          const p = ps[k];
          if (p === 0) { fg = bg = null; bold = dim = ital = ul = inv = false; }
          else if (p === 1) bold = true;
          else if (p === 2) dim = true;
          else if (p === 3) ital = true;
          else if (p === 4) ul = true;
          else if (p === 7) inv = true;
          else if (p === 22) bold = dim = false;
          else if (p === 23) ital = false;
          else if (p === 24) ul = false;
          else if (p === 27) inv = false;
          else if (p >= 30 && p <= 37) fg = ANSI_COLORS[p - 30];
          else if (p >= 40 && p <= 47) bg = ANSI_COLORS[p - 40];
          else if (p >= 90 && p <= 97) fg = ANSI_COLORS[p - 90 + 8];
          else if (p >= 100 && p <= 107) bg = ANSI_COLORS[p - 100 + 8];
          else if (p === 39) fg = null;
          else if (p === 49) bg = null;
          else if (p === 38 || p === 48) {
            const mode = ps[k + 1];
            if (mode === 5) { const col = color256(ps[k + 2]); if (p === 38) fg = col; else bg = col; k += 2; }
            else if (mode === 2) { const col = `rgb(${ps[k + 2] || 0},${ps[k + 3] || 0},${ps[k + 4] || 0})`; if (p === 38) fg = col; else bg = col; k += 4; }
          }
        }
        openSpan();
        i += m[0].length;
        continue;
      }
    }
    if (ch === '\x1b' && str[i + 1] === ']') {
      // OSC (e.g. OSC 8 hyperlinks): skip through the string terminator (BEL or ESC\).
      // capture-pane keeps these even though we only style SGR — strip whole, keep text.
      const mo = /^\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)/.exec(str.slice(i));
      if (mo) { i += mo[0].length; continue; }
    }
    if (ch === '\x1b') { i++; continue; } // drop a stray/unrecognised escape
    out += esc1(ch);
    i++;
  }
  closeSpan();
  return out;
}
