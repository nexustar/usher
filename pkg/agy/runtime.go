package agy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sort"
	"sync"
	"time"

	"github.com/nexustar/usher/pkg/acp"
	"github.com/nexustar/usher/pkg/backend"
	"github.com/nexustar/usher/pkg/core"
	"github.com/nexustar/usher/pkg/interaction"
)

var (
	// cancelGrace bounds the wait for a cancelled prompt's reply.
	cancelGrace = 5 * time.Second
	// settleGrace bounds the wait, after a turn's reply, for its last step
	// to reach the transcript.
	settleGrace = 2 * time.Second
	tailEvery   = 100 * time.Millisecond
	closeGrace  = 2 * time.Second
)

// Config option ids agy advertises.
const (
	optModel  = "model"
	optEffort = "thought_level"
	optMode   = "mode"
)

// Session modes usher switches between.
const (
	modeDefault = "default"
	modeAuto    = "auto"
)

// Runtime owns one `agy acp` process per live conversation. ACP drives the
// turn and streams its text; the transcript is the content source.
type Runtime struct {
	bin, root    string
	max          int
	models       Models
	index        *Index
	interactions *interaction.Manager
	logger       *slog.Logger

	mu           sync.Mutex
	workers      map[string]*worker
	systemPrompt func(string) string
	extraArgs    func(string) []string
	autoPause    time.Duration
	tier         string
	// usherTools is usher's own MCP server, registered on every open.
	usherTools []any
	usage      backend.UsageCache
	// switches wait for the session's next send.
	switches map[string]runtimeSwitch
	stop     chan struct{}
	stopOnce sync.Once
}

type runtimeSwitch struct{ model, effort string }

func NewRuntime(bin, root string, max int, models Models, index *Index, interactions *interaction.Manager, logger *slog.Logger) *Runtime {
	if max <= 0 {
		max = 8
	}
	if logger == nil {
		logger = slog.Default()
	}
	r := &Runtime{bin: bin, root: root, max: max, models: models, index: index, interactions: interactions,
		logger: logger.With("backend", "agy"), workers: map[string]*worker{}, switches: map[string]runtimeSwitch{},
		stop: make(chan struct{})}
	go r.reapLoop()
	return r
}

type worker struct {
	conn   *acp.Conn
	ready  chan struct{} // closed once conn is set
	id     string
	cwd    string
	path   string
	logger *slog.Logger

	// Guarded by Runtime.mu.
	busy      bool
	leases    int
	last      time.Time
	idleSince time.Time

	mu       sync.Mutex
	commands []backend.ComposerItem
	config   []acp.ConfigOption
	turn     *turn
	// asks ends the permission requests waiting on the user; replaced on
	// every cancel, since agy drops a cancelled turn's requests.
	asks       context.Context
	cancelAsks context.CancelFunc

	recvMu   sync.Mutex
	recv     chan<- acp.Update
	recvDone chan struct{}
}

func (w *worker) setConfig(opts []acp.ConfigOption) {
	if len(opts) == 0 {
		return
	}
	w.mu.Lock()
	w.config = opts
	w.mu.Unlock()
}

// runtime is the model and thinking level the session runs on now.
func (w *worker) runtime() core.SessionRuntime {
	w.mu.Lock()
	defer w.mu.Unlock()
	var rt core.SessionRuntime
	for _, o := range w.config {
		switch o.ID {
		case optModel:
			rt.Model = o.CurrentValue
		case optEffort:
			rt.Effort = o.CurrentValue
		}
	}
	return rt
}

func (w *worker) option(id string) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, o := range w.config {
		if o.ID == id {
			return o.CurrentValue
		}
	}
	return ""
}

func (w *worker) askContext() context.Context {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.asks
}

func (w *worker) dropAsks() {
	w.mu.Lock()
	w.cancelAsks()
	w.asks, w.cancelAsks = context.WithCancel(context.Background())
	w.mu.Unlock()
}

