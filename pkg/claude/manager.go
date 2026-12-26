// Package claude manages long-running Claude Code stream-json children.
package claude

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nexustar/usher/pkg/backend"
	"github.com/nexustar/usher/pkg/claude/jsonl"
	"github.com/nexustar/usher/pkg/core"
	"github.com/nexustar/usher/pkg/interaction"
	"github.com/nexustar/usher/pkg/procutil"
)

type Result struct {
	IsError       bool
	Subtype       string
	Error         string
	Model         string
	ContextWindow int64
	// LimitResetsAt is set when the usage limit refused the turn: when it
	// resets, in Unix seconds.
	LimitResetsAt int64
}

// Delta is ephemeral protocol output used for live preview. Session JSONL
// remains the canonical transcript.
type Delta struct {
	Text  string
	Retry string
}

type turnRequest struct {
	done    chan Result
	deltas  chan Delta
	model   string
	uuid    string
	started bool
	foreign bool    // Claude's own command (cron, /loop); nothing waits on it
	runtime *Result // metadata from result; lifecycle still owns completion
	limit   int64   // usage-limit reset that refused this turn, Unix seconds
}

// finish closes deltas before done, so a receiver of done may safely abandon
// deltas. Unread tail deltas are superseded by the canonical transcript.
func (r *turnRequest) finish(res Result) {
	close(r.deltas)
	r.done <- res
	close(r.done)
}

// process is both the stream client and the manager's bookkeeping record, so
// mu — not Manager.mu — guards every mutable field below it, including the
// leases and lastUsed the eviction scan consults. Manager.mu only guards the
// process map. Read those fields inside mu even while holding Manager.mu.
type process struct {
	id            string
	cmd           *exec.Cmd
	in            io.WriteCloser
	cwd           string
	logger        *slog.Logger
	mu            sync.Mutex
	turns         []*turnRequest // FIFO in Claude's drain order; head is the turn producing output
	controls      map[string]context.CancelFunc
	controlWait   map[string]chan controlResult
	commands      []Command
	commandsReady bool
	initSeen      bool // system/init arrived; plugins and pluginErrors are set
	plugins       []backend.Plugin
	pluginErrors  []string
	initDone      chan struct{}
	initErr       error
	leases        int
	lastUsed      time.Time
	stopping      bool
	done          chan struct{}
	tasks         map[string]struct{} // delegated agent tasks in flight, by task_id
	shells        map[string]struct{} // every other background task, by task_id
	idleSince     time.Time           // when the reaper first found nothing held
	rejectedUntil int64               // resetsAt of the last rejected rate_limit_event
}

// With mu.
func (p *process) running() bool { return len(p.turns) > 0 }

// With mu.
func (p *process) activity() core.Activity { return core.Activity{Agents: len(p.tasks)} }

// busy is the eviction guard for what the process reports; Manager.scheduled
// covers the transcript. With mu.
func (p *process) busy() bool {
	return p.running() || p.leases > 0 || p.activity().Pins() || len(p.shells) > 0
}

// With mu.
func (p *process) describeBusy() string {
	foreign := 0
	for _, req := range p.turns {
		if req.foreign {
			foreign++
		}
	}
	return fmt.Sprintf("%s turns=%d foreign=%d leases=%d tasks=%d idle=%s",
		p.id, len(p.turns), foreign, p.leases, len(p.tasks), time.Since(p.lastUsed).Round(time.Second))
}

// Mirrors the Agent SDK's task tracking, which leaves shells out of what it
// waits on. Either terminal frame can be the only one sent.
var (
	deferringTaskTypes   = map[string]bool{"local_agent": true, "local_workflow": true}
	terminalTaskStatuses = map[string]bool{"completed": true, "failed": true, "stopped": true, "killed": true}
)

func trackTask(p *process, subtype, taskID, taskType, patchStatus string) {
	if taskID == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	switch subtype {
	case "task_started":
		if deferringTaskTypes[taskType] {
			if p.tasks == nil {
				p.tasks = map[string]struct{}{}
			}
			p.tasks[taskID] = struct{}{}
		} else {
			if p.shells == nil {
				p.shells = map[string]struct{}{}
			}
			p.shells[taskID] = struct{}{}
		}
	case "task_notification":
		delete(p.tasks, taskID)
		delete(p.shells, taskID)
	case "task_updated":
		if terminalTaskStatuses[patchStatus] {
			delete(p.tasks, taskID)
			delete(p.shells, taskID)
		}
	}
}

// interruptGrace is how long a turn stays queued after an unanswered interrupt.
var interruptGrace = 30 * time.Second

// controlResult carries a control response back to its waiting request. Most
// subtypes answer with an empty payload.
type controlResult struct {
	payload json.RawMessage
	err     error
}

// Command is one slash command reported by Claude Code's system/init event.
type Command struct {
	Name string
	Kind string
}

type Manager struct {
	bin          string
	settings     string
	mcpArgs      []string
	routerArgs   []string
	hookSock     string
	maxLive      int
	logger       *slog.Logger
	interactions *interaction.Manager
	// scheduled reports whether a session's transcript holds loop timers or a
	// pending wake (see jsonl.activityScan). Called with mu held: it must not
	// re-enter the Manager.
	scheduled func(id string) bool
	autoPause time.Duration
	stop      chan struct{}
	stopOnce  sync.Once
	mu        sync.Mutex
	processes map[string]*process
	routerID  string
	// runtimes are the switches made since spawn, told again on every respawn.
	// --resume without --model takes the model of the transcript's last
	// assistant message, so a model switch needs this only until a turn runs
	// under it; effort is not recorded and falls back to the model's default.
	runtimes map[string]Runtime
	usage    backend.UsageCache
	login    backend.LoginRunner
	// onTurn hears a turn Claude started on its own (running) and a worker
	// left with no turn (idle). Set once before any process starts.
	onTurn func(id string, running bool)
}

// SetTurnHook registers the backend.TurnWatcher callback.
func (m *Manager) SetTurnHook(f func(id string, running bool)) { m.onTurn = f }

