// Package router glues discovery, sender, broker, and hook together. It is
// the central coordinator the web layer, the control socket and the IM hubs
// all go through.
package router

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	backendpkg "github.com/nexustar/usher/pkg/backend"
	"github.com/nexustar/usher/pkg/broker"
	"github.com/nexustar/usher/pkg/core"
	"github.com/nexustar/usher/pkg/discovery"
	"github.com/nexustar/usher/pkg/interaction"
	"github.com/nexustar/usher/pkg/sender"
	"github.com/nexustar/usher/pkg/sessionmeta"
	"github.com/nexustar/usher/pkg/settings"
	"github.com/nexustar/usher/pkg/terminal"
	"github.com/nexustar/usher/pkg/textutil"
)

var (
	ErrSessionNotFound    = core.ErrSessionNotFound
	ErrReadOnlySession    = core.ErrReadOnlySession
	ErrSendQueueFull      = core.ErrSendQueueFull
	ErrInvalidTitle       = core.ErrInvalidTitle
	ErrBackendUnavailable = errors.New("backend capability unavailable")
	ErrQueuedSendNotFound = core.ErrQueuedSendNotFound
)

type Router struct {
	discovery *discovery.Discovery
	// backends explicitly compose each agent's runtime and optional capabilities.
	// A send is routed by the session's Backend tag (existing
	// sessions) or the chosen model (new sessions). defaultBackend is the
	// fallback when a backend is unknown/empty.
	backends       map[string]backendpkg.Backend
	defaultBackend string
	broker         *broker.Broker
	interactions   *interaction.Manager
	meta           *sessionmeta.Store
	settings       *settings.Store
	routerDir      string
	terminal       *terminal.Manager
	composerMu     sync.Mutex
	composerCache  map[composerCacheKey][]backendpkg.ComposerItem

	sendMu     sync.Mutex
	activeSend map[string]*sendToken    // sessionID -> in-flight turn's cancel handle
	sendQueue  map[string][]pendingSend // sessionID -> sends waiting for the turn to end
	queueSeq   uint64                   // last pendingSend id
	creating   map[string]core.Session  // sessions usher is spawning, not yet on disk
	relayIn    map[string][]relayNote   // router sessionID -> replies to fold into its next prompt
	// switches are model/effort switches shown over what the transcript says
	// until a turn begun after them ends: no backend records a switch before
	// its next turn.
	switches map[string]runtimeSwitch

	errMu      sync.Mutex
	turnErrors map[string]turnError // sessionID -> latest turn error

	limitMu     sync.Mutex
	limits      map[string]*usageLimit // sessionID -> usage limit that refused its last turn
	limitJitter func() time.Duration   // test seam
	limitClock  func() time.Time       // test seam

	askMu sync.Mutex
	asks  map[string]map[*askToken]struct{} // sessionID -> open in-place questions (questions.go)

	// previewMu also serializes publishing the events that change a preview,
	// so a subscriber's seed and its live events neither overlap nor gap.
	previewMu sync.Mutex
	previews  map[string]*streamPreview // sessionID -> streamed text not yet in the jsonl

	// Foreign-turn watcher state (see foreignwatch.go): per-session log-size
	// baseline (guarded by sendMu) and the completion handler.
	foreignBase   map[string]int64
	onForeignTurn ForeignTurnHandler

	// runTurn overrides the turn executor ((*Router).runSend) in tests, so
	// queue mechanics are testable without a live tmux sender. nil in
	// production.
	runTurn func(ctx context.Context, sessionID, prompt, cwd string, tok *sendToken)
}

// startTurn launches one turn's executor goroutine (the seam runTurn tests
// override).
func (r *Router) startTurn(ctx context.Context, sessionID, prompt, cwd string, tok *sendToken) {
	run := r.runTurn
	if run == nil {
		run = r.runSend
	}
	r.clearTurnError(sessionID)
	go run(ctx, sessionID, prompt, cwd, tok)
}

// sendToken pairs a cancel function with a unique pointer identity so that a
// finishing goroutine only deletes its own entry — never the entry of a
// later send that replaced it.
type sendToken struct {
	cancel  context.CancelFunc
	started time.Time
}

type runtimeSwitch struct {
	model, effort string
	at            time.Time
}

// pendingSend is one send waiting in a session's FIFO queue behind an
// in-flight turn. pre (optional) runs just before the turn starts — after
// every event of the previous turn has been published — so a relay collector
// can subscribe with correct turn attribution. abort (optional) runs instead
// if the queued send is dropped (session deleted, turn cancelled, retracted).
type pendingSend struct {
	id   string
	text string
	// typed is text the user wrote: relay notes go in front of it when it is
	// sent, and a cancel hands it back.
	typed bool
	pre   func()
	abort func(err error)
}

// maxQueuedSends bounds one session's send queue — a backstop against a
// looping agent, far above anything a human produces.
const maxQueuedSends = 32

// New builds a Router over explicitly assembled backends (at least one).
func New(d *discovery.Discovery, backends map[string]backendpkg.Backend, defaultBackend string, b *broker.Broker, h *interaction.Manager, meta *sessionmeta.Store, term *terminal.Manager) *Router {
	r := &Router{
		discovery:      d,
		backends:       backends,
		defaultBackend: defaultBackend,
		broker:         b,
		interactions:   h,
		meta:           meta,
		terminal:       term,
		activeSend:     map[string]*sendToken{},
		sendQueue:      map[string][]pendingSend{},
		creating:       map[string]core.Session{},
		switches:       map[string]runtimeSwitch{},
		composerCache:  map[composerCacheKey][]backendpkg.ComposerItem{},
	}
	for _, backend := range backends {
		if w, ok := backend.Runtime.(backendpkg.TurnWatcher); ok {
			w.SetTurnHook(r.backendTurn)
		}
	}
	if meta != nil {
		for _, backend := range backends {
			if setter, ok := backend.Runtime.(backendpkg.SystemPrompter); ok {
				setter.SetSystemPromptLookup(meta.AppendSystemPrompt)
			}
			if setter, ok := backend.Runtime.(backendpkg.ExtraArgser); ok {
				setter.SetExtraArgsLookup(meta.ExtraArgs)
			}
		}
	}
	return r
}

// SetSettings attaches the instance settings and hands the routing tools back
// to the stored router; routerDir is the cwd router sessions run in.
func (r *Router) SetSettings(s *settings.Store, routerDir string) {
	r.settings = s
	if abs, err := filepath.Abs(routerDir); err == nil {
		routerDir = abs
	}
	r.routerDir = routerDir
	r.designateRouter(s.Router().SessionID)
}

// retireRouter makes a replaced router an ordinary session: its prompt, tool
// restrictions and blanket approval go, and its process stops.
func (r *Router) retireRouter(id string) {
	if r.meta != nil {
		r.meta.SetAppendSystemPrompt(id, "")
		r.meta.SetExtraArgs(id, nil)
	}
	if r.interactions != nil {
		r.interactions.SetApproval(id, "")
	}
	r.stopLive(id)
}

// designateRouter tells every runtime which session keeps the routing tools.
func (r *Router) designateRouter(id string) {
	for _, backend := range r.backends {
		if setter, ok := backend.Runtime.(backendpkg.RouterDesignator); ok {
			setter.SetRouterSession(id)
		}
	}
}

type composerCacheKey struct {
	backend string
	cwd     string
}

// builtinOrder is the order the built-in backends were added in; others
// follow alphabetically.
var builtinOrder = map[string]int{"claude": 1, "codex": 2, "pi": 3, "agy": 4}

// Backends returns the enabled backend names: built-ins in the order they
// were added, then the rest sorted. The web layer lists backends this way.
func (r *Router) Backends() []string {
	out := make([]string, 0, len(r.backends))
	for b := range r.backends {
		out = append(out, b)
	}
	sort.Slice(out, func(i, j int) bool {
		ri, rj := builtinOrder[out[i]], builtinOrder[out[j]]
		if ri == 0 {
			ri = len(builtinOrder) + 1
		}
		if rj == 0 {
			rj = len(builtinOrder) + 1
		}
		if ri != rj {
			return ri < rj
		}
		return out[i] < out[j]
	})
	return out
}

// Writable reports whether usher can run the backend's CLI.
func (r *Router) Writable(backendName string) bool {
	if backendName == "" {
		backendName = r.defaultBackend
	}
	b, ok := r.backends[backendName]
	return ok && b.Installed()
}

func (r *Router) checkWritable(backendName string) error {
	if r.Writable(backendName) {
		return nil
	}
	return fmt.Errorf("%w: %s", core.ErrCLINotFound, backendName)
}

// ComposerItems returns an authoritative cwd-aware catalog. A cold backend
// falls back to the last catalog observed for the same backend and cwd.
func (r *Router) ComposerItems(ctx context.Context, id, cwd string) (backendpkg.ComposerCatalog, error) {
	key := composerCacheKey{backend: r.backendOf(id), cwd: cwd}
	provider, ok := r.senderFor(id).(backendpkg.ComposerProvider)
	if !ok {
		cached, _ := r.cachedComposerItems(key)
		return cached, nil
	}
	catalog, err := provider.ComposerItems(ctx, id, cwd)
	if err != nil {
		cached, ok := r.cachedComposerItems(key)
		if ok {
			return cached, nil
		}
		return backendpkg.ComposerCatalog{}, err
	}
	if !catalog.Available {
		cached, _ := r.cachedComposerItems(key)
		return cached, nil
	}

	items := append([]backendpkg.ComposerItem(nil), catalog.Items...)
	sort.SliceStable(items, func(i, j int) bool {
		if a, b := composerKindRank(items[i].Kind), composerKindRank(items[j].Kind); a != b {
			return a < b
		}
		ai, aj := strings.ToLower(items[i].Name), strings.ToLower(items[j].Name)
		if ai != aj {
			return ai < aj
		}
		return items[i].Name < items[j].Name
	})
	r.composerMu.Lock()
	r.composerCache[key] = items
	r.composerMu.Unlock()
	catalog.Items = append([]backendpkg.ComposerItem(nil), items...)
	return catalog, nil
}

func (r *Router) Extensions(ctx context.Context, id, cwd string) (backendpkg.Extensions, error) {
	provider, ok := r.senderFor(id).(backendpkg.ExtensionProvider)
	if !ok {
		return backendpkg.Extensions{}, nil
	}
	ext, err := provider.Extensions(ctx, id, cwd)
	if err != nil {
		return backendpkg.Extensions{}, err
	}
	ext.Supported = true
	return ext, nil
}

func (r *Router) mcpAuthenticator(id string) (backendpkg.MCPAuthenticator, error) {
	if a, ok := r.senderFor(id).(backendpkg.MCPAuthenticator); ok {
		return a, nil
	}
	return nil, fmt.Errorf("%w: this backend cannot sign MCP servers in", ErrBackendUnavailable)
}

// StartMCPLogin returns the sign-in page for one of a live session's MCP servers.
func (r *Router) StartMCPLogin(ctx context.Context, id, server string) (string, error) {
	a, err := r.mcpAuthenticator(id)
	if err != nil {
		return "", err
	}
	return a.StartMCPLogin(ctx, id, server)
}

// FinishMCPLogin completes it with the address the browser landed on.
func (r *Router) FinishMCPLogin(ctx context.Context, id, server, callbackURL string) error {
	a, err := r.mcpAuthenticator(id)
	if err != nil {
		return err
	}
	return a.FinishMCPLogin(ctx, id, server, callbackURL)
}

// ReconnectMCP redials one of a live session's MCP servers.
func (r *Router) ReconnectMCP(ctx context.Context, id, server string) error {
	a, err := r.mcpAuthenticator(id)
	if err != nil {
		return err
	}
	return a.ReconnectMCP(ctx, id, server)
}

func composerKindRank(kind string) int {
	switch kind {
	case "command":
		return 0
	case "extension":
		return 1
	case "prompt":
		return 2
	case "skill":
		return 3
	default:
		return 4
	}
}

