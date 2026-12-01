// Settings: instance-wide configuration, shown as a modal over whatever view
// the user was on. One file per view is this app's granularity (there is no
// bundler), so every pane lives here and PANES is the only thing to touch when
// adding one.
//
// The dialog is a native <dialog> opened with showModal(), which supplies the
// focus trap, Esc handling, backdrop, background inertness, and focus restore
// that would otherwise be hand-written. The hash stays the single source of
// truth: route() opens and closes it, and every exit path (× button, Esc,
// backdrop click) funnels through the same `close` event.
//
// Two hashes, two levels. `#/settings` is the section list, `#/settings/<id>`
// is one section. Wide viewports show both columns at once and so never rest
// on the list alone; narrow ones drill down, phone-settings style. Which
// column is visible is left entirely to CSS — no viewport branching here, so
// there is nothing to re-run on resize or rotate.

import { esc, getLastSessions, recentCwds, fetchBackends, formatArgs, parseArgs, APPROVALS, copyText } from './state.js';
import { bindPushToggle } from './push.js';
import { attachCwdPicker, icon } from './widgets.js';

const dialog = document.getElementById('settings-dialog');
const paneHost = document.getElementById('settings-pane');
const navHost = document.getElementById('settings-nav');
const titlePane = document.getElementById('settings-title-pane');

const PANES = [
  {id: 'general', label: 'General', render: renderGeneralPane},
  {id: 'agents', label: 'Agents', render: renderAgentsPane},
  {id: 'scheduled', label: 'Scheduled', render: renderScheduledPane},
  {id: 'subscriptions', label: 'Subscriptions', render: renderUsagePane},
  {id: 'terminals', label: 'Terminals', render: renderTerminalsPane},
  {id: 'updates', label: 'Updates', render: renderUpdatesPane},
];

let onRequestClose = null;
let renderedPane = '';
// Set by edits in whichever editor form is open, cleared on save and on every
// form render. Anything that swaps the form out from under those edits —
// another list item, another pane, closing the dialog — checks it first.
let paneDirty = false;

function confirmDiscard() {
  return !paneDirty || confirm('Discard unsaved changes?');
}

// ----- shell ---------------------------------------------------------------

export function showSettings(pane, requestClose) {
  onRequestClose = requestClose;
  const selected = PANES.find(p => p.id === pane);
  // At the list level nothing is selected; General stands in so wide layouts,
  // which always show a pane, land somewhere. The narrow list level
  // suppresses the highlight in CSS, since there nothing is open yet.
  const active = selected || PANES[0];
  dialog.classList.toggle('at-pane', Boolean(selected));
  navHost.innerHTML = PANES.map(p =>
    `<a class="settings-nav-item${p === active ? ' active' : ''}" href="#/settings/${esc(p.id)}">
      <span>${esc(p.label)}</span>${icon('chevron-right', 'settings-nav-chevron')}
    </a>`
  ).join('');
  titlePane.textContent = active.label;
  if (!dialog.open) {
    dialog.showModal();
    dialog.focus(); // not the close button, which would show a focus ring unasked
  }
  // The pane is rendered even while the narrow layout is showing the list, so
  // drilling in is instant and never refetches. Backing out to the list keeps
  // the current pane rather than resetting to General, so open edits survive.
  if (selected ? renderedPane !== selected.id : renderedPane === '') {
    renderedPane = active.id;
    paneDirty = false;
    active.render(paneHost);
  }
}

export function hideSettings() {
  if (!dialog.open) return false;
  onRequestClose = null; // closing to follow the hash; don't bounce it back
  dialog.close();
  return true;
}

dialog.addEventListener('close', () => {
  renderedPane = ''; // refetch on reopen; agents may have changed meanwhile
  paneDirty = false;
  const requestClose = onRequestClose;
  onRequestClose = null;
  requestClose?.();
});
// Every close gesture asks before discarding an edited form. Esc arrives as a
// cancel event, which is preventable; the close event itself is not.
dialog.addEventListener('cancel', event => {
  if (!confirmDiscard()) event.preventDefault();
});
document.getElementById('settings-close').addEventListener('click', () => {
  if (confirmDiscard()) dialog.close();
});
dialog.addEventListener('click', event => {
  if (event.target === dialog && confirmDiscard()) dialog.close(); // backdrop only, never the panel
});

// Moving between levels replaces the hash instead of pushing it, so the whole
// settings visit stays one history entry and closing still lands on the view
// it was opened over. Left as real links for keyboard and copy-link; only the
// plain left-click is intercepted.
dialog.addEventListener('click', event => {
  const link = event.target.closest('a[href^="#/settings"]');
  if (!link || event.metaKey || event.ctrlKey || event.shiftKey || event.button !== 0) return;
  event.preventDefault();
  const href = link.getAttribute('href');
  // Only switching to another pane destroys the form; the list level keeps it.
  const target = href.startsWith('#/settings/') ? href.slice('#/settings/'.length) : renderedPane;
  if (target !== renderedPane && !confirmDiscard()) return;
  location.replace(href);
});

// ----- general pane --------------------------------------------------------

function renderGeneralPane(host) {
  host.innerHTML = `
    <div class="settings-section">
      <h2>Notifications</h2>
      <div class="settings-row">
        <div class="settings-row-text">
          <span class="settings-row-label">Push notifications</span>
          <p class="settings-row-hint">Sent when a turn finishes or a session
            needs permission.</p>
        </div>
        <button id="general-notif" class="settings-row-action" type="button" hidden></button>
        <span class="settings-row-note muted">Not available in this browser.</span>
      </div>
    </div>
    <div class="settings-section">
      <h2>Router</h2>
      <div class="settings-row">
        <div class="settings-row-text">
          <span class="settings-row-label">New conversation</span>
          <p class="settings-row-hint">Start the Router over with nothing in mind,
            on a backend and model of your choice. The current conversation
            stays in the session list.</p>
        </div>
        <button id="router-new" class="settings-row-action" type="button">Start new</button>
      </div>
    </div>`;
  document.getElementById('router-new').addEventListener('click', () => { location.hash = '#/router/new'; });
  // push.js owns the label, the disabled state, and the gesture-sensitive
  // click path; it keeps this button and the sidebar item in step.
  bindPushToggle(document.getElementById('general-notif'));
}

