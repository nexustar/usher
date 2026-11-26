// usher SPA: sidebar rendering, kebab popover, toggle, settings menu.

import {
  esc, cwdExpanded, cwdArchivedVisible,
  isUnread, reconcileUnread,
  setLastSessions, getLastSessions, recencyKey,
  updateTabBadge,
  registerRenderSidebarSessions,
  refreshSubtitle, currentDetailId,
  editorUrl, pendingInteractionCount, routerDir, patchSession,
} from './state.js';
import { statusDot, backendMark } from './render.js';
import { icon } from './widgets.js';
import { loadList } from './list.js';
import { showSessionDetails } from './details.js';
import { dismissTerminal } from './terminal.js';

// Classic scrollbars take layout width (overlay ones take none); publish it so
// the sidebar can fold the bar into its right padding.
{
  const probe = document.createElement('div');
  probe.style.cssText = 'position:absolute;visibility:hidden;width:100px;height:100px;overflow:scroll';
  document.body.appendChild(probe);
  document.documentElement.style.setProperty('--scrollbar-w', `${probe.offsetWidth - probe.clientWidth}px`);
  probe.remove();
}

// --- sidebar-private state ---
// Last sidebar HTML written to the DOM. The sidebar re-polls every 5s; skipping
// the innerHTML rewrite when nothing changed keeps the live-dot CSS animation
// from restarting (jumping back to its bright peak) on every poll.
let lastSidebarHtml = '';
let lastPinnedHtml = '';
const subagentExpanded = new Set();
const archivedPageSize = 20;
let groupByDate = false;
try { groupByDate = localStorage.getItem('usher.sidebarGroup') === 'date'; } catch {/* private mode */}

function dateBucket(ms) {
  const midnight = new Date();
  midnight.setHours(0, 0, 0, 0);
  const days = Math.ceil((midnight.getTime() - ms) / 86400000);
  if (days <= 0) return 'Today';
  if (days === 1) return 'Yesterday';
  if (days <= 7) return 'Previous 7 days';
  if (days <= 30) return 'Previous 30 days';
  return 'Older';
}

// ---------- Sidebar ----------
//
// Polled every 5s independently of the active route. Renders Claude Code
// sessions grouped by cwd or by date, recent activity first. The Router entry is static
// markup in index.html; which session it opens is resolved when it is opened.

export async function loadSidebar() {
  try {
    // Always fetch include_archived=1 so the count and per-cwd disclosure
    // can show how many are archived even when collapsed. Payload size is
    // trivial at this scale.
    const res = await fetch('/api/v1/sessions?include_archived=1&include_subagents=1');
    const sessions = res.ok ? ((await res.json()).sessions || []) : [];
    // Cache the FULL list (incl. subagents): markViewing() re-renders the
    // sidebar from this cache on selection, and it must still see subagents
    // or expanded child rows would blink out until the next poll. Unread
    // bookkeeping stays root-only — subagents are read-only and never run.
    setLastSessions(sessions);
    reconcileUnread(sessions.filter(s => !s.subagent));
    renderSidebarSessions(sessions);
    updateSidebarActive();
    updateTabBadge();
  } catch {/* server may be down briefly */}
}