func (r *Router) cachedComposerItems(key composerCacheKey) (backendpkg.ComposerCatalog, bool) {
	r.composerMu.Lock()
	items, ok := r.composerCache[key]
	items = append([]backendpkg.ComposerItem(nil), items...)
	r.composerMu.Unlock()
	return backendpkg.ComposerCatalog{Items: items, Available: ok}, ok
}

// Models returns the selectable model catalog owned by backendName.
func (r *Router) Models(ctx context.Context, backendName string) ([]backendpkg.Model, error) {
	b, ok := r.backends[backendName]
	if !ok {
		return nil, fmt.Errorf("backend %q is not enabled", backendName)
	}
	if b.Models == nil {
		return nil, fmt.Errorf("%w: backend %q has no model catalog", ErrBackendUnavailable, backendName)
	}
	return b.Models.Models(ctx)
}

// ValidateModel applies a fail-closed model policy. Empty/default selects the
// CLI's own default; every explicit model must appear in the backend catalog.
func (r *Router) ValidateModel(ctx context.Context, backendName, model string) error {
	if model == "" || model == "default" {
		if _, ok := r.backends[backendName]; !ok {
			return fmt.Errorf("backend %q is not enabled", backendName)
		}
		return nil
	}
	b, ok := r.backends[backendName]
	if !ok {
		return fmt.Errorf("backend %q is not enabled", backendName)
	}
	if b.Models == nil {
		return fmt.Errorf("%w: backend %q has no model catalog", ErrBackendUnavailable, backendName)
	}
	if err := b.Models.ValidateModel(ctx, model); err != nil {
		return fmt.Errorf("invalid model %q for backend %q: %w", model, backendName, err)
	}
	return nil
}

func (r *Router) DefaultEffort(ctx context.Context, backendName, model string) string {
	b, ok := r.backends[backendName]
	if !ok || b.Models == nil {
		return ""
	}
	effort, err := b.Models.DefaultEffort(ctx, model)
	if err != nil {
		return ""
	}
	return effort
}

// SetRuntime switches a session's model and effort from its next model
// request; an empty value keeps the current one.
func (r *Router) SetRuntime(ctx context.Context, id, model, effort string) error {
	sess, ok := r.GetSession(id)
	if !ok {
		return ErrSessionNotFound
	}
	if sess.IsSubagent {
		return ErrReadOnlySession
	}
	if err := r.checkWritable(sess.Backend); err != nil {
		return err
	}
	if model == "" && effort == "" {
		return nil
	}
	b, ok := r.backends[sess.Backend]
	setter, can := b.Runtime.(backendpkg.RuntimeSetter)
	if !ok || !can {
		return fmt.Errorf("%w: backend %q cannot switch model or effort", ErrBackendUnavailable, sess.Backend)
	}
	if model != "" {
		if model == "default" {
			return errors.New("switch to a named model, not default")
		}
		if err := r.ValidateModel(ctx, sess.Backend, model); err != nil {
			return err
		}
	}
	if effort != "" && effort != "default" {
		target := model
		if target == "" {
			target = sess.Runtime.Model
		}
		if levels := r.effortLevels(ctx, sess.Backend, target); levels != nil && !slices.Contains(levels, effort) {
			return fmt.Errorf("model %s supports effort %s, not %q", target, strings.Join(levels, "/"), effort)
		}
	}
	if err := setter.SetRuntime(ctx, id, sess.Cwd, model, effort); err != nil {
		return err
	}
	slog.Info("runtime switched", "session", id, "model", model, "effort", effort)
	r.sendMu.Lock()
	sw := r.switches[id]
	if model != "" {
		sw.model = model
	}
	if effort != "" {
		sw.effort = effort
	}
	sw.at = time.Now()
	r.switches[id] = sw
	r.sendMu.Unlock()
	if sess, ok := r.GetSession(id); ok {
		raw, _ := json.Marshal(sess.Runtime)
		r.broker.Publish(broker.Event{SessionID: id, Type: backendpkg.EventRuntime, Raw: raw})
	}
	return nil
}

// applySwitchLocked shows a pending switch on s. With sendMu.
func (r *Router) applySwitchLocked(s *core.Session) {
	sw, ok := r.switches[s.ID]
	if !ok {
		return
	}
	if sw.model != "" {
		s.Runtime.Model = sw.model
	}
	if sw.effort != "" {
		s.Runtime.Effort = sw.effort
	}
}

// effortLevels is what the catalog lists for model, nil when it lists none
// and the backend is left to judge. A pi session reports its model without
// the provider prefix.
func (r *Router) effortLevels(ctx context.Context, backendName, model string) []string {
	models, err := r.Models(ctx, backendName)
	if err != nil || model == "" {
		return nil
	}
	for _, m := range models {
		if m.ID == model || strings.HasSuffix(m.ID, "/"+model) {
			if len(m.ThinkingLevels) == 0 {
				return nil
			}
			return m.ThinkingLevels
		}
	}
	return nil
}

// senderForBackend returns the Sender for a backend, falling back to the
// default when the backend is empty or unregistered.
func (r *Router) senderForBackend(backend string) backendpkg.Runtime {
	if b, ok := r.backends[backend]; ok {
		return b.Runtime
	}
	return r.backends[r.defaultBackend].Runtime
}

// senderFor returns the Sender owning an existing session, by its Backend tag.
func (r *Router) senderFor(id string) backendpkg.Runtime {
	if s, ok := r.discovery.Get(id); ok {
		return r.senderForBackend(s.Backend)
	}
	return r.backends[r.defaultBackend].Runtime
}

// anyHas reports whether any backend's sender holds a live process for id —
// used for hook ownership, where the session's backend may not be resolved yet.
func (r *Router) anyHas(id string) bool {
	for _, b := range r.backends {
		s := b.Runtime
		if s.Has(id) {
			return true
		}
	}
	return false
}

// liveSet maps every live session, across backends, to its worker state.
func (r *Router) liveSet() map[string]backendpkg.LiveSession {
	set := map[string]backendpkg.LiveSession{}
	for _, b := range r.backends {
		for _, s := range b.Runtime.LiveSessions() {
			set[s.ID] = s
		}
	}
	return set
}

// applyLiveStatus overlays worker state on a discovered session. A worker
// running with no usher turn is on one of its own (a /loop tick). Discovery
// filled what the transcript records; the worker adds what only a live
// process knows.
func applyLiveStatus(sess *core.Session, running bool, live map[string]backendpkg.LiveSession) {
	worker, isLive := live[sess.ID]
	switch {
	case running || worker.Running:
		sess.Status = core.StatusRunning
	case isLive:
		sess.Status = core.StatusLive
	}
	sess.Activity.Agents = worker.Activity.Agents
	if worker.Activity.Goal != nil {
		sess.Activity.Goal = worker.Activity.Goal
	}
}

// backendOf returns the backend a session belongs to, or the default if the
// session isn't known to discovery yet.
func (r *Router) backendOf(id string) string {
	if s, ok := r.discovery.Get(id); ok && s.Backend != "" {
		return s.Backend
	}
	return r.defaultBackend
}

func (r *Router) transcriptForBackend(name string) (backendpkg.Transcript, error) {
	if b, ok := r.backends[name]; ok && b.Transcript != nil {
		return b.Transcript, nil
	}
	return nil, fmt.Errorf("%w: backend %q has no transcript", ErrBackendUnavailable, name)
}

// readTurnsForBackend returns the newest limit turns (0: all).
func (r *Router) readTurnsForBackend(path, name string, limit int) ([]core.Turn, error) {
	format, err := r.transcriptForBackend(name)
	if err != nil {
		return nil, err
	}
	// A page may come back short of limit, so keep asking for the one before.
	var turns []core.Turn
	for before := ""; ; before = turns[0].Cursor {
		page, more, err := format.ReadBefore(path, before, max(0, limit-len(turns)))
		if err != nil {
			return nil, err
		}
		turns = append(page, turns...)
		if !more || len(page) == 0 || (limit > 0 && len(turns) >= limit) {
			return turns, nil
		}
	}
}

// ReadTurns returns a page of a session's display turns, oldest first: the
// newest, or those just before cursor before. more reports whether older turns
// exist. Returns ErrSessionNotFound when the session has no log on disk.
func (r *Router) ReadTurns(id, before string, limit int) (turns []core.Turn, more bool, err error) {
	format, path, err := r.transcriptOf(id)
	if err != nil {
		return nil, false, err
	}
	turns, more, err = format.ReadBefore(path, before, limit)
	turns = r.wireTurnsOf(id, turns)
	if err == nil && before == "" {
		turns = r.withTurnError(id, turns)
		if limit > 0 && len(turns) > limit {
			turns, more = turns[1:], true
		}
	}
	return turns, more, err
}

// ReadTurnsFrom returns the turn at cursor from and every turn after it, or
// nothing when the cursor no longer names a turn.
func (r *Router) ReadTurnsFrom(id, from string) ([]core.Turn, error) {
	format, path, err := r.transcriptOf(id)
	if err != nil {
		return nil, err
	}
	turns, err := format.ReadFrom(path, from)
	turns = r.wireTurnsOf(id, turns)
	if err == nil && len(turns) > 0 {
		turns = r.withTurnError(id, turns)
	}
	return turns, err
}

func (r *Router) transcriptOf(id string) (backendpkg.Transcript, string, error) {
	path, ok := r.discovery.Path(id)
	if !ok {
		return nil, "", ErrSessionNotFound
	}
	format, err := r.transcriptForBackend(r.backendOf(id))
	return format, path, err
}

// wireTurns stamps each turn with its display time. EndTime never reaches the
// wire, and clients key turns on ts — which must match what the exit payload's
// assistant_end_ts produced.
func wireTurns(turns []core.Turn) []core.Turn {
	for i := range turns {
		turns[i].Time = turns[i].DisplayTime()
	}
	return turns
}

// userText is prompt without the relay notes folded in front of a router
// session's prompt.
func (r *Router) userText(id, prompt string) string {
	if r.routerDir == "" {
		return prompt
	}
	if sess, ok := r.GetSession(id); !ok || sess.Cwd != r.RouterDir() {
		return prompt
	}
	return stripRelayNotes(prompt)
}

func (r *Router) wireTurnsOf(id string, turns []core.Turn) []core.Turn {
	turns = wireTurns(turns)
	for i := range turns {
		if turns[i].Role == "user" {
			turns[i].Content = r.userText(id, turns[i].Content)
		}
	}
	return turns
}

// backendForModel maps a new-session model choice to its backend. Model names
// are unique across backends except the literal "default" (the UI resolves that
// to an explicit backend); gpt-*/o-series/codex are Codex, everything else
// (claude-*, opus, sonnet, haiku, fable) is Claude.
func backendForModel(model string) string {
	m := strings.ToLower(strings.TrimSpace(model))
	switch {
	case strings.HasPrefix(m, "gpt"), strings.HasPrefix(m, "o1"),
		strings.HasPrefix(m, "o3"), strings.HasPrefix(m, "o4"),
		strings.Contains(m, "codex"):
		return "codex"
	default:
		return "claude"
	}
}

// --- session reads -------------------------------------------------------

// ListSessions returns sessions decorated with their current run state: a
// turn in flight is "running"; otherwise a warm pooled process is "live".
func (r *Router) ListSessions() []core.Session {
	return r.listSessions(false)
}

// ListSessionsWithSubagents includes read-only child transcripts for the web
// sidebar's per-parent disclosure. Normal callers intentionally see roots only.
func (r *Router) ListSessionsWithSubagents() []core.Session {
	return r.listSessions(true)
}

func (r *Router) listSessions(includeSubagents bool) []core.Session {
	sessions := r.discovery.List()
	if includeSubagents {
		sessions = r.discovery.ListAll()
	}
	live := r.liveSet()
	r.sendMu.Lock()
	known := make(map[string]bool, len(sessions))
	out := sessions[:0]
	for i := range sessions {
		sess := &sessions[i]
		known[sess.ID] = true
		if sess.IsSubagent && !includeSubagents {
			continue
		}
		_, running := r.activeSend[sess.ID]
		applyLiveStatus(sess, running, live)
		r.applySwitchLocked(sess)
		if !sess.IsSubagent {
			r.applyCustomTitle(sess)
			r.applyUsageLimit(sess)
		}
		out = append(out, *sess)
	}
	var pending []core.Session
	for id, s := range r.creating {
		if !known[id] {
			r.applyCustomTitle(&s)
			pending = append(pending, s)
		}
	}
	r.sendMu.Unlock()
	return append(pending, out...)
}