// attach routes session updates to ch until the returned func runs.
func (w *worker) attach(ch chan<- acp.Update) func() {
	done := make(chan struct{})
	w.recvMu.Lock()
	w.recv, w.recvDone = ch, done
	w.recvMu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			w.recvMu.Lock()
			if w.recvDone == done {
				w.recv, w.recvDone = nil, nil
			}
			w.recvMu.Unlock()
			close(done)
		})
	}
}

func (w *worker) deliver(u acp.Update) {
	w.recvMu.Lock()
	ch, done := w.recv, w.recvDone
	w.recvMu.Unlock()
	if ch == nil {
		return
	}
	select {
	case ch <- u:
	case <-done:
	}
}

// notify handles session/update. Updates outside a turn — history replay,
// a background wake-up — have no receiver and are dropped: the transcript
// carries what they said.
func (w *worker) notify(method string, params json.RawMessage) {
	if method != "session/update" {
		return
	}
	var n acp.SessionNotification
	if json.Unmarshal(params, &n) != nil {
		return
	}
	var u acp.Update
	if json.Unmarshal(n.Update, &u) != nil {
		return
	}
	switch u.SessionUpdate {
	case acp.UpdateAvailableCommands:
		items := make([]backend.ComposerItem, 0, len(u.AvailableCommands))
		for _, c := range u.AvailableCommands {
			if c.Name != "" {
				items = append(items, backend.ComposerItem{Name: c.Name, Kind: "command", Description: c.Description})
			}
		}
		w.mu.Lock()
		w.commands = items
		w.mu.Unlock()
		return
	case acp.UpdateConfigOptions:
		var opts struct {
			ConfigOptions []acp.ConfigOption `json:"configOptions"`
		}
		if json.Unmarshal(n.Update, &opts) == nil {
			w.setConfig(opts.ConfigOptions)
		}
		return
	}
	w.deliver(u)
}

// spawn starts `agy acp` in cwd and initializes it. The worker is not yet
// bound to a session.
func (r *Runtime) spawn(ctx context.Context, cwd string, extra []string) (*worker, error) {
	if cwd == "" {
		return nil, errors.New("agy: no working directory for the session")
	}
	w := &worker{ready: make(chan struct{}), cwd: cwd, last: time.Now(), logger: r.logger}
	w.asks, w.cancelAsks = context.WithCancel(context.Background())
	conn, err := acp.Start(r.bin, append([]string{"acp"}, extra...), cwd, acp.Handlers{
		Notify:  w.notify,
		Request: func(req acp.Request) { <-w.ready; r.handleRequest(w, req) },
	})
	if err != nil {
		return nil, err
	}
	w.conn = conn
	close(w.ready)
	go func() {
		<-conn.Done()
		w.mu.Lock()
		w.cancelAsks()
		w.mu.Unlock()
	}()
	if err := initialize(ctx, conn); err != nil {
		conn.Close(closeGrace)
		return nil, err
	}
	return w, nil
}

// SetUsherTools registers usher's MCP server (show_image) with every session
// opened from now on: exe is the usher binary, hookSock marks the session as
// usher-managed. ACP servers add to the user's own agy MCP servers, which
// stay reachable through agy's call_mcp_tool.
func (r *Runtime) SetUsherTools(exe, hookSock string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.usherTools = []any{map[string]any{
		"name": "usher", "command": exe, "args": []string{"mcp-stdio"},
		"env": []map[string]string{{"name": "USHER_HOOK_SOCK", "value": hookSock}},
	}}
}

func (r *Runtime) mcpServers() []any {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]any{}, r.usherTools...)
}

// open binds a fresh worker to conversation id, or to a new one when id is
// empty, and returns the id.
func (r *Runtime) open(ctx context.Context, w *worker, id, systemPrompt string) (string, error) {
	params := acp.NewSessionParams{SessionID: id, Cwd: w.cwd, MCPServers: r.mcpServers()}
	if systemPrompt != "" {
		params.Meta = map[string]any{"antigravity": map[string]any{"systemPrompt": map[string]any{"append": systemPrompt}}}
	}
	var res acp.SessionResult
	method := "session/resume"
	if id == "" {
		method = "session/new"
	}
	if err := w.conn.Call(ctx, method, params, &res); err != nil {
		return "", err
	}
	if id == "" {
		id = res.SessionID
	}
	if id == "" {
		return "", errors.New("agy session/new returned no session id")
	}
	w.id, w.path = id, TranscriptPath(r.root, id)
	w.logger = r.logger.With("session", id)
	w.setConfig(res.ConfigOptions)
	r.notePlan(res.Meta)
	if err := r.models.save(res.ConfigOptions); err != nil {
		w.logger.Debug("model catalog save failed", "err", err)
	}
	return id, nil
}