// ----- usage pane ----------------------------------------------------------

// Opening reads the server's cache; only Refresh starts a CLI process.
function renderUsagePane(host) {
  host.innerHTML = `
    <div class="settings-section">
      <div class="usage-toolbar">
        <h2>Accounts</h2>
        <button id="usage-refresh" class="usage-icon-btn" type="button" title="Refresh all" aria-label="Refresh all">${icon('refresh')}</button>
      </div>
      <div id="usage-body"><p class="muted">Loading…</p></div>
      <label class="settings-row">
        <div class="settings-row-text">
          <span class="settings-row-label">Continue at reset</span>
          <p class="settings-row-hint">Resume sessions when a usage limit resets.</p>
        </div>
        <input id="continue-at-reset" class="settings-row-action" type="checkbox" disabled>
      </label>
    </div>`;
  const toggle = document.getElementById('continue-at-reset');
  fetch('/internal/config').then(r => r.json()).then(cfg => {
    toggle.checked = cfg.continue_at_reset;
    toggle.disabled = cfg.read_only;
  }).catch(() => {});
  toggle.addEventListener('change', async () => {
    const on = toggle.checked;
    const res = await fetch('/internal/settings', {
      method: 'POST',
      headers: {'Content-Type': 'application/json'},
      body: JSON.stringify({continue_at_reset: on}),
    }).catch(() => null);
    if (!res?.ok) toggle.checked = !on;
  });
  const button = document.getElementById('usage-refresh');
  button.addEventListener('click', () => loadUsage(button, true));
  const body = document.getElementById('usage-body');
  body.addEventListener('click', e => {
    const start = e.target.closest('[data-login-start]');
    const cancel = e.target.closest('[data-login-cancel]');
    if (start) startLogin(start.dataset.loginStart, button);
    const copy = e.target.closest('[data-copy]');
    if (copy) copyText(copy.dataset.copy).then(ok => {
      if (!ok) return;
      copy.classList.add('copied');
      setTimeout(() => copy.classList.remove('copied'), 1200);
    });
    const check = e.target.closest('[data-usage-check]');
    if (check) loadUsage(button, true, check.dataset.usageCheck);
    if (cancel) loginRequest(cancel.dataset.loginCancel, 'DELETE', '', button);
  });
  body.addEventListener('submit', e => {
    const form = e.target.closest('[data-login-code]');
    if (!form) return;
    e.preventDefault();
    loginRequest(form.dataset.loginCode, 'POST', '/code', button, {code: form.elements.code.value});
  });
  usageHTML = '';
  loadUsage(button, false);
}

// The CLI takes seconds to start; offer Cancel meanwhile.
async function startLogin(name, button) {
  startingLogins.add(name);
  renderUsage();
  try {
    await fetch(`/api/v1/backends/${encodeURIComponent(name)}/login`, {method: 'POST'});
  } catch { /* the reload below shows what happened */ }
  startingLogins.delete(name);
  loadUsage(button, false);
}

async function loginRequest(name, method, path, button, body) {
  try {
    await fetch(`/api/v1/backends/${encodeURIComponent(name)}/login${path}`, {
      method,
      headers: body ? {'Content-Type': 'application/json'} : {},
      body: body ? JSON.stringify(body) : undefined,
    });
  } catch { /* the reload below shows what happened */ }
  loadUsage(button, false);
}

let usageHTML = '';
let usageTimer = 0;
let usageList = null;
const startingLogins = new Set(); // clicked Sign in, CLI not up yet

// only, with refresh, probes that one backend.
async function loadUsage(button, refresh, only) {
  clearTimeout(usageTimer);
  // Only a refresh of all spins the icon; reads and polls are instant.
  const all = refresh && !only;
  if (all) button.disabled = true;
  let list = null;
  const query = refresh ? '?refresh=1' + (only ? '&backend=' + encodeURIComponent(only) : '') : '';
  try {
    const res = await fetch('/api/v1/usage' + query);
    if (res.ok) list = (await res.json()).backends || [];
  } catch { /* shown below */ }
  if (all) button.disabled = false;
  const body = document.getElementById('usage-body');
  if (!body) return; // the pane was left meanwhile
  // A finished sign-in is cleared and its new account's limits fetched.
  const signedIn = (list || []).filter(b => b.login?.state === 'done');
  if (signedIn.length) {
    await Promise.all(signedIn.map(b => fetch(`/api/v1/backends/${encodeURIComponent(b.name)}/login`, {method: 'DELETE'}).catch(() => {})));
    return loadUsage(button, true, signedIn.length === 1 ? signedIn[0].name : '');
  }
  usageList = list;
  renderUsage();
  if (list?.some(b => ['starting', 'pending'].includes(b.login?.state))) {
    usageTimer = setTimeout(() => loadUsage(button, false), 2000);
  }
}

function renderUsage() {
  const body = document.getElementById('usage-body');
  if (!body) return;
  const list = usageList;
  const html = !list ? `<p class="usage-error">Could not load usage.</p>`
    : list.length ? list.map(usageCardHTML).join('')
    : `<p class="muted">No backend reports subscription limits.</p>`;
  // Polled during a sign-in; an unchanged rewrite would wipe a half-typed code.
  if (html !== usageHTML) {
    body.innerHTML = html;
    usageHTML = html;
  }
}

