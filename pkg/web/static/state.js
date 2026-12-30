// usher SPA: shared mutable state, tiny utilities, and cross-module helpers.
//
// Only state that is read or written by MORE THAN ONE module lives here.
// Module-private state stays in its own file (detail.js, sidebar.js, etc.).

// Wrap fetch so any 401 from the API navigates to /login. SSE can't see
// HTTP status, so we rely on the polling fetches (session list, etc.) to
// trip this path within a few seconds of a cookie going bad.
// API calls ask for JSON: auth proxies such as oauth2-proxy answer 401 to
// those instead of redirecting to a sign-in page fetch can't follow.
const _origFetch = window.fetch.bind(window);
window.fetch = async (input, init = {}) => {
  if (typeof input === 'string' && /^\/(api|internal)\//.test(input)) {
    const headers = new Headers(init.headers);
    if (!headers.has('Accept')) headers.set('Accept', 'application/json');
    init = { ...init, headers };
  }
  const res = await _origFetch(input, init);
  if (res.status === 401) {
    const next = encodeURIComponent(location.pathname + location.search + location.hash);
    location.href = '/login?next=' + next;
    // Return a never-resolving promise so callers don't proceed with the
    // 401 body. Navigation is about to take over the page anyway.
    return new Promise(() => {});
  }
  return res;
};

// --- DOM anchors (used by multiple views) ---
export const root = document.getElementById('root');
export const subtitle = document.getElementById('subtitle');
export const renderPillMd = document.getElementById('render-pill-md');
export const renderPillRaw = document.getElementById('render-pill-raw');

// --- cross-module mutable state ---

export let listInterval = null;
export function setListInterval(v) { listInterval = v; }

export let currentES = null;
export function setCurrentES(v) { currentES = v; }


// detail.js owns all transcript/live-turn state but needs to expose
// currentDetailId for the fork delegate and refreshSubtitle guard, and
// detailStreaming / suppressAppendScroll which render.js reads.
export let currentDetailId = null;
export function setCurrentDetailId(v) { currentDetailId = v; }

export let suppressAppendScroll = false;
export function setSuppressAppendScroll(v) { suppressAppendScroll = v; }

// --editor-url template from GET /internal/config ("" = no editor configured).
// Fetched once at boot by app.js; read by the kebab popover.
export let editorUrl = '';
export function setEditorUrl(v) { editorUrl = v; }

// https://developer.mozilla.org/en-US/docs/Web/API/Element/keydown_event#keydown_events_with_ime
export function imeKey(e) { return e.isComposing || e.keyCode === 229; }

// --- constants used by multiple modules ---

// Auto-scroll to the bottom on new content only when the user is already near
// it, so scrolling up to read history isn't yanked back down.
export const BOTTOM_THRESHOLD = 64;
export function isNearBottom(el) { return el.scrollHeight - el.scrollTop - el.clientHeight < BOTTOM_THRESHOLD; }

// --- unread tracking ------------------------------------------------------
// A session goes "unread" on a running -> settled transition (a turn finished)
// while unviewed — keyed off the status change, not last_event_at, so a long
// multi-round turn never flickers mid-flight. In-memory, clean on every load;
// the app-away case is push's job.
let viewingId = null;          // session whose detail is open
// Router sessions all run in one directory; lists show it last.
export let routerDir = '';
export function setRouterDir(v) { routerDir = v || ''; }

// Sessions the open conversation routed work to. Their permission requests
// and questions are answered from here too.
export let routedTargets = new Set();
export function setRoutedTargets(ids) { routedTargets = new Set(ids); }

let lastSessions = [];         // latest /api/v1/sessions payload — written by sidebar
export function getLastSessions() { return lastSessions; }
export function setLastSessions(v) { lastSessions = v; }

// Last user input, not file mtime, so a session doesn't jump on streaming or
// on pause/kill. Falls back to last_event_at when unset.
export const recencyKey = s => Date.parse(s.last_input_at) || Date.parse(s.last_event_at) || 0;

// recentCwds lists distinct working directories, most recently used first.
export function recentCwds(sessions) {
  const used = sessions.filter(s => s.cwd && !s.router);
  used.sort((a, b) => recencyKey(b) - recencyKey(a));
  return [...new Set(used.map(s => s.cwd))];
}
let pendingInteractionCounts = new Map(); // session id -> unresolved permission/question count
export function pendingInteractionCount(id) { return pendingInteractionCounts.get(id) || 0; }
export function setPendingInteractionCounts(v) {
  pendingInteractionCounts = v;
  if (lastSessions.length && _renderSidebarSessionsFn) _renderSidebarSessionsFn(lastSessions);
  updateTabBadge();
}
const prevStatus = {};         // id -> status at the previous poll
const unreadIds = new Set();   // sessions with an unseen finished turn