// turnHook calls onTurn. Called from the goroutine that saw the change, with
// no lock held, so a start and the idle after it arrive in order.
func (m *Manager) turnHook(p *process, running bool) {
	if m.onTurn != nil {
		m.onTurn(p.id, running)
	}
}

// Busy reports whether id's worker is mid-turn, usher's or its own.
func (m *Manager) Busy(id string) bool {
	m.mu.Lock()
	p := m.processes[id]
	m.mu.Unlock()
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.running()
}

// noteUnframedTurn tracks a turn that started with no lifecycle frame: Claude
// answering a task notification. Every turn opens with system/init, and a
// framed one has already reported started by then.
func (m *Manager) noteUnframedTurn(p *process) {
	p.mu.Lock()
	if slices.ContainsFunc(p.turns, func(r *turnRequest) bool { return r.started }) {
		p.mu.Unlock()
		return
	}
	p.turns = slices.Insert(p.turns, 0, &turnRequest{started: true, foreign: true})
	p.lastUsed = time.Now()
	p.mu.Unlock()
	m.turnHook(p, true)
}

// idled reports a removed turn that left p with none, whoever started it: an
// usher turn cancelled from the router has nothing else left to wake its
// queue. Called without p.mu.
func (m *Manager) idled(p *process, left int) {
	if left == 0 {
		m.turnHook(p, false)
	}
}

// Runtime is a model and effort switched to after a session started.
type Runtime struct {
	Model  string
	Effort string
}

// SetAutoPause stops a process once it has held nothing for d; zero keeps
// processes until evicted.
func (m *Manager) SetAutoPause(d time.Duration) {
	m.mu.Lock()
	m.autoPause = d
	m.mu.Unlock()
}

func (m *Manager) reapLoop() {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-m.stop:
			return
		case now := <-t.C:
			m.mu.Lock()
			after := m.autoPause
			m.mu.Unlock()
			if after > 0 {
				m.reapIdle(now, after)
			}
		}
	}
}

// reapIdle stops processes that have held nothing for after.
func (m *Manager) reapIdle(now time.Time, after time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, p := range m.processes {
		scheduled := m.scheduled != nil && m.scheduled(id)
		p.mu.Lock()
		if p.busy() || scheduled {
			p.idleSince = time.Time{}
			p.mu.Unlock()
			continue
		}
		if p.idleSince.IsZero() {
			p.idleSince = now
		}
		since := p.idleSince
		if p.lastUsed.After(since) {
			since = p.lastUsed
		}
		p.mu.Unlock()
		if now.Sub(since) < after {
			continue
		}
		delete(m.processes, id)
		go stop(p)
		m.logger.Info("worker auto-paused", "session", id)
	}
}

func (m *Manager) SetScheduled(f func(id string) bool) {
	m.mu.Lock()
	m.scheduled = f
	m.mu.Unlock()
}

func New(bin, settings, hookSock string, mcpArgs []string, maxLive int, interactions *interaction.Manager, logger *slog.Logger) *Manager {
	if logger == nil {
		logger = slog.Default()
	}
	if maxLive <= 0 {
		maxLive = 8
	}
	m := &Manager{bin: bin, settings: settings, hookSock: hookSock, mcpArgs: append([]string(nil), mcpArgs...), maxLive: maxLive, interactions: interactions, logger: logger, processes: map[string]*process{}, runtimes: map[string]Runtime{}, stop: make(chan struct{})}
	go m.reapLoop()
	return m
}

// SetRouterArgs supplies the spawn arguments that replace mcpArgs for usher's
// router session.
func (m *Manager) SetRouterArgs(args []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.routerArgs = append([]string(nil), args...)
}

// SetRouterSession designates id as usher's router session; the previous one
// spawns as an ordinary session from its next cold start.
func (m *Manager) SetRouterSession(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.routerID = id
}

// spawnArgs returns the MCP arguments for id, held under m.mu by the caller.
func (m *Manager) spawnArgs(id string) []string {
	if id != "" && id == m.routerID && len(m.routerArgs) > 0 {
		return m.routerArgs
	}
	return m.mcpArgs
}