func (r *Router) GetSession(id string) (core.Session, bool) {
	sess, ok := r.discovery.Get(id)
	if !ok {
		// Not on disk yet — fall back to the creating-overlay so a just-spawned
		// session's detail view opens instead of 404ing.
		r.sendMu.Lock()
		sess, ok = r.creating[id]
		r.sendMu.Unlock()
		if ok {
			r.applyCustomTitle(&sess)
		}
		return sess, ok
	}
	r.sendMu.Lock()
	_, running := r.activeSend[id]
	r.applySwitchLocked(&sess)
	r.sendMu.Unlock()
	applyLiveStatus(&sess, running, r.liveSet())
	r.applyCustomTitle(&sess)
	r.applyUsageLimit(&sess)
	return sess, true
}

// OpenSession is GetSession for a session about to be shown: it also carries
// the schedules and goal recorded in the transcript, unless reading a long one
// for them takes more than wait — the read goes on, and a later call has them.
func (r *Router) OpenSession(id string, wait time.Duration) (core.Session, bool) {
	done := make(chan struct{})
	go func() {
		r.discovery.Complete(id)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(wait):
	}
	return r.GetSession(id)
}

func (r *Router) SessionPath(id string) (string, bool) {
	return r.discovery.Path(id)
}

// ForkSession asks the source backend to branch the conversation after the
// turn containing afterUUID and returns the new session id.
func (r *Router) ForkSession(srcID, afterUUID string) (string, error) {
	if sess, ok := r.discovery.Get(srcID); ok && sess.IsSubagent {
		return "", ErrReadOnlySession
	}
	if err := r.checkWritable(r.backendOf(srcID)); err != nil {
		return "", err
	}
	path, ok := r.discovery.Path(srcID)
	if !ok {
		return "", ErrSessionNotFound
	}
	b := r.backends[r.backendOf(srcID)]
	if b.Forker == nil {
		return "", errors.New("backend does not support session forks")
	}
	newID, dstPath, err := b.Forker.Fork(context.Background(), srcID, path, afterUUID)
	if err != nil {
		return "", err
	}
	if r.meta != nil {
		r.meta.SetAppendSystemPrompt(newID, r.meta.AppendSystemPrompt(srcID))
		r.meta.SetExtraArgs(newID, r.meta.ExtraArgs(srcID))
	}
	slog.Info("session forked", "source", srcID, "session", newID)
	// Auto-approve is deliberately not inherited: a branch is a new conversation.
	// Ingest synchronously so the id resolves the moment the client navigates
	// to it, instead of racing the fsnotify watcher.
	r.discovery.Upsert(dstPath)
	return newID, nil
}

// staleClock is what auto-archive measures inactivity from: last user input,
// falling back to last event. Keying on input (not mtime) means pause/kill and
// streaming don't reset the countdown — mirrors discovery's sort.
func staleClock(s core.Session) time.Time {
	if !s.LastInputAt.IsZero() {
		return s.LastInputAt
	}
	return s.LastEventAt
}

func (r *Router) IsArchived(sessionID string) bool {
	sess, ok := r.discovery.Get(sessionID)
	if !ok {
		return false
	}
	return r.meta.IsArchived(sessionID, staleClock(sess), time.Now())
}

// routerInbox is the designated router session, or "".
func (r *Router) routerInbox() string {
	if r.settings == nil {
		return ""
	}
	return r.settings.Router().SessionID
}

// RouterSession is the router session, or "" when none is designated or the
// designated one is gone.
func (r *Router) RouterSession() string {
	id := r.routerInbox()
	if _, ok := r.GetSession(id); !ok {
		return ""
	}
	return id
}

// routerPrompt and routerArgs leave the router session able only to route.
const routerPrompt = "You are usher's session router: you hand the user's messages to coding-agent sessions and manage those sessions. " +
	"You never answer anything substantive yourself, however small — a session does, and usher shows its reply to the user directly. " +
	"Yours to answer: greetings, and questions about the sessions themselves — what exists, what one said or did " +
	"(read_session_transcript and search_sessions are for that, not for answering in a session's place).\n" +
	"Where a message goes:\n" +
	"1. To the session it names.\n" +
	"2. Else to the current session — the one you last sent work to, created or resolved — when the message leans on its work: " +
	"a follow-up, a correction, an answer to what it asked, anything that would not stand on its own.\n" +
	"3. Else it stands on its own and is routed like a first message: to a session already on that subject or in that directory, " +
	"or a new one; the current session counts only if it fits like any other. " +
	"When several fit equally, ask which, naming them by title and short id.\n" +
	"In doubt between 2 and 3, it is a follow-up. Never invent a session id.\n" +
	"Your own working directory is usher's, not a workspace: never pass it as a cwd or mention it in what you send."

var routerArgs = map[string][]string{
	// No built-in tool at all, and no MCP server but usher's own.
	"claude": {"--tools", "", "--strict-mcp-config"},
	// No shell, image viewer or web search; what is left cannot write.
	"codex": {
		"--sandbox", "read-only", "--ask-for-approval", "never",
		"-c", "features.shell_tool=false", "-c", "features.view_image=false", "-c", `web_search="disabled"`,
	},
	// An allowlist: without it a user-level MCP server switches codemode on.
	"pi": {"--tools", PiRouterTools()},
}

// PiRouterTools names usher's tools one by one: pi matches a pattern in
// --tools only from 1.0.4 on.
func PiRouterTools() string {
	names := []string{"show_image"}
	for _, tool := range []string{
		"list_sessions", "resolve_session", "send_to_session", "read_session_transcript", "search_sessions",
		"create_session", "list_pending_interactions", "set_archived",
	} {
		names = append(names, "mcp__usher__"+tool)
	}
	return strings.Join(names, ",")
}

// StartRouter creates the router session with prompt as its first message,
// replacing the current one. An empty backend or model means the default.
func (r *Router) StartRouter(prompt, backend, model string) (string, error) {
	if r.settings == nil {
		return "", errors.New("router sessions are not configured")
	}
	if backend == "" {
		backend = r.defaultBackend
	}
	if _, ok := r.backends[backend]; !ok {
		return "", fmt.Errorf("backend %q is not available", backend)
	}
	if err := os.MkdirAll(r.routerDir, 0o700); err != nil {
		return "", err
	}
	return r.StartSession(core.CreateOptions{
		Backend: backend, Model: model, Cwd: r.routerDir, InitialMessage: prompt,
		AppendSystemPrompt: routerPrompt, ExtraArgs: slices.Clone(routerArgs[backend]),
		Approval: core.ApprovalFull,
		Router:   true,
	})
}

// RouterDir is the cwd router sessions run in, as a session reports it: with
// symlinks resolved.
func (r *Router) RouterDir() string {
	if resolved, err := filepath.EvalSymlinks(r.routerDir); err == nil {
		return resolved
	}
	return r.routerDir
}

func (r *Router) Archive(sessionID string)       { r.meta.Archive(sessionID) }
func (r *Router) IsPinned(sessionID string) bool { return r.meta.IsPinned(sessionID) }
func (r *Router) Pin(sessionID string)           { r.meta.Pin(sessionID) }
func (r *Router) Unpin(sessionID string)         { r.meta.Unpin(sessionID) }

// LaunchOptions are the system prompt addition and CLI flags a session is
// spawned with.
func (r *Router) LaunchOptions(sessionID string) (string, []string) {
	return r.meta.AppendSystemPrompt(sessionID), r.meta.ExtraArgs(sessionID)
}

// SetExtraArgs replaces the CLI flags a session is spawned with, from its next
// spawn. The system prompt addition stays as created: Claude and Codex keep
// the one a session started with across resumes whatever they are passed.
func (r *Router) SetExtraArgs(sessionID string, args []string) error {
	sess, ok := r.GetSession(sessionID)
	if !ok {
		return ErrSessionNotFound
	}
	if sess.IsSubagent {
		return ErrReadOnlySession
	}
	if sessionID == r.routerInbox() {
		return core.ErrRouterSession
	}
	r.meta.SetExtraArgs(sessionID, args)
	slog.Info("extra args changed", "session", sessionID)
	return nil
}

func (r *Router) Rename(ctx context.Context, sessionID, title string) error {
	title = strings.TrimSpace(title)
	if title == "" {
		return ErrInvalidTitle
	}
	sess, ok := r.discovery.Get(sessionID)
	if !ok {
		return ErrSessionNotFound
	}
	path, ok := r.discovery.Path(sessionID)
	if !ok {
		return ErrSessionNotFound
	}
	b := r.backends[sess.Backend]
	if b.Renamer == nil {
		// Compatibility path for backends without native rename.
		r.meta.Rename(sessionID, title)
		return nil
	}
	if err := b.Renamer.Rename(ctx, sessionID, path, title); err != nil {
		return err
	}
	// Native metadata supersedes the legacy usher override.
	r.meta.Rename(sessionID, "")
	r.discovery.SetTitle(sessionID, title)
	return nil
}

func (r *Router) applyCustomTitle(s *core.Session) {
	if t := r.meta.CustomTitle(s.ID); t != "" {
		s.Title = t
	}
}

func (r *Router) Unarchive(sessionID string) {
	sess, _ := r.discovery.Get(sessionID)
	r.meta.Unarchive(sessionID, staleClock(sess), time.Now())
}

// DeleteSession permanently removes a session: it cancels any in-flight turn,
// kills usher's live window for it (if any), deletes the session jsonl from
// disk, and forgets all per-session state (archive decision and auto-approve).
// Irreversible — the conversation is gone with
// the file. Errors if the session is unknown or the file delete fails; the
// live-process teardown is best-effort. Unlike Archive (a reversible sidebar
// hide), this is destructive.
func (r *Router) DeleteSession(id string) error {
	if sess, ok := r.discovery.Get(id); ok && sess.IsSubagent {
		return ErrReadOnlySession
	}
	path, ok := r.discovery.Path(id)
	if !ok {
		return ErrSessionNotFound
	}
	// Release any in-flight turn first so its tail goroutine stops before the
	// file is pulled out from under it.
	r.stopLive(id)
	r.closeTerminalIfLast(id)
	if err := r.removeStored(id, path); err != nil {
		return fmt.Errorf("delete session file: %w", err)
	}
	// Cascade to this session's read-only subagent transcripts so they don't
	// orphan on disk (and in discovery) with a now-dangling parent.
	r.deleteSubagentTranscripts(id, path)
	// Forget it synchronously so the id stops resolving immediately instead of
	// racing the fsnotify Remove event (mirror of fork's Upsert).
	r.discovery.Remove(id)
	r.meta.Forget(id)
	r.clearTurnError(id)
	r.forgetUsageLimit(id)
	slog.Info("session deleted", "session", id)
	return nil
}