export function isUnread(s) {
  return unreadIds.has(s.id) && s.id !== viewingId && !s.archived;
}

// Mark unread on running -> settled; viewing/running/archived clears it. First
// poll has no prior status, so nothing is marked (clean slate on load).
export function reconcileUnread(allSessions) {
  for (const s of allSessions) {
    const cur = s.status, prev = prevStatus[s.id];
    if (s.id === viewingId || cur === 'running' || s.archived) {
      unreadIds.delete(s.id);
    } else if (prev === 'running') {
      unreadIds.add(s.id);
    }
    prevStatus[s.id] = cur;
  }
}

// Opening a session clears its unread and excludes it until the user leaves.
// NOTE: markViewing references renderSidebarSessions which lives in sidebar.js.
// To avoid a circular import, we use a late-bound callback that sidebar.js registers.
let _renderSidebarSessionsFn = null;
export function registerRenderSidebarSessions(fn) { _renderSidebarSessionsFn = fn; }

let _refreshSubtitleFn = null;
export function registerRefreshSubtitle(fn) { _refreshSubtitleFn = fn; }
export function refreshSubtitle(id) { if (_refreshSubtitleFn) _refreshSubtitleFn(id); }

export function markViewing(id) {
  viewingId = id;
  unreadIds.delete(id);
  if (lastSessions.length && _renderSidebarSessionsFn) _renderSidebarSessionsFn(lastSessions);
  updateTabBadge();
}
export function clearViewing() {
  viewingId = null;
  updateTabBadge();
}

const appNameMeta = document.querySelector('meta[name="application-name"]');
const appName = appNameMeta ? appNameMeta.content : 'usher';

// Count unique sessions that are unread or awaiting a permission/question.
export function updateTabBadge() {
  const attention = new Set(lastSessions.filter(isUnread).map(s => s.id));
  for (const id of pendingInteractionCounts.keys()) attention.add(id);
  const n = attention.size;
  document.title = n > 0 ? `(${n}) ${appName}` : appName;
  if ('setAppBadge' in navigator) {
    if (n > 0) navigator.setAppBadge(n).catch(() => {});
    else if ('clearAppBadge' in navigator) navigator.clearAppBadge().catch(() => {});
  }
}

// --- render mode (shared between render.js writer and state reader) ---
export let renderMode = localStorage.getItem('usher.renderMode') === 'raw' ? 'raw' : 'md';
export function setRenderModeValue(v) { renderMode = v; }

// --- drafts (shared between detail.js writer and state's input listener) ---

// growPrompt sizes the textarea to its content (CSS min/max-height clamp it to
// 1–3 lines). The delegated input listener covers every view; call it directly
// after a programmatic clear, which fires no input event.
export function growPrompt(el) {
  if (!el) return;
  el.style.height = 'auto';
  el.style.height = el.scrollHeight + 'px';
}

// Per-session prompt drafts. Routing swaps innerHTML, so unsent text in #prompt
// would vanish on switch — stash it here keyed by the mounted view, restore on
// re-mount. In-memory only (survives switching, not refresh). currentDraftKey is
// null on views with no managed draft (list/new) so their #prompt can't clobber.
const promptDrafts = new Map();
export let currentDraftKey = null;
export function setCurrentDraftKey(v) { currentDraftKey = v; }

export function restoreDraft(promptEl) {
  if (!promptEl || !currentDraftKey) return;
  const d = promptDrafts.get(currentDraftKey);
  if (d) { promptEl.value = d; growPrompt(promptEl); }
}

export function clearDraft() {
  if (currentDraftKey) promptDrafts.delete(currentDraftKey);
}

document.addEventListener('input', (e) => {
  if (e.target && e.target.id === 'prompt') {
    growPrompt(e.target);
    if (currentDraftKey) promptDrafts.set(currentDraftKey, e.target.value);
  }
});

// Per-cwd archived-disclosure expansion state. Session-only — refresh
// collapses everything, matching the assumption that browsing archived
// sessions is a rare action.
export const cwdExpanded = new Set();
export const cwdArchivedVisible = new Map();

// --- utility functions ---

// fetchBackends returns {backends: [name], models: {name: [model]},
// approvals: {name: [approval]}}, or {}.
export async function fetchBackends() {
  const res = await fetch('/api/v1/backends');
  if (!res.ok) return {};
  const list = (await res.json()).backends || [];
  return {
    backends: list.filter(b => b.writable !== false).map(b => b.name),
    models: Object.fromEntries(list.map(b => [b.name, b.models])),
    approvals: Object.fromEntries(list.map(b => [b.name, b.approvals || []])),
  };
}