// ensureProcess resolves id's live process, spawning a cold one when needed.
// appendSystemPrompt and extraArgs only reach a spawn — a live process keeps
// what it started with. With lease, the process is pinned against eviction while a
// send preflight runs: the lease is taken under the same lock that resolves
// the process, so there is no window where a caller holds a process that
// another spawn may already have evicted. A successful send becomes
// eviction-safe through its queued turn before the lease is released.
func (m *Manager) ensureProcess(ctx context.Context, id, cwd, model, appendSystemPrompt string, extraArgs []string, resume, lease bool) (*process, bool, error) {
	m.mu.Lock()
	if p := m.processes[id]; p != nil {
		p.mu.Lock()
		if lease {
			p.leases++
		}
		p.lastUsed = time.Now()
		p.mu.Unlock()
		m.mu.Unlock()
		if err := waitForInitialization(ctx, p); err != nil {
			if lease {
				releaseProcess(p)
			}
			return nil, false, err
		}
		return p, false, nil
	}
	if len(m.processes) >= m.maxLive {
		var victim *process
		var victimLastUsed time.Time
		var busyWorkers []string
		for _, p := range m.processes {
			// Sample both fields in one critical section: m.mu does not cover
			// process state, and readLoop writes lastUsed on every result line.
			p.mu.Lock()
			busy := p.busy()
			lastUsed := p.lastUsed
			if busy {
				busyWorkers = append(busyWorkers, p.describeBusy())
			}
			p.mu.Unlock()
			if !busy && m.scheduled != nil && m.scheduled(p.id) {
				busy = true
				busyWorkers = append(busyWorkers, p.id+" scheduled")
			}
			if !busy && (victim == nil || lastUsed.Before(victimLastUsed)) {
				victim, victimLastUsed = p, lastUsed
			}
		}
		if victim != nil {
			delete(m.processes, victim.id)
			go stop(victim)
			m.logger.Info("worker evicted", "session", victim.id, "for", id)
		} else {
			m.mu.Unlock()
			m.logger.Warn("no evictable worker", "for", id, "busy", busyWorkers)
			return nil, false, fmt.Errorf("maximum live Claude sessions (%d) are all busy", m.maxLive)
		}
	}
	args := []string{"-p", "--input-format", "stream-json", "--output-format", "stream-json", "--include-partial-messages", "--verbose"}
	if m.interactions != nil {
		args = append(args, "--permission-prompt-tool", "stdio")
	}
	if resume {
		args = append(args, "--resume", id)
	} else {
		args = append(args, "--session-id", id)
	}
	if model != "" {
		args = append(args, "--model", model)
	}
	if appendSystemPrompt != "" {
		args = append(args, "--append-system-prompt", appendSystemPrompt)
	}
	if m.settings != "" {
		args = append(args, "--settings", m.settings)
	}
	args = append(args, m.spawnArgs(id)...)
	// Last, so a repeated flag from the session's agent profile wins.
	args = append(args, extraArgs...)
	if m.interactions != nil {
		args = append(args, "--permission-mode", claudeMode(m.interactions.Approval(id)))
	}
	// Except over a switch made since, which is newer than the profile.
	if rt := m.runtimes[id]; rt.Model != "" || rt.Effort != "" {
		if rt.Model != "" {
			args = append(args, "--model", rt.Model)
		}
		if rt.Effort != "" {
			args = append(args, "--effort", rt.Effort)
		}
	}
	cmd := exec.CommandContext(context.Background(), m.bin, args...)
	procutil.ConfigureGroup(cmd)
	cmd.Dir = cwd
	cmd.Env = scrubEnv(m.hookSock)
	in, err := cmd.StdinPipe()
	if err != nil {
		m.mu.Unlock()
		return nil, false, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		m.mu.Unlock()
		return nil, false, err
	}
	cmd.Stderr = os.Stderr
	if err = cmd.Start(); err != nil {
		m.mu.Unlock()
		return nil, false, err
	}
	p := &process{
		id: id, cmd: cmd, in: in, cwd: cwd, logger: m.logger.With("session", id),
		controls: map[string]context.CancelFunc{}, controlWait: map[string]chan controlResult{},
		initDone: make(chan struct{}), lastUsed: time.Now(), done: make(chan struct{}),
	}
	if lease {
		p.leases = 1
	}
	m.processes[id] = p
	m.mu.Unlock()
	p.logger.Info("spawn", "args", backend.RedactSpawnArgs(cmd.Args))
	go m.readLoop(p, out)
	go func() { err := cmd.Wait(); m.died(p, err) }()
	err = m.initializeProcess(ctx, p)
	p.mu.Lock()
	p.initErr = err
	close(p.initDone)
	p.mu.Unlock()
	if err != nil {
		m.mu.Lock()
		if m.processes[id] == p {
			delete(m.processes, id)
		}
		m.mu.Unlock()
		stop(p)
		return nil, false, err
	}
	return p, true, nil
}

func waitForInitialization(ctx context.Context, p *process) error {
	// Injected process records are already initialized.
	if p.initDone == nil {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-p.done:
		return errors.New("claude process exited during initialization")
	case <-p.initDone:
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.initErr
	}
}

func (m *Manager) initializeProcess(ctx context.Context, p *process) error {
	request := map[string]any{"subtype": "initialize", "hooks": nil}
	if m.interactions != nil {
		// Auto mode otherwise refuses calls its safety check cannot reach.
		request["askWhenAutoModeCannotCheck"] = true
	}
	if _, err := m.controlRequest(ctx, p, request); err != nil {
		return err
	}
	_, err := waitForCommands(ctx, p)
	return err
}

func (m *Manager) controlRequest(ctx context.Context, p *process, request map[string]any) (json.RawMessage, error) {
	requestID := fmt.Sprintf("usher-ctl-%d", time.Now().UnixNano())
	result := make(chan controlResult, 1)
	p.mu.Lock()
	p.controlWait[requestID] = result
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		delete(p.controlWait, requestID)
		p.mu.Unlock()
	}()
	if err := write(p, map[string]any{
		"type": "control_request", "request_id": requestID, "request": request,
	}); err != nil {
		return nil, err
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-p.done:
		return nil, errors.New("claude process exited during control request")
	case res := <-result:
		return res.payload, res.err
	}
}

type Settings struct {
	Model  string
	Effort string
}