// removeStored deletes what the session's backend keeps on disk for it.
func (r *Router) removeStored(id, path string) error {
	if d := r.backends[r.backendOf(id)].Deleter; d != nil {
		return d.Delete(context.Background(), id, path)
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// deleteSubagentTranscripts removes a parent's read-only subagent transcripts —
// their files and their discovery entries — when the parent is deleted. Walking
// discovery covers both layouts: Claude nests them under <cwd>/<id>/, Codex
// scatters them by parent_thread_id. It then drops Claude's now-empty <cwd>/<id>/
// subtree beside rootPath (a no-op for Codex, whose derived path isn't a dir).
// All disk removal is best-effort; the goal is not to leave orphans behind.
func (r *Router) deleteSubagentTranscripts(parentID, rootPath string) {
	parent, _ := r.discovery.Get(parentID)
	children := make(map[string][]core.Session)
	for _, sub := range r.discovery.ListAll() {
		if sub.IsSubagent && (parent.Backend == "" || sub.Backend == parent.Backend) {
			children[sub.ParentID] = append(children[sub.ParentID], sub)
		}
	}
	var descendants []core.Session
	seen := map[string]bool{}
	var collect func(string)
	collect = func(id string) {
		for _, child := range children[id] {
			if seen[child.ID] {
				continue
			}
			seen[child.ID] = true
			collect(child.ID)
			descendants = append(descendants, child)
		}
	}
	collect(parentID)
	for _, sub := range descendants {
		if subPath, ok := r.discovery.Path(sub.ID); ok {
			if err := r.removeStored(sub.ID, subPath); err != nil {
				slog.Warn("delete subagent transcript", "session", parentID, "subagent", sub.ID, "err", err)
			}
		}
		r.discovery.Remove(sub.ID)
	}
	_ = os.RemoveAll(strings.TrimSuffix(rootPath, ".jsonl"))
}

// PauseSession stops usher's live backend worker without touching its
// transcript or metadata. The conversation cold-resumes on the next Send.
// It is the manual equivalent of LRU eviction.
func (r *Router) PauseSession(id string) error {
	if sess, ok := r.discovery.Get(id); !ok {
		return ErrSessionNotFound
	} else if sess.IsSubagent {
		return ErrReadOnlySession
	}
	r.cancelLimitWait(id)
	r.stopLive(id)
	return nil
}

// ResumeSession brings an idle backend worker online without adding a turn to
// the transcript. It is idempotent for sessions that are already live.
func (r *Router) ResumeSession(ctx context.Context, id string) error {
	sess, ok := r.discovery.Get(id)
	if !ok {
		return ErrSessionNotFound
	}
	if sess.IsSubagent {
		return ErrReadOnlySession
	}
	if err := r.checkWritable(sess.Backend); err != nil {
		return err
	}
	return r.senderFor(id).Resume(ctx, backendpkg.ResumeRequest{SessionID: id, Cwd: sess.Cwd})
}

// stopLive drops a session to idle: cancels any in-flight turn, drops queued
// sends, and stops its live worker. Best-effort; idempotent. Shared by
// PauseSession/DeleteSession.
func (r *Router) stopLive(id string) {
	r.withdrawQuestions(id)
	r.flushSendQueue(id, errors.New("session stopped"))
	r.sendMu.Lock()
	tok := r.activeSend[id]
	r.sendMu.Unlock()
	if tok != nil {
		tok.cancel()
	}
	if err := r.senderFor(id).Kill(id); err != nil {
		slog.Warn("kill session window", "session", id, "err", err)
	}
}

// --- session writes ------------------------------------------------------

// SendToSession delivers text to the session as the next turn. If the session
// is idle the turn starts immediately (fire-and-forget; stream events go to
// broker subscribers); if a turn is in flight the send waits in the session's
// FIFO queue and is injected when that turn ends. Returns an error only if
// the session is unknown or the queue is full.
//
// A router session's prompt carries any replies that landed since it last
// spoke — see queueRelay.
func (r *Router) SendToSession(id, text string) error {
	r.withdrawQuestions(id)
	r.cancelLimitWait(id)
	return r.enqueueSend(id, pendingSend{text: text, typed: true})
}

// relayNote is one finished turn a router dispatched, waiting to be told to it.
type relayNote struct {
	sessionID string
	reply     string
	err       error
}

// maxQueuedRelays bounds one router's pending notes; beyond it the oldest go.
const maxQueuedRelays = 32

// relayExcerptRunes caps one folded reply: the user already has the full text,
// and the model has read_session_transcript.
const relayExcerptRunes = 600

// queueRelay records that a session the router dispatched has finished. The
// reply is not sent as a prompt: it waits for the router's next one.
func (r *Router) queueRelay(routerID, sessionID, reply string, err error) {
	if routerID == "" {
		return
	}
	// For whoever has the router session open, so the reply shows as it lands.
	raw, _ := json.Marshal(map[string]string{"session_id": sessionID})
	r.broker.Publish(broker.Event{SessionID: routerID, Type: core.EventRelayLanded, Raw: raw})
	r.sendMu.Lock()
	defer r.sendMu.Unlock()
	if r.relayIn == nil {
		r.relayIn = map[string][]relayNote{}
	}
	notes := append(r.relayIn[routerID], relayNote{sessionID: sessionID, reply: reply, err: err})
	if len(notes) > maxQueuedRelays {
		notes = notes[len(notes)-maxQueuedRelays:]
	}
	r.relayIn[routerID] = notes
}

// outgoing is the prompt the model receives for p, built as the turn starts so
// it carries every reply landed by then.
func (r *Router) outgoing(id string, p pendingSend) string {
	if !p.typed {
		return p.text
	}
	return r.foldRelays(id, p.text)
}

// foldRelays prefixes a router's pending notes to its next prompt and takes
// them off the queue.
func (r *Router) foldRelays(id, text string) string {
	r.sendMu.Lock()
	notes := r.relayIn[id]
	delete(r.relayIn, id)
	r.sendMu.Unlock()
	if len(notes) == 0 {
		return text
	}
	var b strings.Builder
	for _, note := range notes {
		b.WriteString(relayNoteText(note))
		b.WriteString("\n\n")
	}
	b.WriteString(relayNotesEnd)
	b.WriteString("\n\n")
	b.WriteString(text)
	return b.String()
}

// relayNotesEnd closes the notes folded in front of a router prompt.
const relayNotesEnd = "[end of session replies; the user has already seen them]"

// relayNoteMark opens every relay note.
const relayNoteMark = "[session "

// stripRelayNotes removes the notes folded in front of a router prompt.
func stripRelayNotes(prompt string) string {
	if !strings.HasPrefix(prompt, relayNoteMark) {
		return prompt
	}
	// Transcripts written before the marker said more close with the short form.
	for _, end := range []string{relayNotesEnd, "[end of session replies]"} {
		if _, typed, ok := strings.Cut(prompt, "\n\n"+end+"\n\n"); ok {
			return typed
		}
	}
	return prompt
}

// relayNoteText renders one note; a failed turn is reported like a reply.
func relayNoteText(note relayNote) string {
	if note.err != nil {
		return fmt.Sprintf("[session %s failed] %s", note.sessionID, note.err.Error())
	}
	reply := strings.TrimSpace(note.reply)
	if reply == "" {
		return fmt.Sprintf("[session %s replied] (empty reply)", note.sessionID)
	}
	if runes := []rune(reply); len(runes) > relayExcerptRunes {
		reply = string(runes[:relayExcerptRunes]) +
			"\n[… truncated; read_session_transcript for the rest]"
	}
	return fmt.Sprintf("[session %s replied] %s", note.sessionID, reply)
}

// enqueueSend is the single entry point for turn-tracked sends: run now if
// the session is idle, queue otherwise. Serializing usher-injected turns per
// session is what makes "subscribe, then collect until turn.ended" a
// sound way to capture one turn's reply — a send injected mid-turn would
// tail the PREVIOUS turn's remainder instead. Typing directly into an
// attached tmux pane still bypasses this (the manual-attach corner).
func (r *Router) enqueueSend(id string, p pendingSend) error {
	sess, ok := r.discovery.Get(id)
	if !ok {
		return ErrSessionNotFound
	}
	if sess.IsSubagent {
		return ErrReadOnlySession
	}
	if err := r.checkWritable(sess.Backend); err != nil {
		return err
	}
	// Reorder the sidebar the instant the user sends, without waiting for the
	// prompt to land in the jsonl (see discovery.MarkInput).
	r.discovery.MarkInput(id, time.Now().UTC())
	// A session about to hold a worker needs its schedules known before the
	// pool next looks for one to evict.
	go r.discovery.Complete(id)

	// The backend may be on a turn of its own (a task notification): a prompt
	// written now would be folded into it, so it waits like any other.
	selfBusy := r.backendBusy(id)
	r.sendMu.Lock()
	if _, busy := r.activeSend[id]; busy || selfBusy || len(r.sendQueue[id]) > 0 {
		if len(r.sendQueue[id]) >= maxQueuedSends {
			r.sendMu.Unlock()
			return ErrSendQueueFull
		}
		r.queueSeq++
		p.id = strconv.FormatUint(r.queueSeq, 10)
		r.sendQueue[id] = append(r.sendQueue[id], p)
		queued := len(r.sendQueue[id])
		r.publishQueueLocked(id)
		r.sendMu.Unlock()
		slog.Debug("turn queued", "session", id, "queue_len", queued)
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	tok := &sendToken{cancel: cancel, started: time.Now()}
	r.activeSend[id] = tok
	r.sendMu.Unlock()
	slog.Debug("turn start", "session", id, "prompt_len", len(p.text))

	if p.pre != nil {
		p.pre()
	}
	r.startTurn(ctx, sess.ID, r.outgoing(id, p), sess.Cwd, tok)
	return nil
}

// QueuedSends lists the sends waiting behind id's running turn, oldest first.
func (r *Router) QueuedSends(id string) []core.QueuedSend {
	r.sendMu.Lock()
	defer r.sendMu.Unlock()
	return r.queuedLocked(id)
}

func (r *Router) queuedLocked(id string) []core.QueuedSend {
	out := []core.QueuedSend{}
	for i, p := range r.sendQueue[id] {
		// Only the head may jump in: the rest would overtake it.
		out = append(out, core.QueuedSend{ID: p.id, Text: p.text, SendNow: p.typed && i == 0})
	}
	return out
}

// publishQueueLocked tells id's viewers its queue changed. Called under sendMu
// so snapshots publish in the order the queue changed.
func (r *Router) publishQueueLocked(id string) {
	if r.broker == nil {
		return
	}
	raw, _ := json.Marshal(map[string]any{"queued": r.queuedLocked(id)})
	r.broker.Publish(broker.Event{SessionID: id, Type: core.EventQueueChanged, Raw: raw})
}

// RetractSend drops one queued send before it is injected and returns its
// text. A relayed send's caller is told it was retracted.
func (r *Router) RetractSend(id, qid string) (string, error) {
	r.sendMu.Lock()
	q := r.sendQueue[id]
	i := slices.IndexFunc(q, func(p pendingSend) bool { return p.id == qid })
	if i < 0 {
		r.sendMu.Unlock()
		return "", ErrQueuedSendNotFound
	}
	p := q[i]
	q = slices.Delete(slices.Clone(q), i, i+1)
	if len(q) == 0 {
		delete(r.sendQueue, id)
	} else {
		r.sendQueue[id] = q
	}
	r.publishQueueLocked(id)
	r.sendMu.Unlock()
	slog.Debug("queued turn retracted", "session", id)
	if p.abort != nil {
		p.abort(errors.New("retracted before it was sent"))
	}
	return p.text, nil
}

// SendQueuedNow sends the message at the head of the queue now, like the
// TUI's send now: it interrupts the running turn and the message goes next,
// while the rest of the queue keeps waiting. Only a message the user typed
// can jump in.
func (r *Router) SendQueuedNow(id, qid string) error {
	r.sendMu.Lock()
	q := r.sendQueue[id]
	if len(q) == 0 || q[0].id != qid || !q[0].typed {
		r.sendMu.Unlock()
		return ErrQueuedSendNotFound
	}
	tok := r.activeSend[id]
	r.sendMu.Unlock()
	slog.Debug("queued turn sent now", "session", id)
	if tok != nil {
		// Stop local collection; its release promotes the head.
		tok.cancel()
	}
	if err := r.senderFor(id).Interrupt(id); err != nil {
		slog.Warn("interrupt session turn", "session", id, "err", err)
	}
	// Nothing may have been running any more.
	r.promoteNext(id)
	return nil
}

// injectDirect pastes text without turn tracking (see the '!' note in
// SendToSession), then emits the turn.prompt + turn.ended events a normal
// turn would, so the web client adopts the echo and returns to idle with no
// special-casing. No activeSend: nothing to cancel, and the session stays
// "live" rather than "running". The 45s budget covers a cold window's resume.
func (r *Router) runSend(ctx context.Context, sessionID, prompt, cwd string, tok *sendToken) {
	defer r.releaseSend(sessionID, tok)

	format, err := r.transcriptForBackend(r.backendOf(sessionID))
	if err != nil {
		r.failSend(sessionID, tok, err)
		return
	}
	started := time.Now()
	ch, err := r.senderFor(sessionID).Send(ctx, backendpkg.SendRequest{SessionID: sessionID, Prompt: prompt, Cwd: cwd})
	if err != nil {
		r.failSend(sessionID, tok, err)
		return
	}
	asm := format.NewAssembler()
	for ev := range ch {
		// Publish BEFORE clearing the running bit: once activeSend is empty a
		// new send's collector may subscribe, and it must not see this
		// turn's exit.
		r.publishStream(sessionID, asm, ev, started)
		if ev.Type == backendpkg.EventTurnEnded {
			r.markSendIdle(sessionID, tok)
		}
	}
}

// failSend terminates a turn that failed before the backend returned an event
// stream. Consumers use process exit as the lifecycle boundary, so an error
// without its matching exit would leave relays and queued sends waiting.
func (r *Router) failSend(sessionID string, tok *sendToken, err error) {
	r.markSendIdle(sessionID, tok)
	r.noteTurnError(sessionID, err.Error(), tok.started)
	errRaw, _ := json.Marshal(backendpkg.ErrorPayload{Message: err.Error()})
	r.broker.Publish(broker.Event{SessionID: sessionID, Type: backendpkg.EventTurnFailed, Raw: errRaw})
	exitRaw, _ := json.Marshal(map[string]string{"reason": "error"})
	r.broker.Publish(broker.Event{SessionID: sessionID, Type: backendpkg.EventTurnEnded, Raw: exitRaw})
}

// publishStream forwards one tail event to broker subscribers, deriving the
// display-ready turn events alongside the raw line:
//
//   - the raw event keeps flowing under its jsonl type ("user", "assistant",
//     "system", …) for non-web consumers (other frontends consume these); the
//     web SSE layer filters them out in favour of the derived events, which
//     are far smaller on the wire (no thinking blocks, usage stats, or file
//     snapshots).
//   - "part": one TurnPart appended to the in-progress assistant turn,
//     grouped/rendered server-side by jsonl.Assembler — the same engine
//     behind ReadTurns, so a part streamed live and the same turn fetched
//     later from /transcript can never disagree.
//   - "turn.prompt": a canonical user turn hit the jsonl (the prompt usher just
//     injected, or one queued from another frontend mid-turn). Carries the
//     persisted timestamp, so clients can stamp their optimistic echo.
//   - "turn.notice": a system turn, such as a refusal moving the session to
//     a fallback model. Its transcript may have retracted parts already sent.
//
// Returns the appended part (nil otherwise) so callers that accumulate the
// turn's text (CreateSession) don't re-parse the payload.
// isControlEvent reports whether a StreamEvent is a synthesized control signal
// (not a backend log line) and so must not be fed to the assembler.
func isControlEvent(t string) bool {
	return backendpkg.IsControlEvent(t)
}

// lineTimestamp pulls the top-level "timestamp" from a log line (present on both
// Claude and Codex lines); zero time if absent.
func lineTimestamp(raw json.RawMessage) time.Time {
	var o struct {
		Timestamp time.Time `json:"timestamp"`
	}
	_ = json.Unmarshal(raw, &o)
	return o.Timestamp
}

func (r *Router) publishStream(sessionID string, asm backendpkg.Assembler, ev sender.StreamEvent, started time.Time) []*core.TurnPart {
	if ev.Type == backendpkg.EventRuntime {
		var runtime core.SessionRuntime
		if json.Unmarshal(ev.Raw, &runtime) == nil {
			r.discovery.UpdateRuntime(sessionID, runtime)
		}
	}
	if ev.Type == backendpkg.EventTurnEnded {
		// The web refreshes cached session metadata as soon as it receives this
		// event. Ingest the final jsonl state synchronously first instead of
		// racing the asynchronous fsnotify Write event.
		if path, ok := r.discovery.Path(sessionID); ok {
			r.discovery.Upsert(path)
		}
		ev.Raw = r.enrichExitWithTurnTimestamps(sessionID, ev.Raw, started)
		r.endUsageLimit(sessionID, started)
	}
	if ev.Type == backendpkg.EventTurnLimited {
		r.noteUsageLimit(sessionID, ev.Raw)
	}
	if ev.Type == backendpkg.EventTurnFailed {
		r.noteTurnError(sessionID, extractErrorMessage(ev.Raw), started)
	}
	r.publishPreviewed(broker.Event{SessionID: sessionID, Type: ev.Type, Raw: ev.Raw}, nil)

	if isControlEvent(ev.Type) {
		return nil
	}
	// Feed every log line; the assembler ignores non-conversational ones
	// (Claude's system events, Codex's session_meta/token_count, etc.).
	var completed []core.Turn
	var parts []*core.TurnPart
	if multi, ok := asm.(backendpkg.MultiPartAssembler); ok {
		completed, parts = multi.FeedLineParts(ev.Raw)
	} else {
		var part *core.TurnPart
		completed, part = asm.FeedLine(ev.Raw)
		if part != nil {
			parts = []*core.TurnPart{part}
		}
	}
	for _, t := range completed {
		if t.Role == "system" {
			raw, mErr := json.Marshal(t)
			if mErr == nil {
				r.broker.Publish(broker.Event{SessionID: sessionID, Type: backendpkg.EventTurnNotice, Raw: raw})
			}
			continue
		}
		if t.Role != "user" {
			// Assistant turns are finalized client-side by the turn-end
			// transcript truth-up; no event needed.
			continue
		}
		t.Content = r.userText(sessionID, t.Content)
		raw, mErr := json.Marshal(userTurnEvent(t))
		if mErr == nil {
			r.broker.Publish(broker.Event{SessionID: sessionID, Type: backendpkg.EventTurnPrompt, Raw: raw})
		}
	}
	for _, part := range parts {
		raw, mErr := json.Marshal(map[string]any{
			"role": "assistant", "ts": lineTimestamp(ev.Raw), "model": asm.Model(), "part": part,
		})
		if mErr == nil {
			r.publishPreviewed(broker.Event{SessionID: sessionID, Type: backendpkg.EventTurnPart, Raw: raw}, part)
		}
		if len(part.Questions) > 0 {
			r.askInPlace(sessionID, part.Questions)
		}
	}
	return parts
}

// enrichExitWithTurnTimestamps reads the last two user/assistant turns from
// the session jsonl and injects their timestamps into the exit event so
// the web UI can replace its optimistically-stamped chat messages with the
// canonical server timestamps. Best-effort: any read failure leaves the
// payload untouched.
//
// started, when non-zero, is when the send began: a trailing assistant turn
// older than that is the PREVIOUS exchange (this turn logged nothing — idle
// fallback for TUI-local commands, or a cancel before first output) and must
// not be stamped. Zero disables the check (first-turn paths have no previous
// exchange to mistake).
func (r *Router) enrichExitWithTurnTimestamps(sessionID string, raw json.RawMessage, started time.Time) json.RawMessage {
	path, ok := r.discovery.Path(sessionID)
	if !ok {
		return raw
	}
	turns, err := r.readTurnsForBackend(path, r.backendOf(sessionID), 2)
	if err != nil || len(turns) == 0 {
		return raw
	}
	if last := turns[len(turns)-1]; !started.IsZero() {
		// A normal completed send must end in an assistant turn. A trailing user
		// means this send was cancelled before output; do not borrow an earlier
		// user's timestamp from a [userA,userB] suffix.
		if last.Role != "assistant" {
			return raw
		}
		end := last.EndTime
		if end.IsZero() {
			end = last.Time
		}
		if end.IsZero() || end.Before(started) {
			return raw
		}
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil || payload == nil {
		payload = map[string]any{}
	}
	applyTurnTimestamps(payload, turns)
	b, err := json.Marshal(payload)
	if err != nil {
		return raw
	}
	return b
}

func userTurnEvent(t core.Turn) map[string]any {
	ev := map[string]any{"role": "user", "content": t.Content, "ts": t.Time}
	if t.Origin != "" {
		ev["origin"] = t.Origin
	}
	return ev
}

// applyTurnTimestamps stamps payload with the trailing user→assistant
// exchange's timestamps plus the assistant uuid (the fork anchor). Shared by
// the live exit enrichment above and the foreign watcher's synthetic exit.
func applyTurnTimestamps(payload map[string]any, turns []core.Turn) {
	last := len(turns) - 1
	if last < 0 {
		return
	}
	if turns[last].Role == "assistant" {
		payload["assistant_ts"] = turns[last].Time
		payload["assistant_uuid"] = turns[last].UUID
		if !turns[last].EndTime.IsZero() {
			payload["assistant_end_ts"] = turns[last].EndTime
		}
	}
	if last >= 1 && turns[last-1].Role == "user" {
		payload["user_ts"] = turns[last-1].Time
	}
}

func (r *Router) releaseSend(sessionID string, tok *sendToken) {
	r.sendMu.Lock()
	if cur, ok := r.activeSend[sessionID]; ok && cur == tok {
		delete(r.activeSend, sessionID)
	}
	delete(r.creating, sessionID) // discovery owns it once the turn hit disk
	// The turn ran with any switch made before it, and reported what it ran.
	if sw, ok := r.switches[sessionID]; ok && sw.at.Before(tok.started) {
		delete(r.switches, sessionID)
	}
	// Belt over markSendIdle's bump — and the ONLY bump for create paths,
	// which end their first turn here without ever calling markSendIdle.
	r.bumpForeignBaseLocked(sessionID)

	r.sendMu.Unlock()
	tok.cancel()
	// runSend's event loop has ended, so the finished turn is fully published —
	// the promoted send's pre() (relay subscription) can't see stale events.
	r.promoteNext(sessionID)
}

// promoteNext starts the session's next queued send unless a turn is still in
// flight: usher's own, or one the backend started itself, whose end calls
// back here (backend.TurnWatcher).
func (r *Router) promoteNext(sessionID string) {
	if r.backendBusy(sessionID) {
		// The backend went on past usher's turn (one it queued itself runs
		// next). Its start was hidden behind that send, so tell viewers now.
		r.sendMu.Lock()
		_, ours := r.activeSend[sessionID]
		r.sendMu.Unlock()
		if !ours && r.broker != nil {
			r.broker.Publish(broker.Event{SessionID: sessionID, Type: core.EventTurnActive})
		}
		return
	}
	r.sendMu.Lock()
	q := r.sendQueue[sessionID]
	if _, busy := r.activeSend[sessionID]; busy || len(q) == 0 {
		r.sendMu.Unlock()
		return
	}
	next := q[0]
	if len(q) == 1 {
		delete(r.sendQueue, sessionID)
	} else {
		r.sendQueue[sessionID] = q[1:]
	}
	r.publishQueueLocked(sessionID)
	ctx, cancel := context.WithCancel(context.Background())
	nextTok := &sendToken{cancel: cancel, started: time.Now()}
	r.activeSend[sessionID] = nextTok
	r.sendMu.Unlock()

	sess, ok := r.discovery.Get(sessionID)
	if !ok {
		// Session vanished while this send was queued.
		if next.abort != nil {
			next.abort(errors.New("session no longer exists"))
		}
		r.releaseSend(sessionID, nextTok) // drain the rest of the queue
		return
	}
	if next.pre != nil {
		next.pre()
	}
	slog.Debug("turn start", "session", sess.ID, "prompt_len", len(next.text))
	r.startTurn(ctx, sess.ID, r.outgoing(sess.ID, next), sess.Cwd, nextTok)
}

// backendTurn hears a turn the backend started itself, or its worker going
// idle. Viewers learn of the first only from here: there is no usher send to
// stream it. Idle also wakes the queue, since a cancelled usher turn may have
// released its send before the backend let go.
func (r *Router) backendTurn(id string, running bool) {
	r.sendMu.Lock()
	_, ours := r.activeSend[id]
	r.sendMu.Unlock()
	if !ours && r.broker != nil {
		t := core.EventTurnIdle
		if running {
			t = core.EventTurnActive
		}
		r.broker.Publish(broker.Event{SessionID: id, Type: t})
	}
	if !running {
		r.promoteNext(id)
	}
}

// backendBusy reports a turn the backend runs that usher did not start.
func (r *Router) backendBusy(id string) bool {
	w, ok := r.senderFor(id).(backendpkg.TurnWatcher)
	return ok && w.Busy(id)
}

// flushSendQueue drops every queued send for sessionID, calling each abort,
// and returns them. Used when the user cancels the in-flight turn or the
// session goes away — continuing to inject queued messages after an explicit
// stop would surprise.
func (r *Router) flushSendQueue(sessionID string, reason error) []pendingSend {
	r.sendMu.Lock()
	q := r.sendQueue[sessionID]
	delete(r.sendQueue, sessionID)
	if len(q) > 0 {
		r.publishQueueLocked(sessionID)
	}
	r.sendMu.Unlock()
	for _, p := range q {
		if p.abort != nil {
			p.abort(reason)
		}
	}
	return q
}

// markSendIdle clears the running-state bit before publishing a terminal
// event. The creating overlay stays in place until releaseSend, so a just-born
// session remains addressable while the browser receives error/exit.
func (r *Router) markSendIdle(sessionID string, tok *sendToken) {
	r.sendMu.Lock()
	defer r.sendMu.Unlock()
	cur, ok := r.activeSend[sessionID]
	if ok && cur != tok {
		return
	}
	if ok {
		delete(r.activeSend, sessionID)
		if !cur.started.IsZero() {
			slog.Debug("turn settled", "session", sessionID, "duration", time.Since(cur.started))
		}
	}
	// This turn's log lines are usher's own (already relayed by its
	// collector) — move the foreign watcher's baseline past them.
	r.bumpForeignBaseLocked(sessionID)
	if sess, ok := r.creating[sessionID]; ok {
		sess.Status = core.StatusIdle
		sess.LastEventAt = time.Now()
		r.creating[sessionID] = sess
	}
}

// CancelSend stops the in-flight turn for sessionID. It both cancels usher's
// tail goroutine (tok.cancel) and interrupts the live interactive claude with
// Ctrl-C — the process is persistent now, so cancelling the listener alone
// would leave claude generating into the void. It returns the messages the
// user had queued, which are no longer going to be sent.
func (r *Router) CancelSend(sessionID string) ([]string, error) {
	r.sendMu.Lock()
	tok, ok := r.activeSend[sessionID]
	r.sendMu.Unlock()
	if !ok {
		// A worker on its own turn (a /loop tick) has no send to cancel.
		if !r.liveSet()[sessionID].Running {
			return nil, errors.New("no active send")
		}
		slog.Debug("foreign turn cancelled", "session", sessionID)
		typed := r.flushTyped(sessionID)
		return typed, r.senderFor(sessionID).Interrupt(sessionID)
	}
	slog.Debug("turn cancelled", "session", sessionID)
	// Cancel means stop: drop queued follow-ups too, before cancelling the
	// turn, so releaseSend finds nothing to promote.
	typed := r.flushTyped(sessionID)
	// Stop local collection before the best-effort interrupt RPC.
	tok.cancel()
	if err := r.senderFor(sessionID).Interrupt(sessionID); err != nil {
		slog.Warn("interrupt session turn", "session", sessionID, "err", err)
	}
	return typed, nil
}

// flushTyped drops the queue for a cancel and returns what the user wrote.
func (r *Router) flushTyped(sessionID string) []string {
	typed := []string{}
	for _, p := range r.flushSendQueue(sessionID, errors.New("cancelled")) {
		if p.typed {
			typed = append(typed, p.text)
		}
	}
	return typed
}

// SubscribeSession seeds a mid-turn subscriber with the streamed text it
// missed, as one turn.delta, since the broker has no replay.
func (r *Router) SubscribeSession(id string) (<-chan broker.Event, func()) {
	r.previewMu.Lock()
	defer r.previewMu.Unlock()
	var seed []broker.Event
	if p := r.previews[id]; p != nil && p.text.Len() > 0 {
		raw, _ := json.Marshal(backendpkg.PartDeltaPayload{Delta: p.text.String()})
		seed = append(seed, broker.Event{SessionID: id, Type: backendpkg.EventTurnDelta, Raw: raw})
	}
	return r.broker.Subscribe(id, seed...)
}

// streamPreview mirrors the web client's live text preview: deltas accumulate
// until a part lands, and after a text part the item's remaining deltas are
// ignored until a tool part opens the next one.
type streamPreview struct {
	text   strings.Builder
	closed bool
}

// publishPreviewed publishes ev and folds it into the session's stream
// preview; part is the TurnPart a turn.part event carries.
func (r *Router) publishPreviewed(ev broker.Event, part *core.TurnPart) {
	r.previewMu.Lock()
	defer r.previewMu.Unlock()
	r.broker.Publish(ev)
	id := ev.SessionID
	if r.previews == nil {
		r.previews = map[string]*streamPreview{}
	}
	switch ev.Type {
	case backendpkg.EventTurnDelta:
		p := r.previews[id]
		if p == nil {
			p = &streamPreview{}
			r.previews[id] = p
		}
		var d backendpkg.PartDeltaPayload
		if !p.closed && json.Unmarshal(ev.Raw, &d) == nil {
			p.text.WriteString(d.Delta)
		}
	case backendpkg.EventTurnPart:
		if part.Type == "tool" {
			delete(r.previews, id)
		} else {
			r.previews[id] = &streamPreview{closed: true}
		}
	case backendpkg.EventTurnStarted, backendpkg.EventTurnEnded, backendpkg.EventTurnFailed:
		delete(r.previews, id)
	}
}

// SubscribeAllSessions returns a stream of events across every session, for
// frontends (the Telegram hub) that mirror all active sessions rather than one
// open one. Counterpart to SubscribeSession for the SSE-per-session web path.
func (r *Router) SubscribeAllSessions() (<-chan broker.Event, func()) {
	return r.broker.SubscribeAll()
}

// SubscribePendingInteractions returns a stream of newly-submitted permission
// requests, so the Telegram hub can push inline allow/deny buttons without
// polling ListPendingInteractions.
func (r *Router) SubscribePendingInteractions() (<-chan interaction.Pending, func()) {
	return r.interactions.SubscribePending()
}

// --- session terminal ----------------------------------------------------
//
// A shell belongs to a working directory: every session in it shares one.

// TerminalInfo is one live shell. SessionID is the most recent session in its
// directory, empty when none is left.
type TerminalInfo struct {
	Key       string `json:"key"`
	Cwd       string `json:"cwd"`
	SessionID string `json:"session_id,omitempty"`
	// Attach is the tmux command for a shell no session opens.
	Attach string `json:"attach,omitempty"`
}

func (r *Router) TerminalAvailable() bool {
	return r.terminal != nil && r.terminal.Available()
}

// terminalKey resolves a session to its directory's shell. write also refuses
// read-only subagent transcripts.
func (r *Router) terminalKey(id string, write bool) (string, core.Session, error) {
	sess, ok := r.discovery.Get(id)
	if !ok {
		return "", sess, ErrSessionNotFound
	}
	if write && sess.IsSubagent {
		return "", sess, ErrReadOnlySession
	}
	if r.terminal == nil {
		return "", sess, terminal.ErrUnavailable
	}
	return terminal.Key(sess.Cwd), sess, nil
}

func (r *Router) HasTerminal(id string) bool {
	key, _, err := r.terminalKey(id, false)
	return err == nil && r.terminal.Has(key)
}

// ListTerminals returns every live shell, including ones whose sessions are
// archived or gone.
func (r *Router) ListTerminals() []TerminalInfo {
	if r.terminal == nil {
		return nil
	}
	entries := r.terminal.List()
	out := make([]TerminalInfo, 0, len(entries))
	sessions := r.discovery.List() // most recent first
	for _, e := range entries {
		info := TerminalInfo{Key: e.Key, Cwd: e.Cwd}
		for _, s := range sessions {
			if terminal.Key(s.Cwd) != e.Key {
				continue
			}
			if info.SessionID == "" || !r.IsArchived(s.ID) {
				info.SessionID = s.ID
			}
			if !r.IsArchived(s.ID) {
				break
			}
		}
		if info.SessionID == "" {
			info.Attach = r.terminal.AttachCommand(e.Key)
		}
		out = append(out, info)
	}
	return out
}

// CloseTerminalKey ends a shell by its key, for shells no session reaches.
func (r *Router) CloseTerminalKey(key string) error {
	if r.terminal == nil {
		return terminal.ErrUnavailable
	}
	if !r.terminal.Has(key) {
		return terminal.ErrNotOpen
	}
	return r.terminal.Close(key)
}

// OpenTerminal starts or reuses the shell of the session's directory.
func (r *Router) OpenTerminal(id string, cols, rows int) error {
	key, sess, err := r.terminalKey(id, true)
	if err != nil {
		return err
	}
	return r.terminal.Open(key, sess.Cwd, cols, rows)
}

func (r *Router) CloseTerminal(id string) error {
	key, _, err := r.terminalKey(id, true)
	if err != nil {
		return err
	}
	return r.terminal.Close(key)
}

func (r *Router) CaptureTerminal(id string) (string, error) {
	key, _, err := r.terminalKey(id, false)
	if err != nil {
		return "", err
	}
	return r.terminal.Capture(key)
}

func (r *Router) SubmitTerminal(id, requestID, text string) error {
	key, _, err := r.terminalKey(id, true)
	if err != nil {
		return err
	}
	return r.terminal.Submit(key, requestID, text)
}

func (r *Router) SendTerminalControl(id string, keys ...string) error {
	key, _, err := r.terminalKey(id, true)
	if err != nil {
		return err
	}
	return r.terminal.SendControl(key, keys...)
}

func (r *Router) ResizeTerminal(id string, cols, rows int) error {
	key, _, err := r.terminalKey(id, false)
	if err != nil {
		return err
	}
	return r.terminal.Resize(key, cols, rows)
}

// closeTerminalIfLast ends the shell when id is the last session in its
// directory, so deleting it does not strand one.
func (r *Router) closeTerminalIfLast(id string) {
	key, _, err := r.terminalKey(id, false)
	if err != nil {
		return
	}
	for _, s := range r.discovery.List() {
		if s.ID != id && terminal.Key(s.Cwd) == key {
			return
		}
	}
	_ = r.terminal.Close(key)
}

// --- hook / interactions -------------------------------------------------

func (r *Router) ListPendingInteractions() []interaction.Pending { return r.interactions.List() }

func (r *Router) RespondInteraction(id string, resp interaction.Response) error {
	return r.interactions.Respond(id, resp)
}

// HandleHook applies blanket auto-approve first, then blocks for the web UI
// when usher owns the session. Ownership = the session has a live
// window in usher's process pool (sender.Has) — a simple membership test, NOT
// whether a turn is currently executing. The old activeSend (turn-in-flight)
// gate raced the send/inject/turn lifecycle and bounced mid-turn tool prompts
// back to the pane; pool membership is the stable signal. It also keeps usher
// from intercepting the user's own terminal/IDE claude (not in our pool), which
// on a shared default socket would otherwise reach this same hook server.
func (r *Router) HandleHook(ctx context.Context, ev interaction.Request) (interaction.Response, error) {
	if resp, ok := r.interactions.QuickDecide(ev); ok {
		return resp, nil
	}
	if !r.anyHas(ev.SessionID) {
		return interaction.Response{}, errors.New("session not owned by usher")
	}
	return r.interactions.Submit(ctx, ev)
}

// Approvals lists what backendName supports; nil when it does not say.
func (r *Router) Approvals(backendName string) []string {
	b, ok := r.backends[backendName]
	if !ok {
		return nil
	}
	if m, ok := b.Runtime.(backendpkg.Approver); ok {
		return m.Approvals()
	}
	return nil
}

// Usage: ok is false for a backend without limits or without its CLI.
func (r *Router) Usage(ctx context.Context, backendName string, refresh bool) (u backendpkg.Usage, ok bool, err error) {
	b, found := r.backends[backendName]
	if !found {
		return u, false, nil
	}
	p, ok := b.Runtime.(backendpkg.UsageProvider)
	if !ok {
		return u, false, nil
	}
	u, err = p.Usage(ctx, refresh)
	if errors.Is(err, backendpkg.ErrNoUsage) {
		return u, false, nil
	}
	return u, true, err
}

func (r *Router) loginProvider(backendName string) (backendpkg.LoginProvider, error) {
	if p, ok := r.backends[backendName].Runtime.(backendpkg.LoginProvider); ok {
		return p, nil
	}
	return nil, fmt.Errorf("%w: backend %q cannot sign in", ErrBackendUnavailable, backendName)
}

// StartLogin replaces any sign-in already in progress for the backend.
func (r *Router) StartLogin(ctx context.Context, backendName string) (backendpkg.Login, error) {
	p, err := r.loginProvider(backendName)
	if err != nil {
		return backendpkg.Login{}, err
	}
	return p.StartLogin(ctx)
}

func (r *Router) SubmitLoginCode(backendName, code string) error {
	p, err := r.loginProvider(backendName)
	if err != nil {
		return err
	}
	return p.SubmitLoginCode(code)
}

func (r *Router) LoginStatus(backendName string) backendpkg.Login {
	if p, err := r.loginProvider(backendName); err == nil {
		return p.LoginStatus()
	}
	return backendpkg.Login{}
}

func (r *Router) CancelLogin(backendName string) error {
	p, err := r.loginProvider(backendName)
	if err != nil {
		return err
	}
	p.CancelLogin()
	return nil
}

// checkApproval accepts any known approval on a backend that does not list.
func (r *Router) checkApproval(backendName, approval string) error {
	approvals := r.Approvals(backendName)
	if approval == "" || !core.ValidApproval(approval) || (approvals != nil && !slices.Contains(approvals, approval)) {
		return fmt.Errorf("%w: backend %q has no approval %q", ErrBackendUnavailable, backendName, approval)
	}
	return nil
}

func (r *Router) Approval(id string) string {
	return r.interactions.Approval(id)
}

// SetApproval sets id's approval, live where its backend can.
func (r *Router) SetApproval(ctx context.Context, id, approval string) error {
	sess, ok := r.GetSession(id)
	if !ok {
		return ErrSessionNotFound
	}
	if sess.IsSubagent {
		return ErrReadOnlySession
	}
	if err := r.checkApproval(sess.Backend, approval); err != nil {
		return err
	}
	prev := r.interactions.Approval(id)
	if approval == prev {
		return nil
	}
	// Recorded first, so the switch Claude reports back reads as this one.
	r.interactions.SetApproval(id, approval)
	if approver, ok := r.backends[sess.Backend].Runtime.(backendpkg.Approver); ok {
		if err := approver.SetApproval(ctx, id, approval); err != nil {
			r.interactions.SetApproval(id, prev)
			return err
		}
	}
	slog.Info("approval changed", "session", id, "from", prev, "to", approval)
	return nil
}

// flattenTurnText renders a core.Turn to plain text. User turns carry their
// text in Content; assistant turns carry it in Parts (text blocks interleaved
// with tool annotations). When includeTools is set, tool parts are inlined as
// `[tool: Name target]` markers — matching what read_session_transcript
// advertises. Search passes includeTools=false so it only matches the
// user/assistant prose, not tool names or command/file targets.
func flattenTurnText(t core.Turn, includeTools bool) string {
	if t.Role != "assistant" {
		return t.Content
	}
	var b strings.Builder
	for _, p := range t.Parts {
		switch p.Type {
		case "text":
			if p.Content == "" {
				continue
			}
			if b.Len() > 0 {
				b.WriteString("\n")
			}
			b.WriteString(p.Content)
		case "tool":
			if !includeTools {
				continue
			}
			if b.Len() > 0 {
				b.WriteString("\n")
			}
			b.WriteString("[tool: ")
			b.WriteString(p.ToolName)
			if p.ToolTarget != "" {
				b.WriteString(" ")
				b.WriteString(p.ToolTarget)
			}
			b.WriteString("]")
		}
	}
	return b.String()
}

// SearchSessionTranscript scans the whole transcript for the terms of query
// (see searchTerms) in the user/assistant text (tool annotations excluded),
// returning at most maxHits matching turns with a bounded snippet around each
// first occurrence. The bool reports whether more turns matched than were
// returned. limit-style truncation of read_session_transcript is exactly what
// this avoids: it looks at every turn but returns only small located snippets.
func (r *Router) SearchSessionTranscript(id, query string, maxHits, contextChars int) ([]core.TranscriptSearchHit, bool, error) {
	terms := searchTerms(query)
	if len(terms) == 0 {
		return nil, false, errors.New("query is required")
	}
	path, ok := r.discovery.Path(id)
	if !ok {
		return nil, false, ErrSessionNotFound
	}
	turns, err := r.readTurnsForBackend(path, r.backendOf(id), 0)
	if err != nil {
		return nil, false, err
	}
	hits, matched := scanTurnsForQuery(turns, terms, maxHits, contextChars)
	return hits, matched > len(hits), nil
}

// SearchAllSessions runs the same search across every discovered
// session and returns one compact result per session that has a match: its
// total hit count and a snippet at the first hit. It is the routing primitive
// for "which session mentioned X?" — the alternative, calling
// SearchSessionTranscript per session, costs a tool round-trip each. Sessions
// are ranked by hit count (most matches first); the bool reports whether more
// matched than maxSessions returned. Every session's jsonl is read once, so
// this is heavier than a single-session search — meant for user-driven lookup.
func (r *Router) SearchAllSessions(query string, maxSessions, contextChars int) ([]core.SessionSearchResult, bool, error) {
	terms := searchTerms(query)
	if len(terms) == 0 {
		return nil, false, errors.New("query is required")
	}
	sessions := r.ListSessions()
	found := make([]*core.SessionSearchResult, len(sessions))
	// The router's own conversation repeats every query it was given.
	asking := r.routerInbox()
	slots := make(chan struct{}, runtime.GOMAXPROCS(0))
	var wg sync.WaitGroup
	for i, s := range sessions {
		path, ok := r.discovery.Path(s.ID)
		if !ok || s.ID == asking {
			continue
		}
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			found[i] = r.searchSession(s, path, r.backendOf(s.ID), terms, contextChars)
		})
	}
	wg.Wait()
	var results []core.SessionSearchResult
	for _, res := range found {
		if res != nil {
			results = append(results, *res)
		}
	}
	sort.SliceStable(results, func(i, j int) bool {
		return results[i].HitCount > results[j].HitCount
	})
	truncated := false
	if maxSessions > 0 && len(results) > maxSessions {
		results = results[:maxSessions]
		truncated = true
	}
	return results, truncated, nil
}

// searchSession is one session's result, nil when it has no match. It runs on
// its own goroutine, out of net/http's reach: a log that panics the decoder
// must cost that session's result, not the server.
func (r *Router) searchSession(s core.Session, path, backend string, terms [][]rune, contextChars int) (res *core.SessionSearchResult) {
	defer func() {
		if p := recover(); p != nil {
			slog.Error("session search panicked", "session", s.ID, "panic", p)
			res = nil
		}
	}()
	turns, err := r.readTurnsForBackend(path, backend, 0)
	if err != nil {
		return nil
	}
	hits, matched := scanTurnsForQuery(turns, terms, 1, contextChars)
	if matched == 0 {
		return nil
	}
	res = &core.SessionSearchResult{
		SessionID: s.ID,
		Title:     s.Title,
		Cwd:       s.Cwd,
		HitCount:  matched,
	}
	if len(hits) > 0 {
		res.Cursor = hits[0].Cursor
		res.Snippet = hits[0].Snippet
	}
	return res
}

// searchTerms splits a query on whitespace; "double quotes" keep a phrase
// together, and a quote left unclosed is an ordinary character.
func searchTerms(query string) [][]rune {
	var terms [][]rune
	rest := strings.TrimSpace(query)
	for rest != "" {
		var term string
		end := -1
		if rest[0] == '"' {
			end = strings.IndexByte(rest[1:], '"')
		}
		if end >= 0 {
			term, rest = rest[1:end+1], rest[end+2:]
		} else if i := strings.IndexFunc(rest, unicode.IsSpace); i >= 0 {
			term, rest = rest[:i], rest[i:]
		} else {
			term, rest = rest, ""
		}
		if term != "" {
			terms = append(terms, []rune(term))
		}
		rest = strings.TrimSpace(rest)
	}
	return terms
}

// scanTurnsForQuery scans decoded turns for those holding every term,
// case-insensitively, in the user/assistant prose (tool annotations excluded),
// returning up to maxHits located snippets and the total count of matching
// turns. Shared by the single-session and cross-session searches.
func scanTurnsForQuery(turns []core.Turn, terms [][]rune, maxHits, contextChars int) (hits []core.TranscriptSearchHit, matched int) {
	for _, t := range turns {
		text := []rune(flattenTurnText(t, false))
		first, firstLen, occurrences := findAllTerms(text, terms)
		if first < 0 {
			continue
		}
		matched++
		if len(hits) >= maxHits {
			continue
		}
		hits = append(hits, core.TranscriptSearchHit{
			Role:        t.Role,
			Time:        t.Time,
			Cursor:      t.Cursor,
			Occurrences: occurrences,
			Snippet:     snippetAround(text, first, firstLen, contextChars),
		})
	}
	return hits, matched
}

// findAllTerms returns where the earliest term starts in text and that term's
// length, plus how often the terms occur in total, or first = -1 unless every
// term occurs.
func findAllTerms(text []rune, terms [][]rune) (first, firstLen, occurrences int) {
	first = -1
	for _, term := range terms {
		at, count := foldFindAll(text, term)
		if at < 0 {
			return -1, 0, 0
		}
		if first < 0 || at < first {
			first, firstLen = at, len(term)
		}
		occurrences += count
	}
	return first, firstLen, occurrences
}

// foldFindAll returns the index of the first case-insensitive occurrence of
// needle in hay (rune slices) and the total non-overlapping occurrence count.
// Rune-based to stay correct with multibyte (e.g. CJK) content, where mixing
// byte offsets from strings.ToLower would risk splitting a character.
func foldFindAll(hay, needle []rune) (first, count int) {
	first = -1
	if len(needle) == 0 {
		return -1, 0
	}
	for i := 0; i+len(needle) <= len(hay); {
		if foldEqualAt(hay, needle, i) {
			if first < 0 {
				first = i
			}
			count++
			i += len(needle)
		} else {
			i++
		}
	}
	return first, count
}

func foldEqualAt(hay, needle []rune, at int) bool {
	for j := range needle {
		if unicode.ToLower(hay[at+j]) != unicode.ToLower(needle[j]) {
			return false
		}
	}
	return true
}

// snippetAround returns matchLen runes at start plus up to ctx runes of
// context on each side, with ellipses marking truncation and newlines
// collapsed to spaces so the result stays a single compact line.
func snippetAround(text []rune, start, matchLen, ctx int) string {
	if ctx < 0 {
		ctx = 0
	}
	lo := start - ctx
	if lo < 0 {
		lo = 0
	}
	hi := start + matchLen + ctx
	if hi > len(text) {
		hi = len(text)
	}
	snip := strings.ReplaceAll(string(text[lo:hi]), "\n", " ")
	if lo > 0 {
		snip = "…" + snip
	}
	if hi < len(text) {
		snip = snip + "…"
	}
	return snip
}

// relayWaitCeiling bounds how long a relayed send's collector goroutine may
// outlive its turn. It is not a UX timeout — relays are event-driven and fire
// whenever turn.ended lands — only a leak backstop for a session whose
// turn never terminates.
const relayWaitCeiling = 24 * time.Hour

// errNoResponse marks a collect that ended with no assistant text at all
// (ceiling/timeout expiry before any part arrived).
var errNoResponse = errors.New("timeout (no response received)")

// RouteToSession sends text like SendToSession and queues the finished turn as
// a note for the router session. The bool reports whether there is one.
func (r *Router) RouteToSession(id, text string) (bool, error) {
	inbox := r.routerInbox()
	if inbox == "" {
		return false, r.SendToSession(id, text)
	}
	if id == inbox {
		return false, errors.New("the router session cannot route work to itself")
	}
	err := r.SendToSessionRelayed(id, text, func(sessionID, reply string, err error) {
		r.queueRelay(inbox, sessionID, reply, err)
	})
	return err == nil, err
}

// SendToSessionRelayed delivers text like SendToSession and collects the
// turn's assistant text in the background, handing it to onDone (at most
// once, own goroutine; reply may be partial alongside a non-nil error). If
// the ceiling passes with no response at all — killed window, exit never
// observed — onDone is NOT called: a day-late "(relay: timeout)" message is
// noise, and the reply, if any, is in the transcript.
func (r *Router) SendToSessionRelayed(id, text string, onDone func(sessionID, reply string, err error)) error {
	r.withdrawQuestions(id)
	r.cancelLimitWait(id)
	return r.enqueueSend(id, pendingSend{text: text,
		pre: func() {
			ch, cancel := r.broker.Subscribe(id)
			go func() {
				defer cancel()
				waitCtx, waitCancel := context.WithTimeout(context.Background(), relayWaitCeiling)
				defer waitCancel()
				reply, err := collectTurnText(waitCtx, ch)
				if errors.Is(err, errNoResponse) {
					slog.Warn("relay collector expired with no response; dropping", "session", id)
					return
				}
				onDone(id, reply, err)
			}()
		},
		abort: func(err error) { onDone(id, "", err) },
	})
}

// collectTurnText accumulates one turn's assistant text from a broker
// subscription until turn.ended, an error event, channel close, or ctx
// expiry (partial text is returned alongside the timeout error).
func collectTurnText(ctx context.Context, ch <-chan broker.Event) (string, error) {
	var buf strings.Builder
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				return buf.String(), nil
			}
			switch ev.Type {
			case backendpkg.EventTurnPart:
				// Message granularity (interactive claude emits no stream-json
				// token deltas): each text part carries one assistant message's
				// text blocks. Accumulate them across the turn.
				if t := partText(ev.Raw); t != "" {
					if buf.Len() > 0 {
						buf.WriteString("\n")
					}
					buf.WriteString(t)
				}
			case backendpkg.EventTurnEnded:
				return buf.String(), nil
			case backendpkg.EventTurnFailed:
				return buf.String(), errors.New(extractErrorMessage(ev.Raw))
			}
		case <-ctx.Done():
			if buf.Len() == 0 {
				return "", errNoResponse
			}
			return buf.String(), fmt.Errorf("timeout after %d chars (partial response retained)", buf.Len())
		}
	}
}