func (r *Runtime) Start(ctx context.Context, req backend.StartRequest) (string, <-chan backend.Event, error) {
	if req.Router {
		return "", nil, errors.New("agy cannot run usher's router session: usher has no way to limit its tools")
	}
	w, err := r.spawn(ctx, req.Cwd, req.ExtraArgs)
	if err != nil {
		return "", nil, err
	}
	r.logger.Info("spawn", "cwd", req.Cwd, "args", backend.RedactSpawnArgs(w.conn.Args()))
	id, err := r.open(ctx, w, "", req.AppendSystemPrompt)
	if err == nil {
		sw := runtimeSwitch{model: req.Model, effort: req.Effort}
		if sw.model == "default" {
			sw.model = ""
		}
		if sw.effort == "default" {
			sw.effort = ""
		}
		err = r.configure(ctx, w, sw)
	}
	if err != nil {
		w.conn.Close(closeGrace)
		return "", nil, err
	}
	r.index.Put(id, req.Cwd)
	w.leases = 1
	if err := r.add(id, w); err != nil {
		w.conn.Close(closeGrace)
		return "", nil, err
	}
	defer r.releaseWorker(w)
	// Recorded before the prompt so first-turn requests see it.
	if r.interactions != nil {
		r.interactions.SetApproval(id, req.Approval)
	}
	var ch <-chan backend.Event
	if err = r.applyMode(ctx, w); err == nil {
		ch, err = r.startTurn(ctx, w, req.Prompt, true)
	}
	if err != nil {
		r.drop(id, w)
		if r.interactions != nil {
			r.interactions.SetApproval(id, "")
		}
		return "", nil, err
	}
	return id, ch, nil
}

// warm returns id's live worker, leased, or resumes the conversation in a new one.
func (r *Runtime) warm(ctx context.Context, id, cwd string) (*worker, error) {
	if w := r.leaseWorkerIfLive(id); w != nil {
		return w, nil
	}
	if cwd == "" {
		var err error
		if cwd, err = r.cwdOf(ctx, id); err != nil {
			return nil, err
		}
	}
	w, err := r.spawn(ctx, cwd, r.argsFor(id))
	if err != nil {
		return nil, err
	}
	r.logger.Info("spawn", "session", id, "args", backend.RedactSpawnArgs(w.conn.Args()))
	if _, err := r.open(ctx, w, id, r.promptFor(id)); err != nil {
		w.conn.Close(closeGrace)
		return nil, err
	}
	r.restoreRuntime(ctx, w)
	w.leases = 1
	if err := r.add(id, w); err != nil {
		w.conn.Close(closeGrace)
		return nil, err
	}
	// Once registered, so a concurrent SetApproval cannot be missed. Failing
	// leaves agy asking, which is the safe side.
	if err := r.applyMode(ctx, w); err != nil {
		w.logger.Warn("restore mode after resume", "err", err)
	}
	return w, nil
}

// cwdOf is the working directory agy lists for id, "" when it lists none.
func (r *Runtime) cwdOf(ctx context.Context, id string) (string, error) {
	if e, ok := r.index.Get(id); ok && e.Cwd != "" {
		return e.Cwd, nil
	}
	if err := r.index.Refresh(ctx); err != nil {
		return "", err
	}
	e, _ := r.index.Get(id)
	return e.Cwd, nil
}

func (r *Runtime) Send(ctx context.Context, req backend.SendRequest) (<-chan backend.Event, error) {
	w, err := r.warm(ctx, req.SessionID, req.Cwd)
	if err != nil {
		return nil, err
	}
	defer r.releaseWorker(w)
	r.mu.Lock()
	sw, ok := r.switches[req.SessionID]
	delete(r.switches, req.SessionID)
	r.mu.Unlock()
	if ok {
		if err := r.configure(ctx, w, sw); err != nil {
			return nil, err
		}
	}
	return r.startTurn(ctx, w, req.Prompt, false)
}

