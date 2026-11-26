// usher SPA: entry point.
// Hash-based routing between session list, detail view, new session, and the router.

import { closeES, clearListInterval, setEditorUrl, setRouterDir } from './state.js';
import './render.js'; // side-effect: sets up marked, render-pill listeners
import { loadSidebar, updateSidebarActive } from './sidebar.js';
import { showList, loadList } from './list.js';
import { showDetail, showNewSession, showRouter } from './detail.js';
import { hideSettings, showSettings } from './settings.js';
import { hideTerminal, showTerminal } from './terminal.js';
import { pollInteractions } from './interaction.js';
import { initServiceWorker } from './push.js';

window.addEventListener('hashchange', route);

let contentHash = '';
let contentRendered = false;
let settingsOpenedOverContent = false;
let prevHash = '';
let terminalOpenedOverSession = false;

function route() {
  const hash = location.hash || '#/';
  const from = prevHash;
  prevHash = hash;
  // The terminal is a layer over its session, as Settings is over any view.
  const term = /^#\/s\/([^/]+)\/terminal$/.exec(hash);
  if (term) {
    const sessionHash = '#/s/' + term[1];
    hideSettings();
    terminalOpenedOverSession = from === sessionHash;
    if (!contentRendered || contentHash !== sessionHash) {
      showDetail(decodeURIComponent(term[1]));
      contentHash = sessionHash;
      contentRendered = true;
    }
    showTerminal(decodeURIComponent(term[1]), closeTerminal);
    updateSidebarActive();
    return;
  }
  if (hideTerminal() && hash === contentHash) {
    updateSidebarActive();
    return;
  }
  // Settings is a layer, not a view: the content underneath stays mounted so
  // closing restores the exact frame (scroll, live stream) the user left.
  if (hash === '#/settings' || hash.startsWith('#/settings/')) {
    hideTerminal();
    settingsOpenedOverContent = contentRendered;
    if (!contentRendered) {
      showList();
      contentHash = '#/';
      contentRendered = true;
    }
    // '#/settings' is the section list; wide layouts render the first section
    // beside it, narrow ones stop at the list.
    showSettings(hash.slice('#/settings/'.length), closeSettings);
    updateSidebarActive();
    return;
  }

  if (hideSettings() && hash === contentHash) {
    settingsOpenedOverContent = false;
    updateSidebarActive();
    return;
  }

  if (hash === '#/' || hash === '') {
    showList();
  } else if (hash === '#/new') {
    showNewSession();
  } else if (hash.startsWith('#/new/')) {
    // cwds are encoded whole, so they never contain a slash — an "agent/"
    // prefix is unambiguous.
    const rest = hash.slice('#/new/'.length);
    showNewSession(rest.startsWith('agent/')
      ? {agent: decodeURIComponent(rest.slice('agent/'.length))}
      : {cwd: decodeURIComponent(rest)});
  } else if (hash === '#/router' || hash.startsWith('#/router/')) {
    showRouter(hash === '#/router/new');
  } else if (hash.startsWith('#/s/')) {
    showDetail(decodeURIComponent(hash.slice(4)));
  }
  contentHash = hash;
  contentRendered = true;
  settingsOpenedOverContent = false;
  updateSidebarActive();
}

function closeTerminal() {
  if (terminalOpenedOverSession) {
    history.back();
  } else {
    location.replace(contentHash);
  }
}

function closeSettings() {
  if (settingsOpenedOverContent) {
    history.back();
  } else {
    location.replace(contentHash);
  }
}

setInterval(pollInteractions, 2000);
pollInteractions();

setInterval(loadSidebar, 5000);
loadSidebar();

route();

fetch('/internal/config')
  .then(r => (r.ok ? r.json() : null))
  .then(c => {
    if (!c) return;
    setEditorUrl(c.editor_url || '');
    const signOut = document.getElementById('sign-out');
    signOut.hidden = !c.logout_url;
    if (c.logout_url) signOut.href = c.logout_url;
    setRouterDir((c.router || {}).dir);
    loadSidebar();
  })
  .catch(() => {});

initServiceWorker();