// Settings reports what a live process resolved for this session. It is the
// only reading of effort — Claude writes it to neither the transcript nor any
// event — and reports none for a model that does not support it.
func (m *Manager) Settings(ctx context.Context, id string) (Settings, error) {
	m.mu.Lock()
	p := m.processes[id]
	m.mu.Unlock()
	if p == nil {
		return Settings{}, fmt.Errorf("claude session %s has no live process", id)
	}
	raw, err := m.controlRequest(ctx, p, map[string]any{"subtype": "get_settings"})
	if err != nil {
		return Settings{}, err
	}
	var payload struct {
		Applied struct {
			Model  string `json:"model"`
			Effort string `json:"effort"`
		} `json:"applied"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return Settings{}, err
	}
	return Settings{Model: payload.Applied.Model, Effort: payload.Applied.Effort}, nil
}

// SetRuntime switches id's model and effort; empty keeps the current one. A
// live process changes from its next request, and every later spawn starts
// with the switch.
func (m *Manager) SetRuntime(ctx context.Context, id, model, effort string) error {
	m.mu.Lock()
	p := m.processes[id]
	m.mu.Unlock()
	if p != nil {
		if err := waitForInitialization(ctx, p); err != nil {
			return err
		}
		if model != "" {
			if _, err := m.controlRequest(ctx, p, map[string]any{"subtype": "set_model", "model": model}); err != nil {
				return fmt.Errorf("set model: %w", err)
			}
		}
		if effort != "" {
			// null falls back to the model's default, as a spawn without
			// --effort does.
			var level any = effort
			if effort == "default" {
				level = nil
			}
			if _, err := m.controlRequest(ctx, p, map[string]any{
				"subtype": "apply_flag_settings", "settings": map[string]any{"effortLevel": level},
			}); err != nil {
				return fmt.Errorf("set effort: %w", err)
			}
		}
	}
	m.mu.Lock()
	rt := m.runtimes[id]
	if model != "" {
		rt.Model = model
	}
	switch effort {
	case "":
	case "default":
		rt.Effort = ""
	default:
		rt.Effort = effort
	}
	m.runtimes[id] = rt
	m.mu.Unlock()
	return nil
}

// SetApproval applies approval to a live process; a cold one spawns with it.
func (m *Manager) SetApproval(ctx context.Context, id, approval string) error {
	m.mu.Lock()
	p := m.processes[id]
	m.mu.Unlock()
	if p == nil {
		return nil
	}
	if err := waitForInitialization(ctx, p); err != nil {
		return err
	}
	_, err := m.controlRequest(ctx, p, map[string]any{"subtype": "set_permission_mode", "mode": claudeMode(approval)})
	return err
}

// claudeMode is Claude's permission mode for an approval. Full rides on
// default: bypassPermissions cannot be entered after spawn.
func claudeMode(approval string) string {
	if approval == core.ApprovalAuto {
		return "auto"
	}
	return "default"
}

// observeFallback keeps a model switched to earlier from undoing a refusal
// fallback at the next spawn.
func (m *Manager) observeFallback(p *process, from, to, category string) {
	p.logger.Info("model fell back after a refusal", "from", from, "to", to, "category", category)
	if to == "" {
		return
	}
	m.mu.Lock()
	if rt := m.runtimes[p.id]; rt.Model != "" {
		rt.Model = to
		m.runtimes[p.id] = rt
	}
	m.mu.Unlock()
}

// observeMode records the approval of a mode Claude reports switching to,
// unless the session's approval already means it. A mode with no approval,
// such as plan, leaves it alone.
func (m *Manager) observeMode(id, reported string) {
	if m.interactions == nil || reported == "" || claudeMode(m.interactions.Approval(id)) == reported {
		return
	}
	var approval string
	switch reported {
	case "default", "manual":
		approval = core.ApprovalAsk
	case "auto":
		approval = core.ApprovalAuto
	default:
		return
	}
	m.interactions.SetApproval(id, approval)
}

func scrubEnv(hookSock string) []string {
	out := make([]string, 0, len(os.Environ())+1)
	for _, e := range os.Environ() {
		name := e
		for i, c := range e {
			if c == '=' {
				name = e[:i]
				break
			}
		}
		if len(name) >= 6 && name[:6] == "CLAUDE" {
			continue
		}
		out = append(out, e)
	}
	if hookSock != "" {
		out = append(out, "USHER_HOOK_SOCK="+hookSock)
	}
	return out
}

func (m *Manager) Send(ctx context.Context, id, prompt, cwd, model, appendSystemPrompt string, extraArgs []string, resume bool) (<-chan Result, <-chan Delta, bool, int, error) {
	p, fresh, err := m.ensureProcess(ctx, id, cwd, model, appendSystemPrompt, extraArgs, resume, true)
	if err != nil {
		return nil, nil, false, 0, err
	}
	defer releaseProcess(p)
	if command, _, ok := backend.ParseSlashCommand(prompt); ok {
		if command == "/"+clearCommand {
			return nil, nil, fresh, 0, errors.New("/clear is not available here: start a new session instead")
		}
		commands, err := waitForCommands(ctx, p)
		if err != nil {
			return nil, nil, fresh, 0, err
		}
		if !hasCommand(commands, strings.TrimPrefix(command, "/")) {
			return nil, nil, fresh, 0, fmt.Errorf("unknown command: %s", command)
		}
	}
	req := &turnRequest{done: make(chan Result, 1), deltas: make(chan Delta, 256), uuid: messageUUID()}
	p.mu.Lock()
	queuedAhead := len(p.turns)
	p.turns = append(p.turns, req)
	p.lastUsed = time.Now()
	p.mu.Unlock()
	if err := write(p, userMessage(req.uuid, prompt)); err != nil {
		p.mu.Lock()
		p.turns = p.turns[:len(p.turns)-1]
		p.mu.Unlock()
		return nil, nil, fresh, 0, err
	}
	return req.done, req.deltas, fresh, queuedAhead, nil
}

func userMessage(uuid, text string) map[string]any {
	return map[string]any{
		"type": "user", "uuid": uuid,
		"message": map[string]any{"role": "user", "content": []map[string]string{{"type": "text", "text": text}}},
	}
}

func messageUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err == nil {
		b[6] = (b[6] & 0x0f) | 0x40
		b[8] = (b[8] & 0x3f) | 0x80
		return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
			b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
	}
	return fmt.Sprintf("usher-%d", time.Now().UnixNano())
}

func releaseProcess(p *process) {
	p.mu.Lock()
	p.leases--
	// A send that failed its preflight never reached the turn queue, so this is
	// the only thing marking the process as just-used before it becomes an
	// eviction candidate again — the user is likely retyping the command.
	p.lastUsed = time.Now()
	p.mu.Unlock()
}

// clearCommand moves a headless claude onto a new session id and log.
const clearCommand = "clear"

func hasCommand(commands []Command, name string) bool {
	for _, command := range commands {
		if command.Name == name {
			return true
		}
	}
	return false
}

func waitForCommands(ctx context.Context, p *process) ([]Command, error) {
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		p.mu.Lock()
		commands := append([]Command(nil), p.commands...)
		ready := p.commandsReady
		p.mu.Unlock()
		if ready {
			return commands, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-p.done:
			return nil, errors.New("claude process exited before advertising commands")
		case <-deadline.C:
			return nil, errors.New("timed out waiting for Claude command list")
		case <-ticker.C:
		}
	}
}

// Resume starts an idle process for an existing session without submitting a
// user turn. It is idempotent when the process is already live.
func (m *Manager) Resume(ctx context.Context, id, cwd, appendSystemPrompt string, extraArgs []string) error {
	_, _, err := m.ensureProcess(ctx, id, cwd, "", appendSystemPrompt, extraArgs, true, false)
	return err
}

// Commands returns the command catalog most recently advertised by a live
// Claude process. Claude sends it in system/init; a cold process has none yet.
func (m *Manager) Commands(id string) []Command {
	commands, _ := m.CommandsIfLive(id)
	return commands
}

// CommandsIfLive also reports whether system/init has supplied the complete
// catalog. A process can exist briefly before that event arrives.
func (m *Manager) CommandsIfLive(id string) ([]Command, bool) {
	m.mu.Lock()
	p := m.processes[id]
	m.mu.Unlock()
	if p == nil {
		return nil, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]Command(nil), p.commands...), p.commandsReady
}

// Extensions is unavailable until the first turn's system/init carries plugins.
func (m *Manager) Extensions(ctx context.Context, id string) (backend.Extensions, error) {
	m.mu.Lock()
	p := m.processes[id]
	m.mu.Unlock()
	if p == nil {
		return backend.Extensions{}, nil
	}
	p.mu.Lock()
	ready := p.initSeen
	plugins := append([]backend.Plugin{}, p.plugins...)
	pluginErrors := append([]string{}, p.pluginErrors...)
	p.mu.Unlock()
	if !ready {
		return backend.Extensions{}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	raw, err := m.controlRequest(ctx, p, map[string]any{"subtype": "mcp_status"})
	if err != nil {
		return backend.Extensions{}, err
	}
	var payload struct {
		MCPServers []backend.MCPServer `json:"mcpServers"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return backend.Extensions{}, fmt.Errorf("decode mcp_status: %w", err)
	}
	if payload.MCPServers == nil {
		payload.MCPServers = []backend.MCPServer{}
	}
	return backend.Extensions{Available: true, MCP: payload.MCPServers, Plugins: plugins, PluginErrors: pluginErrors}, nil
}