// partText returns the text content of a "part" broker event — assistant
// text parts only; tool parts and malformed payloads yield "".
func partText(raw json.RawMessage) string {
	var o struct {
		Role string `json:"role"`
		Part struct {
			Type    string `json:"type"`
			Content string `json:"content"`
		} `json:"part"`
	}
	if err := json.Unmarshal(raw, &o); err != nil {
		return ""
	}
	if o.Role != "assistant" || o.Part.Type != "text" {
		return ""
	}
	return o.Part.Content
}

func extractErrorMessage(raw json.RawMessage) string {
	var e struct {
		Message string `json:"message"`
	}
	_ = json.Unmarshal(raw, &e)
	if e.Message == "" {
		return "unknown error"
	}
	return e.Message
}

// prepare validates the caller's inputs and pins the backend, so the three
// create paths below differ only in how they wait for the first reply.
func (r *Router) prepare(ctx context.Context, o core.CreateOptions) (core.CreateOptions, error) {
	cwd, err := validateCreateInputs(o.Cwd, o.InitialMessage)
	if err != nil {
		return o, err
	}
	o.Cwd = cwd
	o.Backend, err = r.resolveCreateBackend(ctx, o.Backend, o.Model)
	if err != nil {
		return o, err
	}
	if o.Effort == "default" {
		o.Effort = ""
	}
	if o.Effort != "" {
		if levels := r.effortLevels(ctx, o.Backend, o.Model); levels != nil && !slices.Contains(levels, o.Effort) {
			return o, fmt.Errorf("model %s supports effort %s, not %q", o.Model, strings.Join(levels, "/"), o.Effort)
		}
	}
	if err := r.checkApproval(o.Backend, o.Approval); o.Approval != "" && err != nil {
		return o, err
	}
	return o, nil
}