export function renderSidebarSessions(allSessions) {
  const wrap = document.getElementById('sidebar-sessions');
  const count = document.getElementById('sidebar-session-count');
  const roots = allSessions.filter(s => !s.subagent);
  const children = new Map();
  for (const s of allSessions) {
    if (!s.subagent || !s.parent_id) continue;
    if (!children.has(s.parent_id)) children.set(s.parent_id, []);
    children.get(s.parent_id).push(s);
  }
  // Keep the parent expanded while its subagent is the one on screen, so the
  // active child row stays visible across the 5s re-render.
  const active = allSessions.find(s => s.id === currentDetailId);
  if (active?.subagent && active.parent_id) subagentExpanded.add(active.parent_id);
  const visible = roots.filter(s => !s.archived);
  if (count) {
    count.textContent = visible.length === roots.length
      ? '(' + roots.length + ')'
      : '(' + visible.length + '/' + roots.length + ')';
  }
  if (!wrap) return;
  if (!allSessions.length) {
    wrap.innerHTML = '<div class="sidebar-empty">no sessions found</div>';
    lastSidebarHtml = '';
    return;
  }
  // Group ALL sessions by cwd (incl. archived) so each group's tail can
  // offer a "└[ N archived ]" disclosure without a separate count lookup.
  // By date, the router's own directory is still a group of its own.
  const inRouterDir = s => !!routerDir && s.cwd === routerDir;
  const groups = new Map();
  for (const s of roots) {
    const cwd = groupByDate && !inRouterDir(s)
      ? dateBucket(recencyKey(s))
      : s.cwd || '(unknown)';
    if (!groups.has(cwd)) groups.set(cwd, []);
    groups.get(cwd).push(s);
  }
  // Per design decision (a): cwds whose every session is archived simply
  // disappear from the sidebar. They can still be reached by URL; if a
  // user needs to recover one we may add a bottom "+ N from archived
  // cwds" affordance later, but not yet.
  const cwds = [...groups.keys()]
    .filter(cwd => groups.get(cwd).some(s => !s.archived));
  if (!cwds.length) {
    wrap.innerHTML = '<div class="sidebar-empty">no sessions found</div>';
    lastSidebarHtml = '';
    return;
  }
  const recencyOf = arr => Math.max(...arr.map(recencyKey));
  const byRecent = (a, b) => recencyKey(b) - recencyKey(a);
  // Sort cwd groups by their most-recent visible activity, not absolute
  // — stale cwds with one expanded archived row shouldn't jump to the top.
  // The router's own directory comes last, whatever its activity.
  cwds.sort((a, b) => {
    if ((a === routerDir) !== (b === routerDir)) return a === routerDir ? 1 : -1;
    const av = groups.get(a).filter(s => !s.archived);
    const bv = groups.get(b).filter(s => !s.archived);
    return recencyOf(bv) - recencyOf(av);
  });

  // A single row. Subagent rows (child=true) are read-only: indented link,
  // no kebab. A root row carries the kebab, which offers "Show subagents"
  // when the session has any — the only way to reveal its children.
  const renderRow = (s, child = false) => {
    const href = '#/s/' + encodeURIComponent(s.id);
    const interactions = pendingInteractionCount(s.id);
    const dot = interactions
      ? `<span class="running-dot permission" title="${interactions} interaction${interactions === 1 ? '' : 's'} pending"></span>`
      : isUnread(s)
        ? '<span class="running-dot unread" title="new response"></span>'
        : statusDot(s.status);
    const title = s.title || '(untitled)';
    const showCwd = groupByDate && !!s.cwd;
    const tip = showCwd ? title + '\n' + s.cwd : title;
    if (child) {
      return `<li class="sidebar-item subagent-row">
        <a href="${esc(href)}" data-route="s:${esc(s.id)}" title="${esc(title)}">${dot}${esc(title)}</a>
      </li>`;
    }
    const liClass = s.archived ? 'sidebar-item archived-row' : 'sidebar-item';
    const subs = children.get(s.id) || [];
    return `<li class="${liClass}">
      <a href="${esc(href)}" data-route="s:${esc(s.id)}" title="${esc(tip)}">${
        showCwd
          ? `<span class="row-title">${dot}${esc(title)}</span><span class="row-cwd">${esc(s.cwd.replace(/\/+$/, '').split('/').pop())}</span>`
          : dot + esc(title)}</a>
      <button class="kebab-btn" type="button"
        data-id="${esc(s.id)}" data-archived="${s.archived ? '1' : '0'}"
        data-pinned="${s.pinned ? '1' : '0'}"
        data-status="${esc(s.status || '')}"
        data-subagents="${subs.length}"
        aria-label="session actions" title="more">${icon('kebab')}</button>
    </li>`;
  };

  // A root row, plus its subagent rows when the user has toggled them on.
  const renderItem = s => {
    let html = renderRow(s);
    if (subagentExpanded.has(s.id)) {
      const subs = (children.get(s.id) || []).slice().sort(byRecent);
      html += subs.map(sub => renderRow(sub, true)).join('');
    }
    return html;
  };

  // Pinned sessions: fixed group above the scroll container.
  const pinnedEl = document.getElementById('sidebar-pinned');
  const pinnedItems = roots.filter(s => s.pinned && !s.archived).sort(byRecent);
  const pinnedHtml = pinnedItems.length
    ? `<div class="cwd-label"><span class="cwd-label-text pinned-label">Pinned</span></div>
       <ul class="sidebar-list">${pinnedItems.map(renderItem).join('')}</ul>` : '';
  if (pinnedEl && pinnedHtml !== lastPinnedHtml) {
    lastPinnedHtml = pinnedHtml;
    pinnedEl.innerHTML = pinnedHtml;
  }

  const html = cwds.map(cwd => {
    const all = groups.get(cwd);
    const visibleItems = all.filter(s => !s.archived && !s.pinned).sort(byRecent);
    const archivedItems = all.filter(s => s.archived).sort(byRecent);
    const expanded = cwdExpanded.has(cwd);
    const archivedLimit = cwdArchivedVisible.get(cwd) || archivedPageSize;
    const archivedRemaining = Math.max(0, archivedItems.length - archivedLimit);
    if (!visibleItems.length && !archivedItems.length) return '';
    let lis = visibleItems.map(renderItem).join('');
    if (expanded) lis += archivedItems.slice(0, archivedLimit).map(renderItem).join('');
    const toggleRow = archivedItems.length === 0
      ? ''
      : !expanded
        ? `<button class="cwd-toggle-archived" type="button" data-cwd="${esc(cwd)}"
            data-action="expand">└ [ ${archivedItems.length} archived ]</button>`
        : `<div class="cwd-archived-actions">
            ${archivedRemaining
              ? `<button class="cwd-toggle-archived more" type="button" data-cwd="${esc(cwd)}"
                   data-action="more">└ [ ${archivedRemaining} left ]</button>`
              : ''}
            <button class="cwd-toggle-archived" type="button" data-cwd="${esc(cwd)}"
              data-action="collapse">${archivedRemaining ? '' : '└ '}[ collapse ]</button>
          </div>`;
    const newHere = cwd === '(unknown)' || (groupByDate && cwd !== routerDir)
      ? ''
      : `<a class="sidebar-new cwd-new" href="${esc('#/new/' + encodeURIComponent(cwd))}"
           title="new session here" aria-label="new session here">${icon('plus')}</a>`;
    return `<div class="cwd-group">
      <div class="cwd-label">
        <span class="cwd-label-text" title="${esc(cwd)}">${esc(cwd)}</span>
        ${newHere}
      </div>
      <ul class="sidebar-list">${lis}</ul>
      ${toggleRow}
    </div>`;
  }).join('');
  // Only touch the DOM when the rendered markup actually changed, so a steady
  // session's status-dot animation keeps running smoothly across polls.
  if (html === lastSidebarHtml) return;
  lastSidebarHtml = html;
  wrap.innerHTML = html;
}