// One card per backend: who is signed in, the way to change that, and either
// that account's limits or the sign-in in progress.
function usageCardHTML(b) {
  const n = esc(b.name);
  const name = b.name.charAt(0).toUpperCase() + b.name.slice(1);
  const starting = startingLogins.has(b.name) || b.login?.state === 'starting';
  const pending = starting || b.login?.state === 'pending';
  // Who is signed in comes from the CLI's own status check; without one, limits
  // a live session reported still show the account works.
  const acct = b.usage?.account;
  const known = acct || b.usage;
  const signedIn = acct ? acct.signed_in : Boolean(b.usage);
  const subscribed = !acct || ['claude.ai', 'chatgpt', 'google'].includes(acct.method);
  const plan = signedIn && subscribed && !pending ? acct?.plan || b.usage?.plan : '';
  // The account itself reads as text; a bare state stays a hint.
  let state = acct?.email || 'Signed in';
  if (!subscribed) state = 'Signed in without a subscription';
  if (!signedIn) state = 'Signed out';
  if (!known) state = b.error ? 'Could not check' : 'Not checked';
  if (pending) state = starting ? 'Starting sign-in…' : 'Signing in…';
  const identity = state === acct?.email;
  const errors = b.login?.error ? `<p class="settings-row-hint usage-error">Sign-in failed: ${esc(b.login.error)}</p>` : '';
  // Each backend is checked on its own, or updated by a live session.
  const at = Date.parse(b.usage?.updated_at);
  const until = acct?.signed_in ? Date.parse(acct.expires_at) : NaN;
  const left = until - Date.now();
  const soon = left < 7 * 86400000;
  // A far expiry needs only its day; a near one is a warning with the time.
  const day = new Date(until).toLocaleDateString(undefined, {dateStyle: 'medium'});
  const expiry = left <= 0 ? `expired ${day}` : `expires ${soon ? shortTime(until) : day}`;
  const expires = Number.isNaN(until) || pending ? ''
    : `<p class="settings-row-hint${soon ? ' usage-soon' : ''}" title="${esc(new Date(until).toLocaleString())}">Sign-in ${esc(expiry)}</p>`;
  // About the limits below, so it trails them rather than crowd the account.
  const updated = Number.isNaN(at) || pending ? ''
    : `<p class="usage-updated" title="${esc(new Date(at).toLocaleString())}">Updated ${esc(shortTime(at))}</p>`;
  // Unknown until checked: offering to sign in would presume signed out.
  const unchecked = !pending && !known;
  const action = pending ? 'Cancel' : 'Sign in';
  const windows = b.usage?.windows || [];
  let rows = windows.map(w => {
    const pct = Math.max(0, Math.min(100, Math.round(w.used_percent)));
    return `<div class="settings-row">
      <div class="settings-row-text">
        <span class="settings-row-label">${esc(windowLabel(w.window_minutes, w.model))}</span>
        <p class="settings-row-hint">${esc(resetText(w.resets_at))}</p>
      </div>
      <div class="usage-meter${pct >= 90 ? ' high' : ''}">
        <span class="usage-bar"><span style="width:${pct}%"></span></span>
        <span class="usage-pct">${pct}%</span>
      </div>
    </div>`;
  }).join('');
  if (signedIn && known && !windows.length && !b.error) {
    rows = `<div class="settings-row"><span class="muted">No subscription limits for this account.</span></div>`;
  }
  // A failed check concerns the limits, not who is signed in.
  if (b.error && !pending) rows += `<p class="usage-error">${esc(b.error)}</p>`;
  return `<div class="usage-card">
      <div class="settings-row">
        <div class="settings-row-text">
          <span class="settings-row-label usage-name">${esc(name)}${plan ? `<span class="usage-plan">${esc(plan.charAt(0).toUpperCase() + plan.slice(1))}</span>` : ''}</span>
          <p class="settings-row-hint${identity ? ' usage-account' : ''}">${esc(state)}</p>
          ${expires}
          ${errors}
        </div>
        ${unchecked
          ? `<button class="settings-row-action" type="button" data-usage-check="${n}">Check</button>`
          : `<button class="settings-row-action" type="button" data-login-${pending ? 'cancel' : 'start'}="${n}">${action}</button>`}
      </div>
      ${starting ? '' : pending ? loginHTML(b) : rows}
      ${updated}
    </div>`;
}

// Message timestamps without the seconds, and without the date when it is today.
function shortTime(at) {
  const d = new Date(at);
  const time = {hour: 'numeric', minute: '2-digit'};
  return d.toDateString() === new Date().toDateString() ? d.toLocaleTimeString(undefined, time)
    : d.toLocaleString(undefined, {weekday: 'short', month: 'short', day: 'numeric', ...time});
}

function copyButtonHTML(text, label, cls = '') {
  return `<button type="button" class="usage-icon-btn usage-copy${cls}" data-copy="${esc(text)}" aria-label="${label}" title="${label}">${icon('copy')}${icon('check')}</button>`;
}

function loginHTML(b) {
  const l = b.login;
  // Codex's short URL may be typed on another device; Claude's is a long one-off.
  const link = `<a href="${esc(l.url)}" target="_blank" rel="noopener">${l.user_code ? esc(l.url) : 'the sign-in page'}</a>`
    + copyButtonHTML(l.url, 'Copy link', ' usage-copy-inline');
  const steps = l.user_code
    ? `<p class="settings-row-hint">Open ${link} and enter this code:</p>
       <span class="usage-login-code-row">
         <code class="usage-login-code">${esc(l.user_code)}</code>
         ${copyButtonHTML(l.user_code, 'Copy code')}
       </span>
       <p class="settings-row-hint">Waiting for you to finish in the browser…</p>`
    : `<p class="settings-row-hint">Open ${link}, sign in, then paste the code it shows.</p>`;
  const form = l.needs_code
    ? `<form class="usage-login-form" data-login-code="${esc(b.name)}">
        <input name="code" autocomplete="off" spellcheck="false" placeholder="Code" required>
        <button class="settings-row-action" type="submit">Submit</button>
      </form>`
    : '';
  return `<div class="usage-login">${steps}${form}</div>`;
}

function windowLabel(minutes, model) {
  const length = minutes === 10080 ? 'Weekly'
    : minutes % 1440 === 0 ? `${minutes / 1440}-day`
    : minutes % 60 === 0 ? `${minutes / 60}-hour` : `${minutes}-minute`;
  return `${length} limit${model ? ` (${model})` : ''}`;
}

function resetText(resetsAt) {
  const at = resetsAt ? Date.parse(resetsAt) : NaN;
  if (Number.isNaN(at)) return '';
  const mins = Math.round((at - Date.now()) / 60000);
  if (mins <= 0) return 'Reset since last report';
  if (mins < 60) return `Resets in ${mins}m`;
  if (mins < 24 * 60) return `Resets in ${Math.floor(mins / 60)}h ${mins % 60}m`;
  return 'Resets ' + new Date(at).toLocaleString(undefined, {weekday: 'short', hour: 'numeric', minute: '2-digit'});
}

// ----- updates pane --------------------------------------------------------

// ----- terminals pane ------------------------------------------------------