// Resume brings a conversation's worker up without prompting it.
func (r *Runtime) Resume(ctx context.Context, req backend.ResumeRequest) error {
	w, err := r.warm(ctx, req.SessionID, req.Cwd)
	if err != nil {
		return err
	}
	r.releaseWorker(w)
	return nil
}

// restoreRuntime puts a resumed conversation back on the model and thinking
// level its last response used: agy resumes on its defaults.
func (r *Runtime) restoreRuntime(ctx context.Context, w *worker) {
	model, effort := lastModel(w.path)
	if model == "" {
		return
	}
	now := w.runtime()
	sw := runtimeSwitch{}
	if model != now.Model {
		sw.model = model
	}
	if effort != "" && effort != now.Effort {
		sw.effort = effort
	}
	if sw == (runtimeSwitch{}) {
		return
	}
	if err := r.configure(ctx, w, sw); err != nil {
		// The session still works, on agy's defaults.
		w.logger.Warn("restore model after resume", "err", err)
	}
}

// lastModel is the model and thinking level of the transcript's last
// response, read from its end.
func lastModel(path string) (model, effort string) {
	f, err := os.Open(path)
	if err != nil {
		return "", ""
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", ""
	}
	const window = 1 << 20
	off := max(0, info.Size()-window)
	buf := make([]byte, info.Size()-off)
	if _, err := f.ReadAt(buf, off); err != nil && err != io.EOF {
		return "", ""
	}
	lines := bytes.Split(buf, []byte{'\n'})
	for i := len(lines) - 1; i >= 0; i-- {
		var rec record
		if json.Unmarshal(lines[i], &rec) == nil && rec.Type == typeResponse && rec.Model != "" {
			return splitModel(rec.Model)
		}
	}
	return "", ""
}

// configure applies a model and thinking-level switch to a live worker.
func (r *Runtime) configure(ctx context.Context, w *worker, sw runtimeSwitch) error {
	for _, set := range []struct{ id, value string }{{optModel, sw.model}, {optEffort, sw.effort}} {
		if set.value == "" {
			continue
		}
		if err := w.setOption(ctx, set.id, set.value); err != nil {
			return err
		}
	}
	return nil
}

func (w *worker) setOption(ctx context.Context, id, value string) error {
	var res acp.SetConfigOptionResult
	if err := w.conn.Call(ctx, "session/set_config_option",
		acp.SetConfigOptionParams{SessionID: w.id, ConfigID: id, Value: value}, &res); err != nil {
		return fmt.Errorf("set %s: %w", id, err)
	}
	w.setConfig(res.ConfigOptions)
	return nil
}

// applyMode puts a live worker in its session's approval. Only auto is
// usher's to enter and leave: another mode the user's agy settings chose stays.
func (r *Runtime) applyMode(ctx context.Context, w *worker) error {
	if r.interactions == nil {
		return nil
	}
	auto := r.interactions.Approval(w.id) == core.ApprovalAuto
	if auto == (w.option(optMode) == modeAuto) {
		return nil
	}
	if auto {
		return w.setOption(ctx, optMode, modeAuto)
	}
	return w.setOption(ctx, optMode, modeDefault)
}

// turn is one usher turn. A steer sends another prompt into it, and agy then
// ends the earlier prompt at once: the turn lasts until the latest prompt's
// reply.
type turn struct {
	mu      sync.Mutex
	latest  int
	closed  bool
	replies chan promptReply
}

type promptReply struct {
	seq int
	res acp.PromptResult
	err error
}

// prompt sends text as prompt seq of t. Not under the turn's ctx: a
// cancelled prompt still replies, and that reply ends it.
func (w *worker) prompt(t *turn, seq int, text string) {
	go func() {
		var res acp.PromptResult
		err := w.conn.Call(context.Background(), "session/prompt",
			acp.PromptParams{SessionID: w.id, Prompt: []acp.ContentBlock{{Type: "text", Text: text}}}, &res)
		t.replies <- promptReply{seq, res, err}
	}()
}