// StartSession creates a new session and returns once its backend-assigned ID
// is known. The first turn continues in the background and streams to broker.
func (r *Router) StartSession(o core.CreateOptions) (string, error) {
	o, err := r.prepare(context.Background(), o)
	if err != nil {
		return "", err
	}

	ctx, cancel := context.WithCancel(context.Background())
	id, ch, tok, err := r.beginNewSession(ctx, cancel, o)
	if err != nil {
		cancel()
		return "", err
	}
	format, _ := r.transcriptForBackend(o.Backend) // beginNewSession validated it
	go func() {
		defer r.releaseSend(id, tok)
		asm := format.NewAssembler()
		for ev := range ch {
			r.publishStream(id, asm, ev, time.Time{})
			if ev.Type == backendpkg.EventTurnEnded {
				r.markSendIdle(id, tok)
			}
		}
	}()
	return id, nil
}

func (r *Router) resolveCreateBackend(ctx context.Context, backend, model string) (string, error) {
	explicitBackend := backend != ""
	if !explicitBackend {
		backend = backendForModel(model)
	}
	_, ok := r.backends[backend]
	if !ok {
		if explicitBackend {
			return "", fmt.Errorf("backend %q is not enabled", backend)
		}
		backend = r.defaultBackend
	}
	if err := r.checkWritable(backend); err != nil {
		return "", err
	}
	if err := r.ValidateModel(ctx, backend, model); err != nil {
		return "", err
	}
	return backend, nil
}