// Every live shell, including ones whose sessions are archived or deleted.
async function renderTerminalsPane(host) {
  host.innerHTML = `
    <div class="settings-section">
      <p class="cfg-intro">Simple terminals for quick, temporary use.</p>
      <div id="terminals-body"><p class="muted">Loading…</p></div>
    </div>`;
  const body = document.getElementById('terminals-body');
  const load = async () => {
    let terminals;
    try {
      const res = await fetch('/internal/terminals');
      if (!res.ok) throw new Error('HTTP ' + res.status);
      terminals = (await res.json()).terminals || [];
    } catch (error) {
      body.innerHTML = `<p class="err">${esc(error.message || error)}</p>`;
      return;
    }
    if (!body.isConnected) return;
    body.innerHTML = terminals.length ? terminals.map(t => `
      <div class="settings-row">
        <span class="settings-row-text">
          <span class="settings-row-label terminals-cwd">${esc(t.cwd || t.key)}</span>
          <span class="settings-row-hint">${t.session_id
            ? `<a href="#/s/${esc(encodeURIComponent(t.session_id))}/terminal">Open</a>`
            : `Unknown: check it manually. <code>${esc(t.attach || '')}</code>`}</span>
        </span>
        <button class="settings-row-action" type="button" data-close="${esc(t.key)}">Kill</button>
      </div>`).join('') : '<p class="muted">No terminals running.</p>';
  };
  body.addEventListener('click', async e => {
    const button = e.target.closest('[data-close]');
    if (!button || !confirm('Kill this terminal? Anything running in it stops.')) return;
    button.disabled = true;
    try {
      await fetch('/internal/terminals/' + encodeURIComponent(button.dataset.close), {method: 'DELETE'});
    } catch { /* the reload below shows what happened */ }
    load();
  });
  load();
}

function renderUpdatesPane(host) {
  host.innerHTML = `
    <div class="settings-section">
      <div id="updates-body"><p class="muted">Loading…</p></div>
      <div class="settings-row">
        <span class="settings-row-text"></span>
        <button id="updates-check" class="settings-row-action" type="button">Check for updates</button>
      </div>
    </div>`;
  updatesHTML = '';
  const button = document.getElementById('updates-check');
  button.addEventListener('click', () => loadUpdates(button, true));
  document.getElementById('updates-body').addEventListener('click', e => {
    const update = e.target.closest('[data-update]');
    if (update) startUpdate(update.dataset.update, button);
  });
  loadUpdates(button, false);
}

async function startUpdate(name, button) {
  try {
    await fetch('/api/v1/updates/' + encodeURIComponent(name), {method: 'POST'});
  } catch { /* the reload below shows what happened */ }
  loadUpdates(button, false);
}

let updatesHTML = '';
let updatesTimer = 0;

async function loadUpdates(button, refresh) {
  clearTimeout(updatesTimer);
  if (refresh) button.disabled = true;
  let list = null;
  try {
    const res = await fetch('/api/v1/updates' + (refresh ? '?refresh=1' : ''));
    if (res.ok) list = (await res.json()).agents || [];
  } catch { /* shown below */ }
  button.disabled = false;
  const body = document.getElementById('updates-body');
  if (!body) return; // the pane was left meanwhile
  // Without the CLI there is nothing to update.
  const agents = (list || []).filter(a => a.path || !a.check_error);
  const html = !list ? `<p class="usage-error">Could not load updates.</p>`
    : agents.length ? agents.map(updateRowHTML).join('')
    : `<p class="muted">No agent CLI to update.</p>`;
  // Polled while an update runs; an unchanged rewrite would drop the log's scroll.
  if (html !== updatesHTML) {
    body.innerHTML = html;
    updatesHTML = html;
  }
  if ((list || []).some(a => a.updating)) {
    updatesTimer = setTimeout(() => loadUpdates(button, false), 1000);
  }
}

function updateHint(a) {
  if (a.update_available) return `${a.latest} available`;
  if (a.latest) return 'Up to date';
  return a.checked_at ? '' : 'Not checked';
}

function updateRowHTML(a) {
  const name = a.name === 'claude' ? 'Claude Code' : a.name.charAt(0).toUpperCase() + a.name.slice(1);
  const action = a.updating || a.update_available
    ? `<button class="settings-row-action" type="button" data-update="${esc(a.name)}"${a.updating ? ' disabled' : ''}>${a.updating ? 'Updating…' : 'Update'}</button>`
    : '';
  let html = `<div class="settings-row">
      <div class="settings-row-text">
        <span class="settings-row-label">${esc(name)} ${esc(a.current || '')}</span>
        <p class="settings-row-hint">${esc(updateHint(a))}</p>
      </div>
      ${action}
    </div>`;
  // A finished update's log is noise unless it failed.
  if (a.output && (a.updating || a.update_error)) html += `<pre class="update-output">${esc(a.output)}</pre>`;
  if (a.check_error) html += `<p class="usage-error">${esc(a.check_error)}</p>`;
  if (a.update_error) html += `<p class="usage-error">Update failed. Run <code>${esc(a.command)}</code></p>`;
  return html;
}

// ----- agents pane ---------------------------------------------------------

let selectedName = '';
let agents = [];
let catalogs = {};
let approvalCatalogs = {};
let backends = [];

// One scannable line per agent, so the list is useful without clicking.
function agentSummary(agent) {
  return [agent.backend, agent.model].filter(Boolean).join(' · ') || 'no defaults';
}

function renderList() {
  const list = document.getElementById('agent-list');
  if (!list) return;
  list.innerHTML = agents.map(agent => `
    <button type="button" class="cfg-row${agent.name === selectedName ? ' active' : ''}"
            data-agent-name="${esc(agent.name)}">
      <span class="cfg-row-name">${esc(agent.name)}</span>
      <small>${esc(agentSummary(agent))}</small>
    </button>`).join('');
  list.querySelectorAll('[data-agent-name]').forEach(button => {
    button.addEventListener('click', () => {
      if (button.dataset.agentName === selectedName || !confirmDiscard()) return;
      selectedName = button.dataset.agentName;
      renderList();
      renderForm(agents.find(agent => agent.name === selectedName));
    });
  });
}

function optionsHTML(rows, selected) {
  return rows.map(row =>
    `<option value="${esc(row.value)}"${row.value === selected ? ' selected' : ''}>${esc(row.label)}</option>`
  ).join('');
}