var _ backend.Steerer = (*Runtime)(nil)

// Steer adds text to the running turn: agy reads it at its next step.
func (r *Runtime) Steer(_ context.Context, id, text string) error {
	r.mu.Lock()
	w := r.workers[id]
	r.mu.Unlock()
	if w == nil {
		return backend.ErrNotLive
	}
	w.mu.Lock()
	t := w.turn
	w.mu.Unlock()
	if t == nil {
		return errNoTurn
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return errNoTurn
	}
	t.latest++
	w.prompt(t, t.latest, text)
	return nil
}

func (r *Runtime) startTurn(ctx context.Context, w *worker, text string, fresh bool) (<-chan backend.Event, error) {
	r.mu.Lock()
	if w.busy {
		r.mu.Unlock()
		return nil, fmt.Errorf("agy session %s is busy", w.id)
	}
	w.busy, w.last = true, time.Now()
	r.mu.Unlock()
	var offset int64
	if info, err := os.Stat(w.path); err == nil {
		offset = info.Size()
	}
	updates := make(chan acp.Update, 256)
	detach := w.attach(updates)
	t := &turn{replies: make(chan promptReply, 64)}
	w.mu.Lock()
	w.turn = t
	w.mu.Unlock()
	w.prompt(t, 0, text)

	out := make(chan backend.Event, 128)
	go func() {
		defer close(out)
		defer detach()
		defer func() {
			w.mu.Lock()
			if w.turn == t {
				w.turn = nil
			}
			w.mu.Unlock()
			r.mu.Lock()
			w.busy, w.last = false, time.Now()
			r.mu.Unlock()
		}()
		emit := func(typ string, v any) {
			raw, _ := json.Marshal(v)
			out <- backend.Event{Type: typ, Raw: raw}
		}
		emit(backend.EventTurnStarted, backend.ProcessStartedPayload{Cwd: w.cwd, Fresh: fresh})
		var last []byte
		quota := false
		tail := func() {
			lines, err := tailTranscript(w.path, &offset, out)
			if err != nil {
				w.logger.Warn("transcript tail", "err", err)
			}
			for _, line := range lines {
				var rec record
				if json.Unmarshal(line, &rec) == nil && rec.Type == typeError && !retried(rec) && quotaError(rec.Error) {
					quota = true
				}
				last = line
			}
		}
		ticker := time.NewTicker(tailEvery)
		defer ticker.Stop()
		done := ctx.Done()
		var grace <-chan time.Time
		cancelled := false
		for {
			select {
			case <-done:
				cancelled, done = true, nil
				w.dropAsks()
				if err := w.conn.Notify("session/cancel", acp.CancelParams{SessionID: w.id}); err != nil {
					w.logger.Warn("cancel", "err", err)
				}
				timer := time.NewTimer(cancelGrace)
				defer timer.Stop()
				grace = timer.C
			case <-grace:
				w.logger.Warn("cancelled turn finalized without a reply")
				tail()
				emit(backend.EventTurnFailed, backend.ErrorPayload{Message: backend.AbortedTurnMessage})
				emit(backend.EventTurnEnded, map[string]string{})
				return
			case <-ticker.C:
				tail()
			case u := <-updates:
				switch u.SessionUpdate {
				case acp.UpdateAgentMessageChunk:
					if t := acp.TextOf(u.Content); t != "" {
						emit(backend.EventTurnDelta, backend.PartDeltaPayload{Delta: t})
					}
				case acp.UpdateAgentThoughtChunk:
					emit(backend.EventTurnStatus, backend.TurnStatusPayload{Status: "thinking"})
				case acp.UpdateUsage:
					if u.Size > 0 {
						emit(backend.EventRuntime, core.SessionRuntime{ContextTokens: u.Used, ContextWindow: u.Size})
					}
				}
			case <-w.conn.Done():
				tail()
				emit(backend.EventTurnFailed, backend.ErrorPayload{Message: "agy ACP process exited before the turn ended"})
				emit(backend.EventTurnEnded, map[string]string{"reason": "rpc_exit"})
				return
			case rep := <-t.replies:
				t.mu.Lock()
				superseded := rep.seq != t.latest
				t.closed = !superseded
				t.mu.Unlock()
				if superseded {
					continue
				}
				// agy may reply before it has logged the turn's last step.
				deadline := time.Now().Add(settleGrace)
				for tail(); rep.err == nil && !cancelled && !turnEnded(last) && time.Now().Before(deadline); tail() {
					time.Sleep(tailEvery)
				}
				if quota || (rep.err != nil && quotaError(rep.err.Error())) {
					if at := r.limitReset(ctx); !at.IsZero() {
						emit(backend.EventTurnLimited, backend.UsageLimitPayload{ResetsAt: at.Unix()})
					}
				}
				switch {
				case rep.err != nil:
					emit(backend.EventTurnFailed, backend.ErrorPayload{Message: rep.err.Error()})
				case cancelled || rep.res.StopReason == acp.StopCancelled:
					emit(backend.EventTurnFailed, backend.ErrorPayload{Message: backend.AbortedTurnMessage})
				case rep.res.StopReason == acp.StopMaxTokens:
					emit(backend.EventTurnFailed, backend.ErrorPayload{Message: "agy stopped: the response hit its token limit"})
				case rep.res.StopReason == acp.StopRefusal:
					emit(backend.EventTurnFailed, backend.ErrorPayload{Message: "agy stopped: the model refused"})
				}
				if rt := w.runtime(); rt != (core.SessionRuntime{}) {
					emit(backend.EventRuntime, rt)
				}
				r.index.Stale()
				emit(backend.EventTurnEnded, map[string]string{})
				return
			}
		}
	}()
	return out, nil
}