func (r *Router) beginNewSession(ctx context.Context, cancel context.CancelFunc, o core.CreateOptions) (string, <-chan sender.StreamEvent, *sendToken, error) {
	if _, err := r.transcriptForBackend(o.Backend); err != nil {
		return "", nil, nil, err
	}
	id, ch, err := r.senderForBackend(o.Backend).Start(ctx, backendpkg.StartRequest{
		Cwd: o.Cwd, Prompt: o.InitialMessage, Model: o.Model, Effort: o.Effort,
		AppendSystemPrompt: o.AppendSystemPrompt, ExtraArgs: o.ExtraArgs, Approval: o.Approval, Router: o.Router,
	})
	if err != nil {
		if o.Router {
			// A runtime may have pointed its routing tools at the id that never came
			// to be.
			r.designateRouter(r.routerInbox())
		}
		return "", nil, nil, err
	}
	if r.meta != nil {
		r.meta.SetAppendSystemPrompt(id, o.AppendSystemPrompt)
		r.meta.SetExtraArgs(id, o.ExtraArgs)
	}
	if o.Router && r.settings != nil {
		// Persisting the designation is what makes it the relay inbox.
		if prev := r.settings.Router().SessionID; prev != "" && prev != id {
			slog.Info("router session replaced", "session", id, "previous", prev)
			r.retireRouter(prev)
		}
		r.settings.SetRouterSession(id)
		r.designateRouter(id)
	}
	slog.Info("session created", "session", id, "backend", o.Backend, "cwd", o.Cwd, "effort", o.Effort)
	tok := &sendToken{cancel: cancel, started: time.Now()}
	now := time.Now()
	r.sendMu.Lock()
	r.activeSend[id] = tok
	r.creating[id] = core.Session{
		ID: id, Title: textutil.Truncate(o.InitialMessage, 60), Cwd: o.Cwd,
		Status: core.StatusRunning, StartedAt: now, LastEventAt: now,
		LastInputAt: now, Backend: o.Backend,
		Runtime: core.SessionRuntime{Model: o.Model, Effort: o.Effort},
	}
	if o.Effort != "" {
		// Shown like a switch until the first turn reports what it ran.
		r.switches[id] = runtimeSwitch{effort: o.Effort, at: tok.started.Add(-time.Nanosecond)}
	}
	r.sendMu.Unlock()
	return id, ch, tok, nil
}