// No "unspecified" row, here or in the model list: the forms always write a
// concrete backend and model, as the composer does. An empty field is still
// legal over the API and in a hand-edited file, where it means "inherit", but
// offering that as a picker row invents a third state nothing else has.
function backendOptions(selected) {
  const rows = backends.map(name => ({value: name, label: name.charAt(0).toUpperCase() + name.slice(1)}));
  if (selected && !backends.includes(selected)) {
    rows.push({value: selected, label: selected + ' (unavailable)'});
  }
  return optionsHTML(rows, selected);
}

// A backend whose catalog usher can't read still needs one choice, and
// "default" is the sentinel that hands the pick back to the backend.
function effortOptions(backend, model, selected) {
  const entry = (catalogs[backend] || []).find(m => m.id === model);
  const options = [{id: '', label: 'Default'}, ...((entry && entry.thinking_levels) || []).map(l => ({id: l, label: l}))];
  if (selected && !options.some(o => o.id === selected)) {
    options.push({id: selected, label: selected + ' (unavailable)'});
  }
  return options.map(o =>
    `<option value="${esc(o.id)}"${o.id === selected ? ' selected' : ''}>${esc(o.label)}</option>`
  ).join('');
}

// approvalOptions lists the backend's approvals; with no backend pinned, all
// of them. An agent that names none asks.
function approvalOptions(backend, selected) {
  const approvals = backend ? (approvalCatalogs[backend] || []) : Object.keys(APPROVALS);
  selected = selected || 'ask';
  const options = approvals.map(a => ({id: a, label: a + ' — ' + APPROVALS[a]}));
  if (selected && !options.some(o => o.id === selected)) {
    options.push({id: selected, label: selected + ' (unavailable)'});
  }
  return options.map(o =>
    `<option value="${esc(o.id)}"${o.id === selected ? ' selected' : ''}>${esc(o.label)}</option>`
  ).join('');
}

function modelOptions(backend, selected) {
  const models = catalogs[backend] || [];
  const options = models.length ? [...models] : [{id: 'default', display_name: 'Default'}];
  if (selected === 'default' && !options.some(model => model.id === selected)) {
    options.unshift({id: 'default', display_name: 'Default'});
  }
  if (selected && !options.some(model => model.id === selected)) {
    options.push({id: selected, display_name: selected + ' (unavailable)'});
  }
  return options.map(model =>
    `<option value="${esc(model.id)}"${model.id === selected ? ' selected' : ''}>${esc(model.display_name || model.id)}</option>`
  ).join('');
}

// The Mermaid box adds or removes exactly this paragraph; its check follows the text.
const MERMAID_HINT = 'This interface renders ```mermaid code blocks as diagrams. Use one only when it explains ' +
  'something better than prose: branching flows, interactions between components, state machines. Otherwise write prose.';

function toggleHint(text, hint, on) {
  if (on) return text.trim() ? hint + '\n\n' + text.trimStart() : hint;
  return text.replace(hint, '').replace(/\n{3,}/g, '\n\n').trim();
}