export function updateSidebarActive() {
  // The terminal layer sits over its session, which stays the active one.
  const hash = (location.hash || '#/').replace(/^(#\/s\/[^/]+)\/terminal$/, '$1');
  const inRouter = hash === '#/router' || hash.startsWith('#/router/') ||
    getLastSessions().some(s => s.router && hash === '#/s/' + encodeURIComponent(s.id));
  document.querySelectorAll('.sidebar-router').forEach(a => {
    a.classList.toggle('active', inRouter);
  });
  document.querySelectorAll('.sidebar-new-entry').forEach(a => {
    a.classList.toggle('active', hash === '#/new');
  });
  document.querySelectorAll('.settings-item[href^="#/settings"]').forEach(a => {
    // Stays lit while drilled into a section, not just on the list itself.
    a.classList.toggle('active', hash.startsWith(a.getAttribute('href')));
  });
  let sessionKey = '';
  if (hash.startsWith('#/s/')) {
    sessionKey = 's:' + decodeURIComponent(hash.slice(4));
  }
  document.querySelectorAll('#sidebar a[data-route]').forEach(a => {
    a.classList.toggle('active', a.dataset.route === sessionKey);
  });
}

// Register renderSidebarSessions with state.js so markViewing can call it
// without a circular import.
registerRenderSidebarSessions(renderSidebarSessions);

// Sidebar toggle. On mobile (<720px) the sidebar is a fixed slide-in drawer
// toggled by the hamburger button. On desktop, a collapse button hides the
// sidebar entirely; the hamburger then re-appears to restore it.
const mobileToggle = document.getElementById('mobile-toggle');
const sidebarEl = document.getElementById('sidebar');
const sidebarCollapse = document.getElementById('sidebar-collapse');
if (mobileToggle && sidebarEl) {
  mobileToggle.addEventListener('click', () => {
    if (document.body.classList.contains('sidebar-collapsed')) {
      document.body.classList.remove('sidebar-collapsed');
    } else {
      sidebarEl.classList.toggle('open');
    }
  });
  window.addEventListener('hashchange', () => sidebarEl.classList.remove('open'));
}
if (sidebarCollapse) {
  sidebarCollapse.addEventListener('click', () => {
    if (sidebarEl && sidebarEl.classList.contains('open')) {
      sidebarEl.classList.remove('open');
    } else {
      document.body.classList.add('sidebar-collapsed');
    }
  });
}
const sidebarBackdrop = document.getElementById('sidebar-backdrop');
if (sidebarBackdrop && sidebarEl) {
  sidebarBackdrop.addEventListener('click', () => sidebarEl.classList.remove('open'));
}

// Kebab popover. A single floating element lives at document level and
// is repositioned on each open; closing on outside click, Esc, scroll,
// or resize keeps it tied to the source button without an observer.
const kebabPopover = document.getElementById('kebab-popover');
let kebabOpenFor = null; // session id currently anchored

let kebabOpenBtn = null; // the button element currently anchoring the popover

function closeKebabPopover() {
  if (!kebabPopover) return;
  kebabPopover.hidden = true;
  kebabPopover.innerHTML = '';
  if (kebabOpenBtn) {
    kebabOpenBtn.classList.remove('open');
    kebabOpenBtn.closest('.sidebar-item')?.classList.remove('kebab-active');
  }
  kebabOpenBtn = null;
  kebabOpenFor = null;
}

function openKebabPopover(btn) {
  if (!kebabPopover) return;
  // Switching kebab-to-kebab skips closeKebabPopover, so clear the old row here.
  closeKebabPopover();
  const id = btn.dataset.id;
  const archived = btn.dataset.archived === '1';
  const action = archived ? 'unarchive' : 'archive';
  const label = archived ? 'Unarchive' : 'Archive';
  const pinned = btn.dataset.pinned === '1';
  const pinAction = pinned ? 'unpin' : 'pin';
  const pinLabel = pinned ? 'Unpin' : 'Pin';
  // Offer the lifecycle action that matches the current worker state.
  const status = btn.dataset.status;
  const lifecycleItem = (status === 'live' || status === 'running' || status === 'awaiting_permission')
    ? `<button type="button" class="kebab-item" data-action="pause" data-id="${esc(id)}">Pause</button>`
    : `<button type="button" class="kebab-item" data-action="resume" data-id="${esc(id)}">Resume</button>`;
  // Editor deep link — only when --editor-url is configured AND the button
  // carries a cwd (the title menu does; sidebar rows don't need it). A real
  // <a> so target="usher-editor" reuses one named tab across clicks — which
  // is also why there's no rel="noopener": it would sever the browsing
  // context group and name lookup with it, opening a fresh tab every click.
  // {cwd} is substituted verbatim: templates place it in a path
  // (vscode://file{cwd}) or query — encoding is the template author's call.
  const cwd = btn.dataset.cwd;
  const editorItem = (editorUrl && cwd)
    ? `<a class="kebab-item" data-action="editor" target="usher-editor"
         href="${esc(editorUrl.split('{cwd}').join(cwd))}">Open in editor</a>`
    : '';
  // Only the title menu offers the terminal; while it is up the item hides it.
  const terminalHash = '#/s/' + encodeURIComponent(id) + '/terminal';
  const terminalItem = !btn.dataset.terminal ? ''
    : location.hash === terminalHash
      ? `<button type="button" class="kebab-item" data-action="hide-terminal" data-id="${esc(id)}">Hide terminal</button>`
      : `<a class="kebab-item" data-action="terminal" href="${esc(terminalHash)}">Open terminal</a>`;
  // Subagents are hidden by default; the kebab is the per-session opt-in to
  // reveal (or re-hide) this session's read-only child transcripts.
  const subCount = parseInt(btn.dataset.subagents || '0', 10);
  const subItem = subCount > 0
    ? `<button type="button" class="kebab-item" data-action="subagents" data-id="${esc(id)}">${
        subagentExpanded.has(id) ? 'Hide' : 'Show'} subagents</button>`
    : '';
  // Let standalone PWAs reload from the detail menu.
  const reloadItem = btn.classList.contains('subtitle-menu')
    ? `<button type="button" class="kebab-item" data-action="reload" data-id="${esc(id)}">Reload</button>`
    : '';
  kebabPopover.innerHTML =
    reloadItem +
    editorItem +
    terminalItem +
    subItem +
    `<button type="button" class="kebab-item" data-action="details" data-id="${esc(id)}">Details</button>` +
    `<button type="button" class="kebab-item" data-action="rename" data-id="${esc(id)}">Rename</button>` +
    `<button type="button" class="kebab-item" data-action="${pinAction}" data-id="${esc(id)}">${pinLabel}</button>` +
    `<button type="button" class="kebab-item" data-action="${action}" data-id="${esc(id)}">${label}</button>` +
    lifecycleItem +
    `<button type="button" class="kebab-item kebab-danger" data-action="delete" data-id="${esc(id)}">Delete</button>`;
  kebabPopover.hidden = false;
  // Position below the button — right-aligned for the edge-hugging kebabs,
  // left-aligned for the title menu (its anchor sits at the header's left).
  // Clamp to viewport edges so the menu stays fully visible on narrow screens.
  const r = btn.getBoundingClientRect();
  const popW = kebabPopover.offsetWidth;
  const popH = kebabPopover.offsetHeight;
  let left = btn.classList.contains('subtitle-menu') ? r.left : r.right - popW;
  if (left + popW > window.innerWidth - 4) left = window.innerWidth - popW - 4;
  let top = r.bottom + 4;
  if (left < 4) left = 4;
  if (top + popH > window.innerHeight - 4) {
    top = r.top - popH - 4;
  }
  kebabPopover.style.left = left + 'px';
  kebabPopover.style.top = top + 'px';
  kebabOpenFor = id;
  // .open keeps the kebab visible after the cursor leaves its row — the
  // user is now interacting with the popover, not the row.
  btn.classList.add('open');
  // Highlight the owning row — on touch the kebab itself stays invisible.
  btn.closest('.sidebar-item')?.classList.add('kebab-active');
  kebabOpenBtn = btn;
}

document.addEventListener('click', (e) => {
  const cwdToggle = e.target.closest('.cwd-toggle-archived');
  if (cwdToggle) {
    e.preventDefault();
    const cwd = cwdToggle.dataset.cwd;
    const action = cwdToggle.dataset.action;
    if (action === 'expand') {
      cwdExpanded.add(cwd);
      cwdArchivedVisible.set(cwd, archivedPageSize);
    } else if (action === 'more') {
      const current = cwdArchivedVisible.get(cwd) || archivedPageSize;
      cwdArchivedVisible.set(cwd, current + archivedPageSize);
    } else if (action === 'collapse') {
      cwdExpanded.delete(cwd);
      cwdArchivedVisible.delete(cwd);
    }
    loadSidebar();
    return;
  }
  // .subtitle-menu (the detail header's title-as-menu button) shares the
  // popover and every action handler with the sidebar/list kebabs.
  const kebab = e.target.closest('.kebab-btn, .subtitle-menu');
  if (kebab) {
    e.preventDefault();
    e.stopPropagation();
    if (kebabOpenFor === kebab.dataset.id) {
      closeKebabPopover();
    } else {
      openKebabPopover(kebab);
    }
    return;
  }
  const item = e.target.closest('.kebab-item');
  if (item) {
    if (item.dataset.action === 'editor' || item.dataset.action === 'terminal') {
      // Let the <a> navigate natively (named-tab target, or the hash); just tidy up.
      closeKebabPopover();
      return;
    }
    e.preventDefault();
    e.stopPropagation();
    handleKebabAction(item.dataset.action, item.dataset.id);
    return;
  }
  if (kebabOpenFor && !e.target.closest('#kebab-popover')) {
    closeKebabPopover();
  }
});
document.addEventListener('keydown', (e) => {
  if (e.key === 'Escape' && kebabOpenFor) closeKebabPopover();
});
window.addEventListener('resize', closeKebabPopover);
// Listen on the sidebar's scroll container so a long sidebar scroll
// doesn't leave the popover floating mid-air.
if (sidebarEl) sidebarEl.addEventListener('scroll', closeKebabPopover, { passive: true });

// ---------- Mobile long-press → actions menu ----------
//
// Touch never reveals the hover-gated kebab (see style.css), so a long-press
// on the row stands in for it: hold ~480ms to open the same popover, anchored
// to the row's invisible kebab button.
const LONG_PRESS_MS = 480;
const MOVE_CANCEL_PX = 10;
let lpTimer = null;
let lpKebab = null;
let lpStartX = 0, lpStartY = 0;
let recentTouch = false;   // distinguishes touch long-press from desktop right-click
let suppressNextClick = false; // swallow the click the finger-lift synthesises

function cancelLongPress() {
  if (lpTimer) { clearTimeout(lpTimer); lpTimer = null; }
  lpKebab = null;
}

if (sidebarEl) {
  sidebarEl.addEventListener('touchstart', (e) => {
    if (e.touches.length !== 1) return;
    const li = e.target.closest('.sidebar-item');
    const kebab = li && li.querySelector('.kebab-btn');
    if (!kebab) return;
    recentTouch = true;
    lpKebab = kebab;
    lpStartX = e.touches[0].clientX;
    lpStartY = e.touches[0].clientY;
    lpTimer = setTimeout(() => {
      lpTimer = null;
      if (!lpKebab) return;
      suppressNextClick = true;
      openKebabPopover(lpKebab);
      lpKebab = null;
      if (navigator.vibrate) navigator.vibrate(10);
    }, LONG_PRESS_MS);
  }, { passive: true });

  // A scroll/drag past the threshold means the user is panning, not pressing.
  sidebarEl.addEventListener('touchmove', (e) => {
    if (!lpTimer) return;
    const t = e.touches[0];
    if (Math.abs(t.clientX - lpStartX) > MOVE_CANCEL_PX ||
        Math.abs(t.clientY - lpStartY) > MOVE_CANCEL_PX) {
      cancelLongPress();
    }
  }, { passive: true });

  sidebarEl.addEventListener('touchend', () => {
    cancelLongPress();
    setTimeout(() => { recentTouch = false; }, 800);
  }, { passive: true });
  sidebarEl.addEventListener('touchcancel', () => {
    cancelLongPress();
    setTimeout(() => { recentTouch = false; }, 800);
  }, { passive: true });

  // Kill the native menu (Android long-press, desktop right-click). Desktop has
  // no touch path so right-click also opens the popover; Android's timer already did.
  sidebarEl.addEventListener('contextmenu', (e) => {
    const li = e.target.closest('.sidebar-item');
    if (!li) return;
    e.preventDefault();
    const kebab = li.querySelector('.kebab-btn');
    // Read-only subagent rows intentionally have no actions. Suppress the
    // browser's native link/text menu without substituting an empty popover.
    if (!kebab) return;
    if (recentTouch) return;
    openKebabPopover(kebab);
  });
}

// Lifting the finger after a long-press synthesises a click on the <a>; swallow
// that one click (capture phase, before it navigates) so the row doesn't open too.
document.addEventListener('click', (e) => {
  if (!suppressNextClick) return;
  suppressNextClick = false;
  if (e.target.closest('.sidebar-item')) {
    e.preventDefault();
    e.stopPropagation();
  }
}, true);

const groupToggle = document.getElementById('sidebar-group-toggle');
if (groupToggle) {
  const label = () => {
    const text = groupByDate ? 'group by folder' : 'group by date';
    groupToggle.title = text;
    groupToggle.setAttribute('aria-label', text);
  };
  label();
  groupToggle.addEventListener('click', () => {
    groupByDate = !groupByDate;
    try { localStorage.setItem('usher.sidebarGroup', groupByDate ? 'date' : 'cwd'); } catch {/* private mode */}
    label();
    // Archived disclosures are keyed by group.
    cwdExpanded.clear();
    cwdArchivedVisible.clear();
    renderSidebarSessions(getLastSessions());
    updateSidebarActive();
  });
}

const settingsBtn = document.getElementById('settings-btn');
const settingsMenu = document.getElementById('settings-menu');
if (settingsBtn && settingsMenu) {
  settingsBtn.addEventListener('click', () => {
    settingsMenu.hidden = !settingsMenu.hidden;
  });
  settingsMenu.addEventListener('click', (e) => {
    if (e.target.closest('a')) settingsMenu.hidden = true;
  });
  document.addEventListener('click', (e) => {
    if (!settingsMenu.hidden && !e.target.closest('.sidebar-footer')) {
      settingsMenu.hidden = true;
    }
  });
  document.addEventListener('keydown', (e) => {
    if (e.key === 'Escape' && !settingsMenu.hidden) settingsMenu.hidden = true;
  });
}

async function handleKebabAction(action, id) {
  closeKebabPopover();
  if (action === 'reload') {
    location.reload();
    return;
  }
  if (action === 'subagents') {
    if (subagentExpanded.has(id)) subagentExpanded.delete(id);
    else subagentExpanded.add(id);
    loadSidebar();
    return;
  }
  if (action === 'hide-terminal') {
    dismissTerminal();
    return;
  }
  if (action === 'details') {
    showSessionDetails(id);
    return;
  }
  if (action === 'rename') {
    renameSession(id);
    return;
  }
  if (action === 'delete') {
    deleteSession(id);
    return;
  }
  if (action === 'pause') {
    pauseSession(id);
    return;
  }
  if (action === 'resume') {
    resumeSession(id);
    return;
  }
  if (action === 'pin' || action === 'unpin') {
    try {
      const res = await patchSession(id, { pinned: action === 'pin' });
      if (!res.ok) throw new Error('HTTP ' + res.status);
      loadSidebar();
      loadList();
      if (id === currentDetailId) refreshSubtitle(id); // re-sync the header kebab datasets
    } catch (e) {
      console.warn('pin/unpin failed', e);
    }
    return;
  }
  try {
    const res = await patchSession(id, { archived: action === 'archive' });
    if (!res.ok) throw new Error('HTTP ' + res.status);
    loadSidebar();
    loadList(); // no-op unless the list view is open
    if (id === currentDetailId) refreshSubtitle(id); // re-sync the header kebab datasets
  } catch (e) {
    console.warn('archive/unarchive failed', e);
  }
}

// deleteSession permanently removes a session (and its transcript) after a
// confirm — irreversible, unlike archive. If the deleted session is the one on
// screen, route home so the detail view doesn't sit on a now-404 id.
async function deleteSession(id) {
  if (!confirm('Delete this session permanently? Its conversation transcript will be removed and cannot be recovered.')) {
    return;
  }
  try {
    const res = await fetch('/api/v1/sessions/' + encodeURIComponent(id), { method: 'DELETE' });
    if (!res.ok) throw new Error('HTTP ' + res.status);
    if (location.hash === '#/s/' + encodeURIComponent(id)) {
      location.hash = '#/';
    }
    loadSidebar();
    loadList(); // no-op unless the list view is open
  } catch (e) {
    console.warn('delete failed', e);
    alert('Failed to delete session.');
  }
}

// pauseSession tears down the session's live backend worker without deleting
// anything — the conversation stays on disk and resumes on the next send.
// Non-destructive, so no confirm. The session simply drops back to "idle".
async function pauseSession(id) {
  try {
    const res = await fetch('/api/v1/sessions/' + encodeURIComponent(id) + '/pause', { method: 'POST' });
    if (!res.ok) throw new Error('HTTP ' + res.status);
    loadSidebar();
    loadList(); // no-op unless the list view is open
    if (id === currentDetailId) refreshSubtitle(id); // re-sync the header kebab datasets
  } catch (e) {
    console.warn('pause failed', e);
    alert('Failed to pause session.');
  }
}

// resumeSession brings the backend worker online without sending a message.
async function resumeSession(id) {
  try {
    const res = await fetch('/api/v1/sessions/' + encodeURIComponent(id) + '/resume', { method: 'POST' });
    if (!res.ok) throw new Error('HTTP ' + res.status);
    loadSidebar();
    loadList();
    if (id === currentDetailId) refreshSubtitle(id);
  } catch (e) {
    console.warn('resume failed', e);
    alert('Failed to resume session.');
  }
}

async function renameSession(id) {
  const title = prompt('Rename session:');
  if (title === null) return;
  if (!title.trim()) {
    alert('Session title cannot be empty.');
    return;
  }
  try {
    const res = await patchSession(id, { title });
    if (!res.ok) {
      const body = await res.json().catch(() => ({}));
      throw new Error(body.error?.message || 'HTTP ' + res.status);
    }
    loadSidebar();
    loadList();
    if (id === currentDetailId) refreshSubtitle(id);
  } catch (e) {
    console.warn('rename failed', e);
    alert('Failed to rename session: ' + String(e.message || e));
  }
}