// tailTranscript emits the complete records appended since offset and
// returns them. agy writes created_at; the router reads a record's time from
// "timestamp", so it is copied there.
func tailTranscript(path string, offset *int64, out chan<- backend.Event) ([][]byte, error) {
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if *offset > info.Size() {
		*offset = 0
	}
	if _, err := f.Seek(*offset, io.SeekStart); err != nil {
		return nil, err
	}
	chunk, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}
	end := bytes.LastIndexByte(chunk, '\n')
	if end < 0 {
		return nil, nil
	}
	var lines [][]byte
	for _, line := range bytes.Split(chunk[:end], []byte{'\n'}) {
		line = bytes.TrimSpace(line)
		var head struct {
			Type      string `json:"type"`
			CreatedAt string `json:"created_at"`
		}
		if json.Unmarshal(line, &head) != nil || head.Type == "" {
			continue
		}
		raw := append(json.RawMessage(nil), line...)
		if head.CreatedAt != "" && len(line) > 2 {
			ts, _ := json.Marshal(head.CreatedAt)
			raw = append(append(append([]byte(`{"timestamp":`), ts...), ','), line[1:]...)
		}
		out <- backend.Event{Type: head.Type, Raw: raw}
		lines = append(lines, line)
	}
	*offset += int64(end + 1)
	return lines, nil
}

// handleRequest answers what agy asks the client. Permission requests go to
// the user; usher implements no fs or terminal methods.
func (r *Runtime) handleRequest(w *worker, req acp.Request) {
	if req.Method != "session/request_permission" {
		_ = w.conn.ReplyError(req.ID, acp.CodeMethodNotFound, "method not found: "+req.Method)
		return
	}
	var p acp.RequestPermissionParams
	if err := json.Unmarshal(req.Params, &p); err != nil || r.interactions == nil {
		_ = w.conn.Reply(req.ID, acp.Cancelled())
		return
	}
	decision, err := r.interactions.Submit(w.askContext(), permissionRequest(p, w.cwd))
	result := acp.Cancelled()
	if err == nil {
		result = permissionAnswer(p.Options, decision)
	}
	if err := w.conn.Reply(req.ID, result); err != nil {
		w.logger.Warn("permission reply", "err", err)
	}
}