function renderForm(agent, copy = false) {
  const host = document.getElementById('agent-editor');
  if (!host) return;
  const creating = !agent || copy;
  // The default agent keeps its name, and goes back to the built-in one
  // instead of away.
  const isDefault = !creating && agent.name === 'default';
  const value = agent || {
    name: '', cwd: '', backend: '', model: '', effort: '', append_system_prompt: '',
    approval: '',
  };
  // "+ new" copies the default agent under no name; Duplicate keeps one.
  const name = copy && value.name ? value.name + '-copy' : value.name;
  const selectedBackend = value.backend || backends[0] || '';
  host.innerHTML = `
    <form class="cfg-form">
      <label>
        <span>Name</span>
        <input name="name" class="mono" value="${esc(name)}" required placeholder="no spaces or /"${isDefault ? ' readonly' : ''}
               autocapitalize="off" autocorrect="off" spellcheck="false">
      </label>
      <label><span>cwd</span><input name="cwd" value="${esc(value.cwd || '')}"
        autocomplete="off" placeholder="/absolute/path or ~"></label>
      <div class="cfg-form-pair">
        <label><span>Backend</span><select name="backend">${backendOptions(selectedBackend)}</select></label>
        <label><span>Model</span><select name="model">${modelOptions(selectedBackend, value.model || '')}</select></label>
      </div>
      <label><span>Effort</span><select name="effort">${effortOptions(selectedBackend, value.model || '', value.effort || '')}</select></label>
      <label><span>Approval</span><select name="approval">${approvalOptions(selectedBackend, value.approval || '')}</select></label>
      <details class="cfg-form-advanced"${value.append_system_prompt || (value.extra_args || []).length ? ' open' : ''}>
        <summary>Advanced</summary>
        <label class="cfg-form-check"><input type="checkbox" class="agent-mermaid">
          <span>Suggest Mermaid diagrams</span></label>
        <label><span>Append system prompt</span>
          <textarea name="append_system_prompt" rows="6" placeholder="Additional instructions for sessions created with this agent…">${esc(value.append_system_prompt || '')}</textarea>
        </label>
        <label><span>Extra CLI flags</span>
          <input name="extra_args" class="mono" value="${esc(formatArgs(value.extra_args))}"
                 autocapitalize="off" autocorrect="off" spellcheck="false"
                 placeholder="Flags added when spawning this agent's backend, quoted as in a shell">
        </label>
      </details>
      <div class="cfg-form-error err" hidden></div>
      <div class="cfg-form-actions">
        ${creating || value.builtin ? '' : `<button type="button" class="danger agent-delete">${isDefault ? 'Reset' : 'Delete'}</button>`}
        ${creating ? '' : '<button type="button" class="agent-copy">Duplicate</button>'}
        <button type="submit" class="primary agent-save">${creating ? 'Create agent' : 'Save'}</button>
      </div>
    </form>`;

  paneDirty = false; // fresh render reflects the stored agent (or a blank)
  const form = host.querySelector('form');
  attachCwdPicker(form.elements.cwd, recentCwds(getLastSessions()));
  const backendEl = form.elements.backend;
  const modelEl = form.elements.model;
  const effortEl = form.elements.effort;
  const approvalEl = form.elements.approval;
  const refreshEffort = () => {
    const kept = effortEl.value;
    effortEl.innerHTML = effortOptions(backendEl.value, modelEl.value, '');
    if ([...effortEl.options].some(o => o.value === kept)) effortEl.value = kept;
  };
  const extraArgsEl = form.elements.extra_args;
  backendEl.addEventListener('change', () => {
    // Flags are one CLI's: they stay only on the backend they came with.
    extraArgsEl.value = backendEl.value === selectedBackend ? formatArgs(value.extra_args) : '';
    modelEl.innerHTML = modelOptions(backendEl.value, '');
    refreshEffort();
    const kept = approvalEl.value;
    approvalEl.innerHTML = approvalOptions(backendEl.value, '');
    if ([...approvalEl.options].some(o => o.value === kept)) approvalEl.value = kept;
  });
  modelEl.addEventListener('change', refreshEffort);
  const promptEl = form.elements.append_system_prompt;
  const mermaidEl = form.querySelector('.agent-mermaid');
  const refreshMermaid = () => { mermaidEl.checked = promptEl.value.includes(MERMAID_HINT); };
  mermaidEl.addEventListener('change', () => {
    promptEl.value = toggleHint(promptEl.value, MERMAID_HINT, mermaidEl.checked);
  });
  promptEl.addEventListener('input', refreshMermaid);
  refreshMermaid();
  const showError = message => {
    const error = form.querySelector('.cfg-form-error');
    error.textContent = message;
    error.hidden = false;
  };
  // Drop the confirmation as soon as the form is dirty again.
  form.addEventListener('input', () => {
    paneDirty = true;
    const save = form.querySelector('.agent-save');
    if (save.textContent === 'Saved') save.textContent = 'Save';
  });
  form.addEventListener('submit', async event => {
    event.preventDefault();
    const payload = Object.fromEntries(new FormData(form));
    let extraArgs;
    try {
      extraArgs = parseArgs(form.elements.extra_args.value);
    } catch (error) {
      showError(error.message);
      return;
    }
    payload.extra_args = extraArgs.length ? extraArgs : undefined;
    const response = await fetch(creating ? '/api/v1/agents' : '/api/v1/agents/' + encodeURIComponent(value.name), {
      method: creating ? 'POST' : 'PUT',
      headers: {'Content-Type': 'application/json'},
      body: JSON.stringify(payload),
    }).catch(error => ({ok: false, json: async () => ({error: {message: error.message}})}));
    const body = await response.json().catch(() => ({}));
    if (!response.ok) {
      showError(body.error?.message || ('HTTP ' + response.status));
      return;
    }
    paneDirty = false;
    // Take the name back from the server: it trims and lowercases, and may have
    // just been renamed, so echoing what was typed would lose the selection.
    selectedName = body.name || '';
    agents = creating
      ? [...agents.filter(agent => agent.name !== body.name), body]
      : agents.map(agent => (agent.name === value.name ? body : agent));
    // Refresh only the list. Re-rendering the form here would reset focus, the
    // caret, and any height the user dragged the textarea to — and would wipe
    // the confirmation below before it was ever painted. A fresh create is the
    // exception: the form has to switch into edit mode to grow its buttons and
    // start issuing PUTs.
    value.name = body.name;
    renderList();
    if (creating || value.builtin) {
      renderForm(body);
    }
    const save = document.querySelector('#agent-editor .agent-save');
    if (save) save.textContent = 'Saved';
  });
  host.querySelector('.agent-copy')?.addEventListener('click', () => {
    if (confirmDiscard()) renderForm(value, true);
  });
  host.querySelector('.agent-delete')?.addEventListener('click', async () => {
    const ask = isDefault
      ? 'Reset the default agent to the built-in one? Existing sessions are not affected.'
      : `Delete agent “${value.name}”? Existing sessions are not affected.`;
    if (!confirm(ask)) return;
    const response = await fetch('/api/v1/agents/' + encodeURIComponent(value.name), {method: 'DELETE'});
    if (!response.ok) {
      const body = await response.json().catch(() => ({}));
      showError(body.error?.message || ('HTTP ' + response.status));
      return;
    }
    selectedName = isDefault ? value.name : '';
    await loadAgents();
  });
}

// Both panes need the installed backends and their model catalogs; both fetch
// on open rather than caching, since a backend can be enabled under usher.
async function loadCatalogs() {
  const data = await fetchBackends().catch(() => ({}));
  backends = data.backends || [];
  catalogs = data.models || {};
  approvalCatalogs = data.approvals || {};
}

async function loadAgentList() {
  const response = await fetch('/api/v1/agents');
  const data = response.ok ? await response.json() : {agents: []};
  agents = data.agents || [];
}

async function loadAgents() {
  await loadAgentList();
  if (selectedName && !agents.some(agent => agent.name === selectedName)) selectedName = '';
  if (!selectedName && agents.length) selectedName = agents[0].name;
  renderList();
  renderForm(selectedName ? agents.find(agent => agent.name === selectedName) : null);
}

async function renderAgentsPane(host) {
  host.innerHTML = `
    <div class="cfg-pane">
      <div class="cfg-pane-list">
        <div class="cfg-pane-heading">
          <p class="cfg-intro">Presets for new sessions.</p>
          <button id="agent-new" type="button">+ new</button>
        </div>
        <div id="agent-list"></div>
      </div>
      <div id="agent-editor" class="cfg-pane-editor"></div>
    </div>`;
  document.getElementById('agent-new').addEventListener('click', () => {
    if (!confirmDiscard()) return;
    selectedName = '';
    renderList();
    // A new agent starts from the default one: the baseline it was set up as.
    const base = agents.find(agent => agent.name === 'default');
    renderForm(base ? {...base, name: ''} : null, true);
    host.querySelector('.cfg-form input[name="name"]')?.focus();
  });
  try {
    await loadCatalogs();
    await loadAgents();
  } catch (error) {
    document.getElementById('agent-editor').innerHTML = `<p class="err">${esc(error.message || error)}</p>`;
  }
}

// ----- scheduled pane ------------------------------------------------------
// Same list-beside-editor shape as Agents, over /api/v1/schedules. A task's
// fields are the composer's, plus when to fire.

let schedules = [];
let selectedScheduleID = '';
// The zone name the server reads cron expressions on, from /api/v1/schedules.
let serverZone = '';