// validateCreateInputs checks the new-session inputs and returns the resolved
// cwd: ~ is expanded, the path must otherwise be absolute, and it is created
// if missing.
func validateCreateInputs(cwd, initialMsg string) (string, error) {
	if cwd == "" {
		return "", errors.New("cwd is required")
	}
	if initialMsg == "" {
		return "", errors.New("initial_message is required")
	}
	if cwd == "~" || strings.HasPrefix(cwd, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("cannot expand ~: %w", err)
		}
		cwd = filepath.Join(home, cwd[1:])
	}
	if !filepath.IsAbs(cwd) {
		return "", fmt.Errorf("cwd %q must be an absolute path or start with ~", cwd)
	}
	// MkdirAll no-ops if cwd exists and errors on a non-dir, so it also is-dir-checks.
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		return "", fmt.Errorf("cwd %q: %w", cwd, err)
	}
	// Resolve symlinks: backends record the RESOLVED cwd in their logs (macOS
	// /tmp → /private/tmp), and Codex id discovery matches rollouts to cwd by
	// string equality — an unresolved alias here never matches, so the create
	// times out while the session runs on unbound.
	if resolved, err := filepath.EvalSymlinks(cwd); err == nil {
		cwd = resolved
	}
	return cwd, nil
}

// RouteNewSession starts a session like RouteToSession sends.
func (r *Router) RouteNewSession(o core.CreateOptions) (string, bool, error) {
	// Work tied to no project runs in the temp directory.
	if o.Cwd == "" {
		o.Cwd = os.TempDir()
	}
	inbox := r.routerInbox()
	if inbox == "" {
		id, err := r.StartSession(o)
		return id, false, err
	}
	id, err := r.CreateSessionRelayed(o, func(sessionID, reply string, err error) {
		r.queueRelay(inbox, sessionID, reply, err)
	})
	return id, err == nil, err
}

// CreateSessionRelayed starts a new session like CreateSession but returns as
// soon as the session id is known; the first assistant reply is collected in
// the background and handed to onDone (same contract as SendToSessionRelayed,
// including the drop on ceiling expiry with no response; onDone also receives
// the new session id so callers don't have to close over the not-yet-assigned
// return value). For Claude the id is pre-assigned so this returns almost
// immediately; for Codex it returns once the rollout file is discovered.
func (r *Router) CreateSessionRelayed(o core.CreateOptions, onDone func(sessionID, reply string, err error)) (string, error) {
	o, err := r.prepare(context.Background(), o)
	if err != nil {
		return "", err
	}

	waitCtx, cancel := context.WithTimeout(context.Background(), relayWaitCeiling)

	sessionID, ch, tok, err := r.beginNewSession(waitCtx, cancel, o)
	if err != nil {
		cancel()
		return "", err
	}

	go func() {
		reply := r.collectNewSessionText(sessionID, o.Backend, ch)
		expired := waitCtx.Err() != nil // before releaseSend, which cancels waitCtx
		r.releaseSend(sessionID, tok)
		if expired && reply == "" {
			// Same policy as SendToSessionRelayed: a ceiling-late "no
			// response" note is noise, and the transcript is the record.
			slog.Warn("relay collector expired with no response; dropping", "session", sessionID)
			return
		}
		onDone(sessionID, reply, nil)
	}()
	return sessionID, nil
}

// collectNewSessionText drains a new session's first-turn stream, forwarding
// every event to broker subscribers (raw + derived part/turn.prompt events, so a
// session-detail tab opened on the new id sees the live stream too) while
// accumulating the assistant text parts.
func (r *Router) collectNewSessionText(sessionID, backendName string, ch <-chan sender.StreamEvent) string {
	var buf strings.Builder
	format, err := r.transcriptForBackend(backendName)
	if err != nil {
		for range ch {
		}
		return ""
	}
	asm := format.NewAssembler()
	for ev := range ch {
		for _, p := range r.publishStream(sessionID, asm, ev, time.Time{}) {
			if p.Type == "text" {
				if buf.Len() > 0 {
					buf.WriteString("\n")
				}
				buf.WriteString(p.Content)
			}
		}
	}
	return buf.String()
}