// permissionRequest maps an ACP permission request onto an interaction.
// agy asks questions in the transcript instead (ask_question), so every
// request here is allow or deny.
func permissionRequest(p acp.RequestPermissionParams, cwd string) interaction.Request {
	tc := p.ToolCall
	always := false
	for _, o := range p.Options {
		always = always || o.Kind == acp.AllowAlways
	}
	name, args := tc.Name, tc.Args
	if name == "" {
		name = tc.Kind
	}
	if len(args) == 0 {
		args = tc.RawInput
	}
	input := json.RawMessage(args)
	if !json.Valid(input) {
		input = json.RawMessage(`{}`)
	}
	preview := toolPart(name, args)
	if preview.ToolTarget == "" {
		preview.ToolTarget = tc.Title
	}
	var sandbox struct{ BypassSandbox bool }
	reason := ""
	if json.Unmarshal(input, &sandbox) == nil && sandbox.BypassSandbox {
		reason = "Runs outside agy's sandbox."
	}
	return interaction.Request{SessionID: p.SessionID, ToolUseID: tc.ToolCallID, Kind: interaction.KindPermission,
		ToolName: name, ToolInput: input, Cwd: cwd, Preview: &preview, Reason: reason, AllowAlways: always}
}

func permissionAnswer(opts []acp.PermissionOption, d interaction.Response) acp.PermissionResult {
	want := []string{acp.RejectOnce, acp.RejectAlways}
	if d.Behavior == "allow" {
		want = []string{acp.AllowOnce, acp.AllowAlways}
		if d.Scope == "always" {
			want = []string{acp.AllowAlways, acp.AllowOnce}
		}
	}
	for _, kind := range want {
		for _, o := range opts {
			if o.Kind == kind {
				return acp.Selected(o.OptionID)
			}
		}
	}
	return acp.Cancelled()
}

var _ backend.Approver = (*Runtime)(nil)

// Approvals: agy asks through ACP, which usher either shows or allows; in
// auto agy reviews calls itself and asks only about the rest.
func (r *Runtime) Approvals() []string {
	return []string{core.ApprovalAsk, core.ApprovalAuto, core.ApprovalFull}
}

// SetApproval applies a recorded approval to a live worker; a cold one starts
// in it.
func (r *Runtime) SetApproval(ctx context.Context, id, _ string) error {
	r.mu.Lock()
	w := r.workers[id]
	r.mu.Unlock()
	if w == nil {
		return nil
	}
	return r.applyMode(ctx, w)
}

var _ backend.RuntimeSetter = (*Runtime)(nil)

// SetRuntime switches the model and thinking level from the session's next send.
func (r *Runtime) SetRuntime(_ context.Context, id, _, model, effort string) error {
	if effort == "default" {
		return errors.New("agy has no default thinking level to return to: pick a level")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	sw := r.switches[id]
	if model != "" {
		sw.model = model
	}
	if effort != "" {
		sw.effort = effort
	}
	r.switches[id] = sw
	return nil
}

var _ backend.ComposerProvider = (*Runtime)(nil)

// ComposerItems lists a live worker's commands; a cold one is not started
// for a completion.
func (r *Runtime) ComposerItems(_ context.Context, id, _ string) (backend.ComposerCatalog, error) {
	r.mu.Lock()
	w := r.workers[id]
	r.mu.Unlock()
	if w == nil {
		return backend.ComposerCatalog{}, nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.commands == nil {
		return backend.ComposerCatalog{}, nil
	}
	return backend.ComposerCatalog{Items: append([]backend.ComposerItem(nil), w.commands...), Available: true}, nil
}

var _ backend.SystemPrompter = (*Runtime)(nil)

func (r *Runtime) SetSystemPromptLookup(lookup func(string) string) {
	r.mu.Lock()
	r.systemPrompt = lookup
	r.mu.Unlock()
}

func (r *Runtime) promptFor(id string) string {
	r.mu.Lock()
	lookup := r.systemPrompt
	r.mu.Unlock()
	if lookup == nil {
		return ""
	}
	return lookup(id)
}

var _ backend.ExtraArgser = (*Runtime)(nil)

func (r *Runtime) SetExtraArgsLookup(lookup func(string) []string) {
	r.mu.Lock()
	r.extraArgs = lookup
	r.mu.Unlock()
}

func (r *Runtime) argsFor(id string) []string {
	r.mu.Lock()
	lookup := r.extraArgs
	r.mu.Unlock()
	if lookup == nil {
		return nil
	}
	return lookup(id)
}

// SetAutoPause stops a worker once it has held nothing for d; zero keeps
// workers until evicted.
func (r *Runtime) SetAutoPause(d time.Duration) {
	r.mu.Lock()
	r.autoPause = d
	r.mu.Unlock()
}

func (r *Runtime) reapLoop() {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-r.stop:
			return
		case now := <-t.C:
			r.mu.Lock()
			after := r.autoPause
			r.mu.Unlock()
			if after > 0 {
				r.reapIdle(now, after)
			}
		}
	}
}