// Two clocks meet in this pane: the server reads cron expressions on its own,
// while timestamps render in the browser's. So the cron field is labelled with
// the server's zone, and each timestamp carries its own.
function fmtZoned(iso) {
  if (!iso) return '';
  const date = new Date(iso);
  if (isNaN(date)) return '';
  return date.toLocaleString(undefined, {
    year: 'numeric', month: 'numeric', day: 'numeric',
    hour: 'numeric', minute: '2-digit', timeZoneName: 'short',
  });
}

// Shortcuts, not a picker — the field still takes any cron expression. They
// are buttons rather than the input's datalist because nothing hints a
// datalist is there: an autocomplete list no one can see is a feature no one
// finds, and the people typing `0 9 * * 1-5` on a phone need it most.
const CRON_PRESETS = [
  ['0 9 * * mon-fri', 'Weekdays 9am'],
  ['0 3 * * *', 'Nightly 3am'],
  ['0 * * * *', 'Hourly'],
  ['0 */6 * * *', 'Every 6 hours'],
];

// "None" is a real choice — a task may name no agent — unlike the backend and
// model lists, which never offer one.
function agentOptions(selected) {
  const rows = [{value: '', label: 'None'}, ...agents.map(a => ({value: a.name, label: a.name}))];
  if (selected && !agents.some(a => a.name === selected)) {
    rows.push({value: selected, label: selected + ' (unavailable)'});
  }
  return optionsHTML(rows, selected);
}

function renderScheduleList() {
  const list = document.getElementById('sched-list');
  if (!list) return;
  list.innerHTML = schedules.map(task => `
    <div class="sched-row">
      <button type="button" class="cfg-row${task.id === selectedScheduleID ? ' active' : ''}"
              data-sched-id="${esc(task.id)}">
        <span class="${task.enabled ? '' : 'sched-paused'}">${esc(task.name)}</span>
        <small>${esc(task.cron)}</small>
      </button>
      <label class="sched-toggle" title="Enabled">
        <input type="checkbox" data-toggle-id="${esc(task.id)}"${task.enabled ? ' checked' : ''}>
      </label>
    </div>`).join('');
  list.querySelectorAll('[data-sched-id]').forEach(button => {
    button.addEventListener('click', () => {
      if (button.dataset.schedId === selectedScheduleID || !confirmDiscard()) return;
      selectedScheduleID = button.dataset.schedId;
      renderScheduleList();
      renderScheduleForm(schedules.find(task => task.id === selectedScheduleID));
    });
  });
  list.querySelectorAll('[data-toggle-id]').forEach(box => {
    box.addEventListener('change', () => toggleSchedule(box.dataset.toggleId, box.checked));
  });
}

// The switch saves on the spot — being one click is the whole reason it is out
// here — and writes the answer back into the task object the editor is holding,
// so a form open on this task does not submit a stale enabled later.
async function toggleSchedule(id, enabled) {
  const task = schedules.find(entry => entry.id === id);
  if (!task) return;
  const response = await fetch('/api/v1/schedules/' + encodeURIComponent(id), {
    method: 'PUT',
    headers: {'Content-Type': 'application/json'},
    body: JSON.stringify({...task, enabled}),
  }).catch(() => ({ok: false, json: async () => ({})}));
  if (!response.ok) {
    // Flip the switch back from the unchanged task object; reloading here
    // would re-render the editor over a form that may hold edits.
    renderScheduleList();
    return;
  }
  Object.assign(task, await response.json().catch(() => ({})));
  renderScheduleList();
  if (id === selectedScheduleID) {
    // Only the status block: the fields may hold edits in progress.
    const status = document.querySelector('#sched-editor .sched-status');
    if (status) status.innerHTML = scheduleStatusHTML(task);
  }
}

// When the runner will start this task next — its own cron reading, not a
// second implementation in the browser. Nothing here says what earlier runs
// did. "Overdue" is the one place a stopped runner becomes visible.
function scheduleStatusHTML(task) {
  if (!task) return '';
  let when = task.enabled ? 'never' : 'paused';
  if (task.next_run) {
    const overdue = new Date(task.next_run) < new Date();
    when = esc(fmtZoned(task.next_run) + (overdue ? ' (overdue, runs shortly)' : ''));
  }
  return `<span><span class="sched-status-label">Next run</span>${when}</span>`;
}