// Who answers the agent's approval requests under each approval, in menu
// order.
export const APPROVALS = {
  ask: 'you decide each request',
  auto: 'a reviewer model decides most requests',
  full: 'every request is allowed',
};

// patchSession sets the fields of PATCH /api/v1/sessions/{id}.
export function patchSession(id, fields) {
  return fetch('/api/v1/sessions/' + encodeURIComponent(id), {
    method: 'PATCH',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(fields),
  });
}

// The last postOnce that got no answer.
let unanswered = null;

// postOnce POSTs JSON under an Idempotency-Key, so usher acts once however
// often it is resent: a browser may do so by itself when the connection
// drops. Repeating a call that got no answer reuses its key and so gets the
// first one's result; `fresh` opts out, where a repeat may be meant.
export async function postOnce(url, body, { fresh = false } = {}) {
  const json = JSON.stringify(body);
  let key = !fresh && unanswered?.url === url && unanswered.json === json ? unanswered.key : '';
  // Not crypto.randomUUID: it is missing on plain HTTP.
  if (!key) key = Array.from(crypto.getRandomValues(new Uint32Array(4)), n => n.toString(36)).join('-');
  if (!fresh) unanswered = { url, json, key };
  const res = await fetch(url, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json', 'Idempotency-Key': key },
    body: json,
  });
  if (unanswered?.key === key) unanswered = null;
  return res;
}

// navigator.clipboard needs a secure context; plain-HTTP deployments (e.g. a
// raw tailnet IP) fall back to execCommand. Both require a user gesture.
export function copyText(s) {
  if (navigator.clipboard && window.isSecureContext) {
    return navigator.clipboard.writeText(s).then(() => true, () => legacyCopy(s));
  }
  return Promise.resolve(legacyCopy(s));
}

function legacyCopy(s) {
  const ta = document.createElement('textarea');
  ta.value = s;
  ta.style.position = 'fixed';
  ta.style.opacity = '0';
  document.body.appendChild(ta);
  ta.select();
  let ok = false;
  try { ok = document.execCommand('copy'); } catch (_) {}
  ta.remove();
  return ok;
}

// formatArgs and parseArgs move CLI flags between an argv array and one line
// of shell-style text, so empty arguments and ones with spaces survive the
// round trip: ['--tools', ''] is `--tools ''`.
export function formatArgs(args) {
  return (args || []).map(a =>
    /^[\w@%+=:,./-]+$/.test(a) ? a : `'${a.replace(/'/g, `'\\''`)}'`
  ).join(' ');
}

// parseArgs takes single quotes literally; in double quotes and bare text a
// backslash escapes the next character. It throws on an unclosed quote.
export function parseArgs(text) {
  const args = [];
  let cur = '', inArg = false, quote = '';
  for (let i = 0; i < text.length; i++) {
    const c = text[i];
    if (quote === "'") {
      if (c === "'") quote = ''; else cur += c;
    } else if (c === '\\' && i + 1 < text.length && (!quote || '"\\'.includes(text[i + 1]))) {
      cur += text[++i];
      inArg = true;
    } else if (quote === '"') {
      if (c === '"') quote = ''; else cur += c;
    } else if (c === "'" || c === '"') {
      quote = c;
      inArg = true;
    } else if (/\s/.test(c)) {
      if (inArg) args.push(cur);
      cur = '';
      inArg = false;
    } else {
      cur += c;
      inArg = true;
    }
  }
  if (quote) throw new Error(`Unclosed ${quote} in flags`);
  if (inArg) args.push(cur);
  return args;
}

// backendName is a backend's product name; the CLI is the installed program.
const BACKEND_NAMES = {agy: 'Antigravity'};
const CLI_NAMES = {claude: 'Claude Code', agy: 'Antigravity CLI'};
export function backendName(id, cli = false) {
  return (cli && CLI_NAMES[id]) || BACKEND_NAMES[id] || id.charAt(0).toUpperCase() + id.slice(1);
}

export function esc(s) {
  return String(s).replace(/[&<>"']/g, c => ({
    '&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'
  }[c]));
}

export function fmt(iso) {
  if (!iso) return '';
  const d = new Date(iso);
  if (isNaN(d)) return '';
  return d.toLocaleString(undefined, {
    year: 'numeric', month: 'numeric', day: 'numeric',
    hour: 'numeric', minute: '2-digit',
  });
}

// --- teardown helpers (used by multiple views on route change) ---

export function closeES() {
  if (currentES) { currentES.close(); currentES = null; }
  clearViewing();
}
export function clearListInterval() {
  if (listInterval) { clearInterval(listInterval); listInterval = null; }
}