func (r *Runtime) reapIdle(now time.Time, after time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for id, w := range r.workers {
		if w.busy || w.leases > 0 {
			w.idleSince = time.Time{}
			continue
		}
		if w.idleSince.IsZero() {
			w.idleSince = now
		}
		since := w.idleSince
		if w.last.After(since) {
			since = w.last
		}
		if now.Sub(since) < after {
			continue
		}
		delete(r.workers, id)
		go w.conn.Close(closeGrace)
		r.logger.Info("worker auto-paused", "session", id)
	}
}

func (r *Runtime) leaseWorkerIfLive(id string) *worker {
	r.mu.Lock()
	defer r.mu.Unlock()
	w := r.workers[id]
	if w != nil {
		w.leases++
		w.last = time.Now()
	}
	return w
}

func (r *Runtime) releaseWorker(w *worker) {
	r.mu.Lock()
	w.leases--
	w.last = time.Now()
	r.mu.Unlock()
}

// add registers w as id's worker, evicting the least recently used idle one
// when at capacity, and drops it once its process exits.
func (r *Runtime) add(id string, w *worker) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.workers[id] != nil {
		return fmt.Errorf("agy session %s already live", id)
	}
	if len(r.workers) >= r.max {
		var victimID string
		var victim *worker
		for k, x := range r.workers {
			if x.busy || x.leases > 0 {
				continue
			}
			if victim == nil || x.last.Before(victim.last) {
				victimID, victim = k, x
			}
		}
		if victim == nil {
			return fmt.Errorf("maximum live agy sessions (%d) are all busy", r.max)
		}
		delete(r.workers, victimID)
		go victim.conn.Close(closeGrace)
		r.logger.Info("worker evicted", "session", victimID, "for", id)
	}
	r.workers[id] = w
	go func() {
		<-w.conn.Done()
		r.mu.Lock()
		if r.workers[id] == w {
			delete(r.workers, id)
		}
		r.mu.Unlock()
	}()
	return nil
}

func (r *Runtime) drop(id string, w *worker) {
	r.mu.Lock()
	if r.workers[id] == w {
		delete(r.workers, id)
	}
	r.mu.Unlock()
	w.conn.Close(closeGrace)
}

func (r *Runtime) Has(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.workers[id] != nil
}

func (r *Runtime) LiveSessions() []backend.LiveSession {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]backend.LiveSession, 0, len(r.workers))
	for id, w := range r.workers {
		out = append(out, backend.LiveSession{ID: id, Running: w.busy})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func (r *Runtime) Interrupt(id string) error {
	r.mu.Lock()
	w := r.workers[id]
	r.mu.Unlock()
	if w == nil {
		return nil
	}
	w.dropAsks()
	return w.conn.Notify("session/cancel", acp.CancelParams{SessionID: id})
}

func (r *Runtime) Kill(id string) error {
	r.mu.Lock()
	w := r.workers[id]
	delete(r.workers, id)
	r.mu.Unlock()
	if w != nil {
		w.conn.Close(closeGrace)
	}
	return nil
}

func (r *Runtime) Shutdown() {
	r.stopOnce.Do(func() { close(r.stop) })
	r.mu.Lock()
	ws := r.workers
	r.workers = map[string]*worker{}
	r.mu.Unlock()
	var wg sync.WaitGroup
	for _, w := range ws {
		wg.Add(1)
		go func() { defer wg.Done(); w.conn.Close(closeGrace) }()
	}
	wg.Wait()
}