function renderScheduleForm(task) {
  const host = document.getElementById('sched-editor');
  if (!host) return;
  const creating = !task;
  const value = task || {
    name: '', enabled: true, cron: CRON_PRESETS[0][0],
    agent: '', cwd: '', backend: '', model: '', prompt: '',
  };
  const selectedBackend = value.backend || backends[0] || '';
  host.innerHTML = `
    <form class="cfg-form">
      <label><span>Name</span>
        <input name="name" value="${esc(value.name || '')}" required placeholder="Nightly test run"></label>
      <label>
        <span>Cron${serverZone ? ` (${esc(serverZone)})` : ''}</span>
        <input name="cron" class="mono" value="${esc(value.cron || '')}"
               autocapitalize="off" autocorrect="off" spellcheck="false"></label>
      <div class="sched-presets">${CRON_PRESETS.map(
        ([expr, label]) => `<button type="button" class="sched-preset" data-cron="${esc(expr)}">${esc(label)}</button>`
      ).join('')}</div>
      <small class="cfg-field-hint"><code>minute hour day month weekday</code></small>
      <label><span>Agent</span><select name="agent">${
        agentOptions(value.agent || '')
      }</select></label>
      <label><span>cwd</span><input name="cwd" value="${esc(value.cwd || '')}"
        autocomplete="off" placeholder="/absolute/path or ~"></label>
      <div class="cfg-form-pair">
        <label><span>Backend</span><select name="backend">${backendOptions(selectedBackend)}</select></label>
        <label><span>Model</span><select name="model">${
          modelOptions(selectedBackend, value.model || '')
        }</select></label>
      </div>
      <label><span>Prompt</span>
        <textarea name="prompt" rows="6" required
          placeholder="The message each run starts its session with…">${esc(value.prompt || '')}</textarea>
      </label>
      ${task ? `<div class="sched-status">${scheduleStatusHTML(task)}</div>` : ''}
      <div class="cfg-form-error err" hidden></div>
      <div class="cfg-form-actions">
        ${creating ? '' : `<button type="button" class="danger sched-delete">Delete</button>
          <button type="button" class="sched-run">Run now</button>`}
        <button type="submit" class="primary sched-save">${creating ? 'Create schedule' : 'Save'}</button>
      </div>
    </form>`;

  paneDirty = false;
  const form = host.querySelector('form');
  attachCwdPicker(form.elements.cwd, recentCwds(getLastSessions()));
  const showError = message => {
    const error = form.querySelector('.cfg-form-error');
    error.textContent = message;
    error.hidden = false;
  };
  // Fill the field rather than submit: a preset is a starting point, and the
  // dispatched event runs the same dirty-tracking the keyboard path does.
  form.querySelectorAll('.sched-preset').forEach(button => {
    button.addEventListener('click', () => {
      form.elements.cron.value = button.dataset.cron;
      form.elements.cron.dispatchEvent(new Event('input', {bubbles: true}));
    });
  });
  const backendEl = form.elements.backend;
  backendEl.addEventListener('change', () => {
    form.elements.model.innerHTML = modelOptions(backendEl.value, '');
  });
  // Picking an agent fills the fields it has an opinion about and leaves them
  // editable, exactly as the composer does — so what the task stores is always
  // the concrete configuration it will run with.
  form.elements.agent.addEventListener('change', () => {
    const profile = agents.find(a => a.name === form.elements.agent.value);
    if (!profile) return;
    if (profile.cwd) form.elements.cwd.value = profile.cwd;
    if (profile.backend) backendEl.value = profile.backend;
    form.elements.model.innerHTML = modelOptions(backendEl.value, profile.model || '');
  });
  form.addEventListener('input', () => {
    paneDirty = true;
    const save = form.querySelector('.sched-save');
    if (save.textContent === 'Saved') save.textContent = 'Save';
  });

  form.addEventListener('submit', async event => {
    event.preventDefault();
    const payload = {
      name: form.elements.name.value,
      enabled: value.enabled, // owned by the list's switch, not by this form
      cron: form.elements.cron.value,
      agent: form.elements.agent.value,
      cwd: form.elements.cwd.value,
      backend: form.elements.backend.value,
      model: form.elements.model.value,
      prompt: form.elements.prompt.value,
    };
    const response = await fetch(creating ? '/api/v1/schedules' : '/api/v1/schedules/' + encodeURIComponent(value.id), {
      method: creating ? 'POST' : 'PUT',
      headers: {'Content-Type': 'application/json'},
      body: JSON.stringify(payload),
    }).catch(error => ({ok: false, json: async () => ({error: {message: error.message}})}));
    const body = await response.json().catch(() => ({}));
    if (!response.ok) {
      showError(body.error?.message || ('HTTP ' + response.status));
      return;
    }
    paneDirty = false;
    selectedScheduleID = body.id;
    if (creating) {
      schedules = [...schedules, body];
    } else {
      // Merged into the object the list holds, not swapped for a new one: the
      // toggle writes enabled into it, and the next save reads it back.
      Object.assign(value, body);
    }
    renderScheduleList();
    if (creating) {
      // Switch into edit mode: grow the delete/run buttons and start issuing
      // PUTs against the id the server just assigned.
      renderScheduleForm(body);
    } else {
      // Keep the fields as typed (caret, scroll), but next_run has just moved.
      form.querySelector('.sched-status').innerHTML = scheduleStatusHTML(value);
    }
    const save = document.querySelector('#sched-editor .sched-save');
    if (save) save.textContent = 'Saved';
  });

  host.querySelector('.sched-run')?.addEventListener('click', async event => {
    if (paneDirty && !confirm('Run the saved version? Unsaved changes here are not used.')) return;
    const button = event.currentTarget;
    button.disabled = true;
    button.textContent = 'Starting…';
    const response = await fetch('/api/v1/schedules/' + encodeURIComponent(value.id) + '/run', {method: 'POST'})
      .catch(error => ({ok: false, json: async () => ({error: {message: error.message}})}));
    const body = await response.json().catch(() => ({}));
    button.disabled = false;
    button.textContent = 'Run now';
    // Nothing on the task changes when it runs, so there is nothing to reload.
    if (!response.ok) showError(body.error?.message || ('HTTP ' + response.status));
  });

  host.querySelector('.sched-delete')?.addEventListener('click', async () => {
    if (!confirm(`Delete schedule “${value.name}”? Sessions it already created are not affected.`)) return;
    const response = await fetch('/api/v1/schedules/' + encodeURIComponent(value.id), {method: 'DELETE'});
    if (!response.ok) {
      const body = await response.json().catch(() => ({}));
      showError(body.error?.message || ('HTTP ' + response.status));
      return;
    }
    paneDirty = false;
    selectedScheduleID = '';
    await loadSchedules();
  });
}

async function loadSchedules() {
  const response = await fetch('/api/v1/schedules');
  const data = response.ok ? await response.json().catch(() => ({})) : {};
  schedules = data.schedules || [];
  serverZone = data.timezone || '';
  if (selectedScheduleID && !schedules.some(task => task.id === selectedScheduleID)) selectedScheduleID = '';
  if (!selectedScheduleID && schedules.length) selectedScheduleID = schedules[0].id;
  renderScheduleList();
  renderScheduleForm(schedules.find(task => task.id === selectedScheduleID));
}

async function renderScheduledPane(host) {
  host.innerHTML = `
    <div class="cfg-pane">
      <div class="cfg-pane-list">
        <div class="cfg-pane-heading">
          <p class="cfg-intro">Scheduled tasks.</p>
          <button id="sched-new" type="button">+ new</button>
        </div>
        <div id="sched-list"></div>
      </div>
      <div id="sched-editor" class="cfg-pane-editor"></div>
    </div>`;
  document.getElementById('sched-new').addEventListener('click', () => {
    if (!confirmDiscard()) return;
    selectedScheduleID = '';
    renderScheduleList();
    renderScheduleForm(null);
    host.querySelector('.cfg-form input[name="name"]')?.focus();
  });
  try {
    await loadCatalogs();
    await loadAgentList();
    await loadSchedules();
  } catch (error) {
    document.getElementById('sched-editor').innerHTML = `<p class="err">${esc(error.message || error)}</p>`;
  }
}