func write(p *process, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopping {
		return errors.New("claude process is stopping")
	}
	_, err = p.in.Write(b)
	return err
}
func (m *Manager) readLoop(p *process, r io.Reader) {
	s := bufio.NewScanner(r)
	s.Buffer(make([]byte, 64<<10), 64<<20)
	for s.Scan() {
		var e struct {
			Type    string `json:"type"`
			Subtype string `json:"subtype"`
			Message struct {
				Model string `json:"model"`
			} `json:"message"`
			IsError    bool     `json:"is_error"`
			Errors     []string `json:"errors"`
			ModelUsage map[string]struct {
				ContextWindow int64 `json:"contextWindow"`
			} `json:"modelUsage"`
			SlashCommands []string `json:"slash_commands"`
			Skills        []string `json:"skills"`
			Plugins       []struct {
				Name    string `json:"name"`
				Version string `json:"version"`
			} `json:"plugins"`
			PluginErrors []struct {
				Plugin  string `json:"plugin"`
				Message string `json:"message"`
			} `json:"plugin_errors"`
			TaskID   string `json:"task_id"`
			TaskType string `json:"task_type"`
			Patch    struct {
				Status string `json:"status"`
			} `json:"patch"`
			Event struct {
				Type  string `json:"type"`
				Delta struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"delta"`
			} `json:"event"`
			CommandUUID string `json:"command_uuid"`
			State       string `json:"state"`
			Attempt     int    `json:"attempt"`
			MaxRetries  int    `json:"max_retries"`
			ErrorStatus int    `json:"error_status"`
			Error       string `json:"error"`
			// On init and on every status after a switch.
			PermissionMode string `json:"permissionMode"`
			Scope          string `json:"scope"`
			OriginalModel  string `json:"original_model"`
			FallbackModel  string `json:"fallback_model"`
			RefusalKind    string `json:"api_refusal_category"`
			RateLimitInfo  struct {
				Status   string  `json:"status"`
				ResetsAt float64 `json:"resetsAt"`
			} `json:"rate_limit_info"`
			APIError       string `json:"api_error"`
			APIErrorParams struct {
				RateLimitInfo struct {
					ResetsAt float64 `json:"resetsAt"`
				} `json:"rate_limit_info"`
			} `json:"api_error_params"`
		}
		if json.Unmarshal(s.Bytes(), &e) != nil {
			continue
		}
		if e.Type == "control_response" {
			m.finishControlRequest(p, s.Bytes())
			continue
		}
		if e.Type == "rate_limit_event" {
			m.observeRateLimit(s.Bytes())
			p.mu.Lock()
			switch e.RateLimitInfo.Status {
			case "rejected":
				p.rejectedUntil = int64(e.RateLimitInfo.ResetsAt)
			case "allowed":
				p.rejectedUntil = 0
			}
			p.mu.Unlock()
			continue
		}
		if e.Type == "system" {
			trackTask(p, e.Subtype, e.TaskID, e.TaskType, e.Patch.Status)
			m.observeMode(p.id, e.PermissionMode)
		}
		// A "local" fallback served only a subagent or side question.
		if e.Type == "system" && e.Subtype == "model_refusal_fallback" && e.Scope != "local" {
			m.observeFallback(p, e.OriginalModel, e.FallbackModel, e.RefusalKind)
		}
		if e.Type == "system" && e.Subtype == "init" {
			m.noteUnframedTurn(p)
			skills := make(map[string]struct{}, len(e.Skills))
			for _, name := range e.Skills {
				skills[name] = struct{}{}
			}
			commands := make([]Command, 0, len(e.SlashCommands))
			seen := make(map[string]struct{}, len(e.SlashCommands))
			for _, name := range e.SlashCommands {
				name = strings.TrimPrefix(strings.TrimSpace(name), "/")
				if name == "" || name == clearCommand {
					continue
				}
				if _, ok := seen[name]; ok {
					continue
				}
				seen[name] = struct{}{}
				// Claude only identifies skills explicitly. slash_commands does
				// not distinguish built-ins from plugin or custom commands, so do
				// not claim a more specific origin for the remaining entries.
				kind := "command"
				if _, ok := skills[name]; ok {
					kind = "skill"
				}
				commands = append(commands, Command{Name: name, Kind: kind})
			}
			plugins := make([]backend.Plugin, 0, len(e.Plugins))
			for _, plugin := range e.Plugins {
				plugins = append(plugins, backend.Plugin{Name: plugin.Name, Version: plugin.Version})
			}
			pluginErrors := make([]string, 0, len(e.PluginErrors))
			for _, failure := range e.PluginErrors {
				pluginErrors = append(pluginErrors, failure.Plugin+": "+failure.Message)
			}
			p.mu.Lock()
			p.commands = commands
			p.commandsReady = true
			p.initSeen = true
			p.plugins = plugins
			p.pluginErrors = pluginErrors
			p.mu.Unlock()
		}
		if e.Type == "control_request" {
			m.handleControlRequest(p, append([]byte(nil), s.Bytes()...))
			continue
		}
		if e.Type == "control_cancel_request" {
			m.cancelControlRequest(p, s.Bytes())
			continue
		}
		if e.Type == "command_lifecycle" {
			m.finishLifecycle(p, e.CommandUUID, e.State)
			continue
		}
		if e.Type == "assistant" && (e.APIError == "usage_limit_reached" || (e.APIError == "" && e.Error == "rate_limit")) {
			p.mu.Lock()
			reset := int64(e.APIErrorParams.RateLimitInfo.ResetsAt)
			if reset == 0 {
				reset = p.rejectedUntil
			}
			if reset > 0 && len(p.turns) > 0 && p.turns[0].started && !p.turns[0].foreign {
				p.turns[0].limit = reset
			}
			p.mu.Unlock()
		}
		if e.Type == "result" {
			// Result carries metadata; lifecycle owns completion.
			p.mu.Lock()
			if len(p.turns) > 0 && p.turns[0].started {
				req := p.turns[0]
				model := req.model
				usage, ok := e.ModelUsage[model]
				if !ok && len(e.ModelUsage) == 1 {
					for fallbackModel, fallbackUsage := range e.ModelUsage {
						model, usage = fallbackModel, fallbackUsage
					}
				}
				req.runtime = &Result{
					IsError: e.IsError, Subtype: e.Subtype,
					Error: strings.Join(e.Errors, "; "),
					Model: model, ContextWindow: usage.ContextWindow,
				}
			}
			// An unframed turn has no lifecycle to end it; its result does.
			var ended *turnRequest
			if len(p.turns) > 0 && p.turns[0].foreign && p.turns[0].uuid == "" {
				ended = p.turns[0]
				p.turns = p.turns[1:]
				p.lastUsed = time.Now()
			}
			left := len(p.turns)
			p.mu.Unlock()
			if ended != nil {
				m.idled(p, left)
			}
			continue
		}
		// Output with no turn behind it (a background subagent's tail) is dropped.
		p.mu.Lock()
		if len(p.turns) > 0 && !p.turns[0].foreign && e.Type == "stream_event" &&
			e.Event.Type == "content_block_delta" && e.Event.Delta.Type == "text_delta" && e.Event.Delta.Text != "" {
			select {
			case p.turns[0].deltas <- Delta{Text: e.Event.Delta.Text}:
			default: // preview may drop under backpressure; JSONL truth-up repairs it
			}
		}
		if len(p.turns) > 0 && !p.turns[0].foreign && e.Type == "system" && e.Subtype == "api_retry" {
			reason := e.Error
			if e.ErrorStatus != 0 {
				reason = strings.TrimSpace(fmt.Sprintf("%d %s", e.ErrorStatus, e.Error))
			}
			select {
			case p.turns[0].deltas <- Delta{Retry: backend.RetryDetail(e.Attempt, e.MaxRetries, reason)}:
			default:
			}
		}
		if len(p.turns) > 0 && e.Message.Model != "" && e.Message.Model != jsonl.SyntheticModel {
			p.turns[0].model = e.Message.Model
		}
		p.mu.Unlock()
	}
	if err := s.Err(); err != nil {
		p.logger.Warn("stream-json read failed", "err", err)
		if p.cmd.Process != nil {
			_ = procutil.KillGroup(p.cmd)
		}
	}
}

func (m *Manager) finishControlRequest(p *process, raw []byte) {
	var msg struct {
		Response struct {
			Subtype   string          `json:"subtype"`
			RequestID string          `json:"request_id"`
			Error     string          `json:"error"`
			Payload   json.RawMessage `json:"response"`
		} `json:"response"`
	}
	if json.Unmarshal(raw, &msg) != nil || msg.Response.RequestID == "" {
		return
	}
	var body struct {
		// Initialize reports a list even when it is empty; every other subtype
		// reports none, which must not read as "this session has no commands".
		Commands *[]struct {
			Name string `json:"name"`
		} `json:"commands"`
	}
	_ = json.Unmarshal(msg.Response.Payload, &body)
	p.mu.Lock()
	wait := p.controlWait[msg.Response.RequestID]
	delete(p.controlWait, msg.Response.RequestID)
	if msg.Response.Subtype == "success" && body.Commands != nil {
		commands := make([]Command, 0, len(*body.Commands))
		seen := make(map[string]struct{}, len(*body.Commands))
		for _, command := range *body.Commands {
			name := strings.TrimPrefix(strings.TrimSpace(command.Name), "/")
			if name == "" {
				continue
			}
			if _, ok := seen[name]; ok {
				continue
			}
			seen[name] = struct{}{}
			commands = append(commands, Command{Name: name, Kind: "command"})
		}
		p.commands = commands
		p.commandsReady = true
	}
	p.mu.Unlock()
	if wait == nil {
		return
	}
	var err error
	if msg.Response.Subtype == "error" {
		err = errors.New(msg.Response.Error)
	}
	wait <- controlResult{payload: msg.Response.Payload, err: err}
}

func (m *Manager) finishLifecycle(p *process, uuid, state string) {
	if uuid == "" {
		return
	}
	p.mu.Lock()
	idx := -1
	for i, req := range p.turns {
		if req.uuid == uuid {
			idx = i
			break
		}
	}
	if state == "started" {
		if idx >= 0 {
			p.turns[idx].started = true
		} else {
			// Claude's own command (cron, /loop, deferred resume), uuid minted
			// by Claude. It is the one running, so it goes ahead of anything
			// not yet started.
			at := 0
			for at < len(p.turns) && p.turns[at].started {
				at++
			}
			p.turns = slices.Insert(p.turns, at, &turnRequest{uuid: uuid, started: true, foreign: true})
		}
		p.lastUsed = time.Now()
		p.mu.Unlock()
		if idx < 0 {
			m.turnHook(p, true)
		}
		return
	}
	if idx < 0 || !isTerminalLifecycle(state) {
		p.mu.Unlock()
		return
	}
	req := p.turns[idx]
	p.turns = append(p.turns[:idx], p.turns[idx+1:]...)
	left := len(p.turns)
	p.lastUsed = time.Now()
	p.mu.Unlock()
	if !req.foreign {
		req.finish(terminalResult(req, state))
	}
	m.idled(p, left)
}

// Claude emits exactly one terminal state per command. discarded: the session
// ended with it queued; refused: never admitted.
func isTerminalLifecycle(state string) bool {
	switch state {
	case "completed", "cancelled", "discarded", "refused":
		return true
	}
	return false
}

func terminalResult(req *turnRequest, state string) Result {
	result := Result{Model: req.model}
	if req.runtime != nil {
		result = *req.runtime
	}
	result.LimitResetsAt = req.limit
	if state != "completed" {
		result.IsError = true
		result.Subtype = state
	} else if !result.IsError {
		result.Subtype = state
	}
	return result
}

// cancelUnlessAnswered drops head after interruptGrace if it is still the head.
// An interrupt only answers a running turn; one that threw sends no terminal
// frame at all.
func (m *Manager) cancelUnlessAnswered(p *process, head *turnRequest) {
	time.AfterFunc(interruptGrace, func() {
		p.mu.Lock()
		if len(p.turns) == 0 || p.turns[0] != head {
			p.mu.Unlock()
			return
		}
		p.turns = p.turns[1:]
		left := len(p.turns)
		p.lastUsed = time.Now()
		p.mu.Unlock()
		p.logger.Warn("interrupt unanswered; turn dropped", "foreign", head.foreign)
		if !head.foreign {
			head.finish(terminalResult(head, "cancelled"))
		}
		m.idled(p, left)
	})
}

// handleControlRequest implements the permission callback protocol used by
// the Claude Agent SDK. Permission prompts in -p mode do not enter the normal
// terminal dialog (and therefore do not reliably fire PermissionRequest
// command hooks); --permission-prompt-tool stdio instead sends can_use_tool
// requests over the stream-json transport.
func (m *Manager) handleControlRequest(p *process, raw []byte) {
	var msg struct {
		RequestID string `json:"request_id"`
		Request   struct {
			Subtype               string            `json:"subtype"`
			ToolName              string            `json:"tool_name"`
			Input                 json.RawMessage   `json:"input"`
			ToolUseID             string            `json:"tool_use_id"`
			PermissionSuggestions []json.RawMessage `json:"permission_suggestions"`
			DecisionReason        string            `json:"decision_reason"`
			SuppressAlwaysAllow   bool              `json:"suppress_always_allow_rule"`
			AutoModeUnchecked     bool              `json:"auto_mode_unchecked"`
		} `json:"request"`
	}
	if json.Unmarshal(raw, &msg) != nil || msg.RequestID == "" {
		return
	}
	switch msg.Request.Subtype {
	case "can_use_tool":
	case "elicitation":
		m.handleElicitation(p, msg.RequestID, raw)
		return
	default:
		return
	}
	if m.interactions == nil {
		m.writeControlError(p, msg.RequestID, "permission handler unavailable")
		return
	}
	ctx, done := trackControl(p, msg.RequestID)
	go func() {
		defer done()
		req := interaction.Request{
			SessionID:   p.id,
			ToolUseID:   msg.Request.ToolUseID,
			ToolName:    msg.Request.ToolName,
			ToolInput:   msg.Request.Input,
			Cwd:         p.cwd,
			Preview:     jsonl.ToolPreview(msg.Request.ToolName, msg.Request.Input),
			Reason:      ansiEscape.ReplaceAllString(msg.Request.DecisionReason, ""),
			AllowAlways: !msg.Request.SuppressAlwaysAllow && hasAllowSuggestion(msg.Request.PermissionSuggestions),
		}
		if msg.Request.AutoModeUnchecked {
			// Claude drops any rule sent back with an allow here.
			req.AllowAlways = false
			req.Reason = strings.TrimSpace(autoUncheckedReason + " " + req.Reason)
		}
		if msg.Request.ToolName == exitPlanModeTool {
			req.Kind, req.AllowAlways = interaction.KindPlan, false
			req.Preview = &core.TurnPart{Type: "tool", ToolName: req.ToolName, Content: jsonl.InputString(msg.Request.Input, "plan")}
		}
		resp, err := m.interactions.Submit(ctx, req)
		if err != nil {
			m.writeControlError(p, msg.RequestID, err.Error())
			return
		}
		decision := map[string]any{"behavior": resp.Behavior}
		if resp.Behavior == "allow" {
			// The SDK always echoes the original input for an allow decision.
			decision["updatedInput"] = json.RawMessage(msg.Request.Input)
			if resp.Scope == "always" {
				if suggestions := allowSuggestions(msg.Request.PermissionSuggestions); len(suggestions) > 0 {
					decision["updatedPermissions"] = suggestions
				}
			}
		} else if resp.Reason != "" {
			decision["message"] = resp.Reason
		}
		_ = write(p, map[string]any{
			"type": "control_response",
			"response": map[string]any{
				"subtype": "success", "request_id": msg.RequestID, "response": decision,
			},
		})
	}()
}

// trackControl registers a control request so a control_cancel_request or
// the process exiting cancels its context; done unregisters it.
func trackControl(p *process, requestID string) (context.Context, func()) {
	ctx, cancel := context.WithCancel(context.Background())
	p.mu.Lock()
	if p.controls == nil {
		p.controls = map[string]context.CancelFunc{}
	}
	p.controls[requestID] = cancel
	p.mu.Unlock()
	go func() {
		select {
		case <-p.done:
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, func() {
		cancel()
		p.mu.Lock()
		delete(p.controls, requestID)
		p.mu.Unlock()
	}
}

// handleElicitation answers an MCP server's request for user input, which
// Claude hands to the stream-json host by default.
func (m *Manager) handleElicitation(p *process, requestID string, raw []byte) {
	var msg struct {
		Request struct {
			Server          string          `json:"mcp_server_name"`
			Mode            string          `json:"mode"`
			Message         string          `json:"message"`
			URL             string          `json:"url"`
			RequestedSchema json.RawMessage `json:"requested_schema"`
		} `json:"request"`
	}
	_ = json.Unmarshal(raw, &msg)
	if m.interactions == nil {
		m.writeControlError(p, requestID, "elicitation handler unavailable")
		return
	}
	var schema struct {
		Required []string `json:"required"`
	}
	_ = json.Unmarshal(msg.Request.RequestedSchema, &schema)
	mode := msg.Request.Mode
	if mode == "" {
		mode = "form"
	}
	input, _ := json.Marshal(map[string]any{
		"mode": mode, "message": msg.Request.Message, "url": msg.Request.URL,
		"requested_schema": msg.Request.RequestedSchema,
	})
	ctx, done := trackControl(p, requestID)
	go func() {
		defer done()
		action, content := m.interactions.Elicit(ctx, interaction.Elicitation{
			SessionID: p.id,
			Cwd:       p.cwd,
			Server:    msg.Request.Server,
			Mode:      mode,
			Message:   msg.Request.Message,
			URL:       msg.Request.URL,
			Required:  len(schema.Required),
			Raw:       input,
		})
		if ctx.Err() != nil {
			return // cancelled by Claude or the process is gone
		}
		resp := map[string]any{"action": action}
		if content != nil {
			resp["content"] = content
		}
		_ = write(p, map[string]any{
			"type": "control_response",
			"response": map[string]any{
				"subtype": "success", "request_id": requestID, "response": resp,
			},
		})
	}()
}

func (m *Manager) cancelControlRequest(p *process, raw []byte) {
	var msg struct {
		RequestID string `json:"request_id"`
	}
	if json.Unmarshal(raw, &msg) != nil || msg.RequestID == "" {
		return
	}
	p.mu.Lock()
	cancel := p.controls[msg.RequestID]
	delete(p.controls, msg.RequestID)
	p.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (m *Manager) writeControlError(p *process, requestID, message string) {
	_ = write(p, map[string]any{
		"type": "control_response",
		"response": map[string]any{
			"subtype": "error", "request_id": requestID, "error": message,
		},
	})
}

// exitPlanModeTool asks to leave plan mode with the plan it carries.
const exitPlanModeTool = "ExitPlanMode"

// autoUncheckedReason leads the reason of a call auto mode could not check.
const autoUncheckedReason = "Auto mode's safety check did not run for this call."

// ansiEscape matches the CSI and OSC sequences decision_reason may carry.
var ansiEscape = regexp.MustCompile(`\x1b(?:\[[0-?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\))`)

func hasAllowSuggestion(suggestions []json.RawMessage) bool {
	return len(allowSuggestions(suggestions)) > 0
}

func allowSuggestions(suggestions []json.RawMessage) []json.RawMessage {
	var out []json.RawMessage
	for _, raw := range suggestions {
		var suggestion struct {
			Behavior string `json:"behavior"`
		}
		if json.Unmarshal(raw, &suggestion) == nil && suggestion.Behavior == "allow" {
			out = append(out, raw)
		}
	}
	return out
}

func (m *Manager) died(p *process, err error) {
	close(p.done)
	m.mu.Lock()
	if m.processes[p.id] == p {
		delete(m.processes, p.id)
	}
	m.mu.Unlock()
	p.mu.Lock()
	turns := p.turns
	p.turns = nil
	controls := p.controls
	p.controls = nil
	wasStopping := p.stopping
	p.stopping = true
	p.mu.Unlock()
	for _, cancel := range controls {
		cancel()
	}
	for _, req := range turns {
		if !req.foreign {
			req.finish(Result{IsError: true, Subtype: "process_exited"})
		}
	}
	if len(turns) > 0 {
		m.idled(p, 0)
	}
	if err != nil && !wasStopping {
		p.logger.Warn("process exited", "err", err)
	}
}
func (m *Manager) Interrupt(id string) error {
	m.mu.Lock()
	p := m.processes[id]
	m.mu.Unlock()
	if p == nil {
		return nil
	}
	p.mu.Lock()
	if len(p.turns) > 0 {
		m.cancelUnlessAnswered(p, p.turns[0])
	}
	p.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req := map[string]any{"type": "control_request", "request_id": fmt.Sprintf("usher-%d", time.Now().UnixNano()), "request": map[string]any{"subtype": "interrupt"}}
	done := make(chan error, 1)
	go func() { done <- write(p, req) }()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-done:
		return err
	}
}
func (m *Manager) Kill(id string) error {
	m.mu.Lock()
	p := m.processes[id]
	delete(m.processes, id)
	m.mu.Unlock()
	if p != nil {
		stop(p)
	}
	return nil
}
func stop(p *process) {
	p.mu.Lock()
	p.stopping = true
	in := p.in
	cmd := p.cmd
	p.mu.Unlock()
	_ = in.Close()
	select {
	case <-p.done:
		return
	case <-time.After(2 * time.Second):
	}
	_ = procutil.KillGroup(cmd)
	select {
	case <-p.done:
	case <-time.After(time.Second):
	}
}
func (m *Manager) Has(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.processes[id] != nil
}
func (m *Manager) LiveSessions() []backend.LiveSession {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]backend.LiveSession, 0, len(m.processes))
	for id, p := range m.processes {
		p.mu.Lock()
		out = append(out, backend.LiveSession{ID: id, Running: p.running(), Activity: p.activity()})
		p.mu.Unlock()
	}
	return out
}
func (m *Manager) Shutdown() {
	m.stopOnce.Do(func() { close(m.stop) })
	m.mu.Lock()
	ps := make([]*process, 0, len(m.processes))
	for _, p := range m.processes {
		ps = append(ps, p)
	}
	m.processes = map[string]*process{}
	m.mu.Unlock()
	var wg sync.WaitGroup
	for _, p := range ps {
		wg.Add(1)
		go func() { defer wg.Done(); stop(p) }()
	}
	wg.Wait()
}
