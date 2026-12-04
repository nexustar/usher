// Package codex drives Codex CLI sessions over `codex app-server`.
package codex

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nexustar/usher/pkg/backend"
	"github.com/nexustar/usher/pkg/core"
	"github.com/nexustar/usher/pkg/interaction"
	"github.com/nexustar/usher/pkg/procutil"
	"github.com/nexustar/usher/pkg/textutil"
)

type rpcMessage struct {
	JSONRPC string          `json:"jsonrpc,omitempty"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}
type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}
type response struct {
	result json.RawMessage
	err    error
}

// TurnResult is delivered when app-server announces a terminal turn state.
type TurnResult struct {
	Status string
	Error  string
	// LimitResetsAt is set when the usage limit refused the turn: when it
	// resets, in Unix seconds.
	LimitResetsAt int64
}

// Delta is ephemeral protocol output used for live preview. The rollout file
// remains the canonical transcript.
type Delta struct {
	Kind string
	Text string
}

// Skill is the safe composer-facing subset of app-server skill metadata.
type Skill struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Path        string `json:"path"`
	Enabled     bool   `json:"enabled"`
}

type turnStream struct {
	done    chan TurnResult
	deltas  chan Delta
	errMsg  string
	limited bool
}

// finish closes deltas before done, so a receiver of done may safely abandon
// deltas. Unread tail deltas are superseded by the canonical transcript.
func (s *turnStream) finish(r TurnResult) {
	close(s.deltas)
	s.done <- r
	close(s.done)
}

type initState struct {
	done     chan struct{}
	err      error
	finished bool
}

// Client owns one lazily-started app-server process. Manager assigns one
// Client to each live root session; derived Codex threads remain internal to
// that worker.
type Client struct {
	bin          string
	logger       *slog.Logger
	interactions *interaction.Manager
	mu           sync.Mutex
	cmd          *exec.Cmd
	in           io.WriteCloser
	pending      map[string]chan response
	turns        map[string]*turnStream
	active       map[string]string // thread id -> id of the turn app-server is running
	threads      map[string]string // thread id -> cwd
	goals        map[string]core.Goal
	commands     map[string]struct{}       // item ids of commands still running, turn or no turn
	patches      map[string]*core.TurnPart // file-change item id -> its diff, until it completes
	exhausted    map[string]int64          // rate-limit id -> latest reset of its exhausted windows
	next         atomic.Uint64
	init         *initState
	waitDone     chan struct{}
	sandbox      map[string]any
	config       map[string]any
	env          []string
	args         []string
	onAccount    func(method string, params json.RawMessage) // account/* notifications
	mcpLogins    map[string]chan error                       // MCP server -> its sign-in's outcome
}

// New builds a client for one codex app-server process. args are extra binary
// arguments (config overrides) that must be fixed for the process's lifetime.
func New(bin string, interactions *interaction.Manager, sandbox, config map[string]any, env, args []string, logger *slog.Logger) *Client {
	if logger == nil {
		logger = slog.Default()
	}
	return &Client{bin: bin, interactions: interactions, sandbox: cloneMap(sandbox), config: cloneMap(config), env: append([]string(nil), env...), args: append([]string(nil), args...), logger: logger, pending: map[string]chan response{}, turns: map[string]*turnStream{}, active: map[string]string{}, threads: map[string]string{}}
}

// log returns the current logger under mu: bindSession swaps it after codex
// assigns the thread id, and readLoop logs concurrently.
func (c *Client) log() *slog.Logger {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.logger
}

// bindSession tags all further logs with the session id codex assigned. Only
// fresh threads need it — resumed workers are built with the id already bound.
func (c *Client) bindSession(id string) {
	c.mu.Lock()
	c.logger = c.logger.With("session", id)
	c.mu.Unlock()
}

// redactConfig mirrors RedactSpawnArgs for the config map: a profile can set
// developer_instructions through -c, which lands here rather than the argv.
func redactConfig(m map[string]any) map[string]any {
	v, ok := m["developer_instructions"].(string)
	if !ok {
		return m
	}
	out := cloneMap(m)
	out["developer_instructions"] = fmt.Sprintf("[%d chars]", len(v))
	return out
}

func scrubEnv() []string {
	out := make([]string, 0, len(os.Environ()))
	for _, e := range os.Environ() {
		name := strings.SplitN(e, "=", 2)[0]
		if strings.HasPrefix(name, "CODEX_") && name != "CODEX_HOME" {
			continue
		}
		out = append(out, e)
	}
	return out
}

func (c *Client) ensure(ctx context.Context) error {
	c.mu.Lock()
	if c.cmd != nil {
		state := c.init
		c.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-state.done:
			return state.err
		}
	}
	state := &initState{done: make(chan struct{})}
	args := append(append([]string(nil), c.args...), "app-server")
	cmd := exec.CommandContext(context.Background(), c.bin, args...)
	procutil.ConfigureGroup(cmd)
	cmd.Env = append(scrubEnv(), c.env...)
	in, err := cmd.StdinPipe()
	if err != nil {
		c.mu.Unlock()
		return err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		c.mu.Unlock()
		return err
	}
	cmd.Stderr = os.Stderr
	if err = cmd.Start(); err != nil {
		c.mu.Unlock()
		return err
	}
	waitDone := make(chan struct{})
	c.cmd, c.in, c.init, c.waitDone = cmd, in, state, waitDone
	c.mu.Unlock()
	// sandbox and config never reach the argv — they ride thread/start and
	// thread/resume params — so log them alongside for the full picture.
	c.log().Info("spawn", "args", backend.RedactSpawnArgs(cmd.Args), "sandbox", c.sandbox, "config", redactConfig(c.config))
	go c.readLoop(cmd, out)
	go func() {
		err := cmd.Wait()
		close(waitDone)
		c.died(cmd, err)
	}()
	var init struct {
		UserAgent string `json:"userAgent"`
	}
	if err := c.call(ctx, "initialize", map[string]any{"clientInfo": map[string]any{"name": "usher", "version": "1"}}, &init); err != nil {
		err = fmt.Errorf("initialize app-server: %w", err)
		c.finishInit(cmd, err)
		c.stopProcess(cmd, err)
		return err
	}
	if err := c.write(map[string]any{"jsonrpc": "2.0", "method": "initialized"}); err != nil {
		c.finishInit(cmd, err)
		c.stopProcess(cmd, err)
		return err
	}
	c.finishInit(cmd, nil)
	c.log().Info("app-server initialized", "server", init.UserAgent)
	return nil
}

func (c *Client) finishInit(cmd *exec.Cmd, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cmd != cmd || c.init == nil || c.init.finished {
		return
	}
	c.init.err, c.init.finished = err, true
	close(c.init.done)
}

func (c *Client) write(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.in == nil {
		return errors.New("app-server is not running")
	}
	_, err = c.in.Write(b)
	return err
}
func (c *Client) call(ctx context.Context, method string, params any, dst any) error {
	id := fmt.Sprint(c.next.Add(1))
	ch := make(chan response, 1)
	c.mu.Lock()
	c.pending[id] = ch
	c.mu.Unlock()
	defer func() { c.mu.Lock(); delete(c.pending, id); c.mu.Unlock() }()
	if err := c.write(map[string]any{"jsonrpc": "2.0", "id": json.Number(id), "method": method, "params": params}); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case r := <-ch:
		if r.err != nil {
			return r.err
		}
		if dst != nil {
			return json.Unmarshal(r.result, dst)
		}
		return nil
	}
}

func (c *Client) readLoop(cmd *exec.Cmd, r io.Reader) {
	s := bufio.NewScanner(r)
	s.Buffer(make([]byte, 64<<10), 64<<20)
	for s.Scan() {
		var m rpcMessage
		if json.Unmarshal(s.Bytes(), &m) != nil {
			continue
		}
		c.dispatch(m)
	}
	err := s.Err()
	if err == nil {
		err = io.EOF
	}
	c.stopProcess(cmd, fmt.Errorf("app-server stdout closed: %w", err))
}
func idString(raw json.RawMessage) string {
	var n json.Number
	if json.Unmarshal(raw, &n) == nil {
		return n.String()
	}
	var s string
	_ = json.Unmarshal(raw, &s)
	return s
}
func (c *Client) dispatch(m rpcMessage) {
	if len(m.ID) > 0 && m.Method == "" {
		id := idString(m.ID)
		c.mu.Lock()
		ch := c.pending[id]
		c.mu.Unlock()
		if ch != nil {
			if m.Error != nil {
				ch <- response{err: fmt.Errorf("rpc %d: %s", m.Error.Code, m.Error.Message)}
			} else {
				ch <- response{result: m.Result}
			}
		}
		return
	}
	if len(m.ID) > 0 && m.Method != "" {
		go c.handleServerRequest(m)
		return
	}
	if m.Method == "mcpServer/oauthLogin/completed" {
		c.finishMCPLogin(m.Params)
		return
	}
	if strings.HasPrefix(m.Method, "account/") && c.onAccount != nil {
		c.onAccount(m.Method, m.Params)
	}
	if m.Method == "account/rateLimits/updated" {
		var p struct {
			RateLimits rateLimitSnapshot `json:"rateLimits"`
		}
		_ = json.Unmarshal(m.Params, &p)
		var limit string
		if p.RateLimits.LimitID != nil {
			limit = *p.RateLimits.LimitID
		}
		c.mu.Lock()
		if c.exhausted == nil {
			c.exhausted = map[string]int64{}
		}
		c.exhausted[limit] = p.RateLimits.exhaustedUntil()
		c.mu.Unlock()
		return
	}
	if m.Method == "turn/started" {
		var p struct {
			ThreadID string `json:"threadId"`
			Turn     struct {
				ID string `json:"id"`
			} `json:"turn"`
		}
		_ = json.Unmarshal(m.Params, &p)
		if p.ThreadID != "" {
			c.mu.Lock()
			// Interrupts must name the running turn. app-server subscribes
			// every connection to threads it spawns, so delegated agents land
			// here under their own ids.
			c.active[p.ThreadID] = p.Turn.ID
			c.mu.Unlock()
		}
		return
	}
	if m.Method == "thread/closed" {
		var p struct {
			ThreadID string `json:"threadId"`
		}
		_ = json.Unmarshal(m.Params, &p)
		c.mu.Lock()
		delete(c.active, p.ThreadID)
		delete(c.goals, p.ThreadID)
		c.mu.Unlock()
		return
	}
	// A command the model left in the background completes whenever it exits,
	// long after its turn did.
	if m.Method == "item/started" || m.Method == "item/completed" {
		var p struct {
			Item struct {
				ID      string       `json:"id"`
				Type    string       `json:"type"`
				Changes []fileChange `json:"changes"`
			} `json:"item"`
		}
		_ = json.Unmarshal(m.Params, &p)
		// The approval for a file change names only its item, which has
		// already started with the change in it.
		if p.Item.Type == "fileChange" && p.Item.ID != "" {
			c.mu.Lock()
			if m.Method == "item/completed" {
				delete(c.patches, p.Item.ID)
			} else {
				if c.patches == nil {
					c.patches = map[string]*core.TurnPart{}
				}
				c.patches[p.Item.ID] = patchPreview(p.Item.Changes)
			}
			c.mu.Unlock()
		}
		if p.Item.Type == "commandExecution" && p.Item.ID != "" {
			c.mu.Lock()
			if m.Method == "item/completed" {
				delete(c.commands, p.Item.ID)
			} else {
				if c.commands == nil {
					c.commands = map[string]struct{}{}
				}
				c.commands[p.Item.ID] = struct{}{}
			}
			c.mu.Unlock()
		}
		return
	}
	// app-server broadcasts goal changes and replays the goal on resume.
	if m.Method == "thread/goal/updated" || m.Method == "thread/goal/cleared" {
		var p struct {
			ThreadID string `json:"threadId"`
			Goal     struct {
				Objective string `json:"objective"`
				Status    string `json:"status"`
			} `json:"goal"`
		}
		_ = json.Unmarshal(m.Params, &p)
		c.mu.Lock()
		if m.Method == "thread/goal/cleared" || p.Goal.Objective == "" {
			delete(c.goals, p.ThreadID)
		} else {
			if c.goals == nil {
				c.goals = map[string]core.Goal{}
			}
			c.goals[p.ThreadID] = core.Goal{Condition: p.Goal.Objective, Status: p.Goal.Status}
		}
		c.mu.Unlock()
		return
	}
	if m.Method == "item/agentMessage/delta" || m.Method == "item/reasoning/summaryTextDelta" || m.Method == "item/reasoning/textDelta" {
		var p struct {
			ThreadID string `json:"threadId"`
			Delta    string `json:"delta"`
		}
		_ = json.Unmarshal(m.Params, &p)
		kind := "text"
		if m.Method != "item/agentMessage/delta" {
			kind = "reasoning"
		}
		c.mu.Lock()
		stream := c.turns[p.ThreadID]
		if stream != nil && p.Delta != "" {
			select {
			case stream.deltas <- Delta{Kind: kind, Text: p.Delta}:
			default: // preview may drop under backpressure; rollout truth-up repairs it
			}
		}
		c.mu.Unlock()
		return
	}
	if m.Method == "error" {
		var p struct {
			ThreadID  string `json:"threadId"`
			WillRetry bool   `json:"willRetry"`
			Error     struct {
				Message           string          `json:"message"`
				AdditionalDetails string          `json:"additionalDetails"`
				CodexErrorInfo    json.RawMessage `json:"codexErrorInfo"`
			} `json:"error"`
		}
		_ = json.Unmarshal(m.Params, &p)
		c.mu.Lock()
		if stream := c.turns[p.ThreadID]; stream != nil {
			if p.WillRetry {
				select {
				case stream.deltas <- Delta{Kind: "retrying", Text: retryDetail(p.Error.Message, p.Error.AdditionalDetails)}:
				default:
				}
			} else if p.Error.Message != "" {
				stream.errMsg = p.Error.Message
			}
			stream.limited = stream.limited || (!p.WillRetry && isUsageLimit(p.Error.CodexErrorInfo))
		}
		c.mu.Unlock()
		return
	}
	if m.Method == "turn/completed" {
		var p struct {
			ThreadID string `json:"threadId"`
			Turn     struct {
				Status string `json:"status"`
				Error  *struct {
					Message        string          `json:"message"`
					CodexErrorInfo json.RawMessage `json:"codexErrorInfo"`
				} `json:"error"`
			} `json:"turn"`
		}
		_ = json.Unmarshal(m.Params, &p)
		c.mu.Lock()
		stream := c.turns[p.ThreadID]
		errMsg := ""
		var limit int64
		if stream != nil {
			errMsg = stream.errMsg
			limited := stream.limited
			if e := p.Turn.Error; e != nil && isUsageLimit(e.CodexErrorInfo) {
				limited = true
				if errMsg == "" {
					errMsg = e.Message
				}
			}
			if limited {
				limit = c.limitResetLocked(errMsg, time.Now())
			}
		}
		delete(c.turns, p.ThreadID)
		delete(c.active, p.ThreadID)
		c.mu.Unlock()
		if stream != nil {
			stream.finish(TurnResult{Status: p.Turn.Status, Error: errMsg, LimitResetsAt: limit})
		}
	}
}

func (c *Client) handleServerRequest(m rpcMessage) {
	switch m.Method {
	case "item/commandExecution/requestApproval", "item/fileChange/requestApproval",
		"execCommandApproval", "applyPatchApproval":
		c.approval(m)
	case "item/permissions/requestApproval":
		c.permissionsApproval(m)
	case "mcpServer/elicitation/request":
		c.mcpElicitation(m)
	case "item/tool/requestUserInput":
		c.requestUserInput(m)
	case "item/tool/call":
		c.replyError(m.ID, -32000, "dynamic client tools are not supported by this usher client")
	case "currentTime/read":
		c.replyResult(m.ID, map[string]any{"currentTimeAt": time.Now().Unix()})
	case "account/chatgptAuthTokens/refresh":
		c.replyError(m.ID, -32000, "ChatGPT token refresh is not supported by this usher client")
	case "attestation/generate":
		c.replyError(m.ID, -32000, "client attestation is not supported by this usher client")
	default:
		c.log().Warn("rejecting unknown app-server request", "method", m.Method)
		c.replyError(m.ID, -32601, "unsupported app-server request: "+m.Method)
	}
}

// mcpElicitation handles confirmation forms and URL requests; forms requiring
// input are declined.
func (c *Client) mcpElicitation(m rpcMessage) {
	var p struct {
		ThreadID        string `json:"threadId"`
		ServerName      string `json:"serverName"`
		Mode            string `json:"mode"`
		Message         string `json:"message"`
		URL             string `json:"url"`
		RequestedSchema struct {
			Required []string `json:"required"`
		} `json:"requestedSchema"`
	}
	if err := json.Unmarshal(m.Params, &p); err != nil {
		c.replyError(m.ID, -32602, "invalid MCP elicitation parameters")
		return
	}

	c.mu.Lock()
	h := c.interactions
	cwd := c.threads[p.ThreadID]
	c.mu.Unlock()

	action, content := "decline", any(nil)
	if h != nil {
		mode := p.Mode
		if mode == "openai/form" || mode == "openaiForm" {
			mode = "form"
		}
		action, content = h.Elicit(context.Background(), interaction.Elicitation{
			SessionID: p.ThreadID,
			Cwd:       cwd,
			Server:    p.ServerName,
			Mode:      mode,
			Message:   p.Message,
			URL:       p.URL,
			Required:  len(p.RequestedSchema.Required),
			Raw:       json.RawMessage(m.Params),
		})
	}
	c.replyResult(m.ID, map[string]any{"action": action, "content": content})
}

// requestUserInput answers the model's request_user_input tool through the
// AskUserQuestion control. Codex waits for the response whatever isBlocking
// says; a typed answer goes back as a user_note, no answers means skipped.
func (c *Client) requestUserInput(m rpcMessage) {
	type option struct {
		Label       string `json:"label"`
		Description string `json:"description"`
	}
	var p struct {
		ThreadID  string `json:"threadId"`
		ItemID    string `json:"itemId"`
		Questions []struct {
			ID       string   `json:"id"`
			Header   string   `json:"header"`
			Question string   `json:"question"`
			Options  []option `json:"options"`
		} `json:"questions"`
	}
	if err := json.Unmarshal(m.Params, &p); err != nil || len(p.Questions) == 0 {
		c.replyError(m.ID, -32602, "invalid request_user_input parameters")
		return
	}

	c.mu.Lock()
	h := c.interactions
	cwd := c.threads[p.ThreadID]
	c.mu.Unlock()

	answers := map[string]any{}
	if h != nil {
		questions := make([]map[string]any, 0, len(p.Questions))
		for _, q := range p.Questions {
			questions = append(questions, map[string]any{"header": q.Header, "question": q.Question, "options": q.Options})
		}
		input, _ := json.Marshal(map[string]any{"questions": questions})
		r, err := h.Submit(context.Background(), interaction.Request{
			SessionID: p.ThreadID,
			ToolUseID: p.ItemID,
			Kind:      interaction.KindChoice,
			ToolName:  "request_user_input",
			ToolInput: input,
			Cwd:       cwd,
		})
		if err == nil && r.Behavior == "allow" {
			for _, q := range p.Questions {
				a := r.Answers[q.Question]
				if a == "" {
					continue
				}
				picked := false
				for _, o := range q.Options {
					picked = picked || o.Label == a
				}
				if !picked {
					a = "user_note: " + a
				}
				answers[q.ID] = map[string]any{"answers": []string{a}}
			}
		}
	}
	c.replyResult(m.ID, map[string]any{"answers": answers})
}

func (c *Client) replyResult(id json.RawMessage, result any) {
	_ = c.write(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

func (c *Client) replyError(id json.RawMessage, code int, message string) {
	_ = c.write(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": code, "message": message}})
}

// permissionsApproval returns a granted profile rather than a decision field.
func (c *Client) permissionsApproval(m rpcMessage) {
	var p struct {
		ThreadID    string          `json:"threadId"`
		Cwd         string          `json:"cwd"`
		Reason      string          `json:"reason"`
		Permissions json.RawMessage `json:"permissions"`
	}
	if err := json.Unmarshal(m.Params, &p); err != nil {
		c.replyError(m.ID, -32602, "invalid permissions approval parameters")
		return
	}

	c.mu.Lock()
	h := c.interactions
	if p.Cwd == "" {
		p.Cwd = c.threads[p.ThreadID]
	}
	c.mu.Unlock()

	result := map[string]any{"permissions": map[string]any{}}
	if h != nil {
		r, err := h.Submit(context.Background(), interaction.Request{
			SessionID:   p.ThreadID,
			ToolName:    "Permissions",
			ToolInput:   json.RawMessage(m.Params),
			Cwd:         p.Cwd,
			Reason:      p.Reason,
			AllowAlways: true,
		})
		if err == nil && r.Behavior == "allow" {
			var granted map[string]any
			if json.Unmarshal(p.Permissions, &granted) == nil && granted != nil {
				result["permissions"] = granted
			}
			if r.Scope == "always" {
				result["scope"] = "session"
			} else {
				result["scope"] = "turn"
			}
		}
	}
	c.replyResult(m.ID, result)
}

func (c *Client) approval(m rpcMessage) {
	var p map[string]json.RawMessage
	_ = json.Unmarshal(m.Params, &p)
	var sid, cwd, command, itemID, reason string
	_ = json.Unmarshal(p["threadId"], &sid)
	_ = json.Unmarshal(p["cwd"], &cwd)
	_ = json.Unmarshal(p["command"], &command)
	_ = json.Unmarshal(p["itemId"], &itemID)
	_ = json.Unmarshal(p["reason"], &reason)
	tool := "Bash"
	if strings.Contains(strings.ToLower(m.Method), "filechange") || strings.Contains(strings.ToLower(m.Method), "applypatch") {
		tool = "Edit"
	}
	c.mu.Lock()
	h := c.interactions
	if cwd == "" {
		cwd = c.threads[sid]
	}
	preview := c.patches[itemID]
	c.mu.Unlock()
	input := json.RawMessage(m.Params)
	if tool == "Bash" && command != "" {
		input, _ = json.Marshal(map[string]any{"command": command})
		preview = &core.TurnPart{Type: "tool", ToolName: tool, ToolInput: textutil.ClampBody(shellScript(command))}
	}
	decision := "decline"
	if h != nil {
		allowAlways := supportsAllowAlways(m.Method, p["availableDecisions"])
		if r, err := h.Submit(context.Background(), interaction.Request{SessionID: sid, ToolName: tool, ToolInput: input, Cwd: cwd, Preview: preview, Reason: reason, AllowAlways: allowAlways}); err == nil && r.Behavior == "allow" {
			if r.Scope == "always" && allowAlways {
				decision = "acceptForSession"
			} else {
				decision = "accept"
			}
		}
	}
	// The legacy request methods use the older ReviewDecision enum.
	if m.Method == "execCommandApproval" || m.Method == "applyPatchApproval" {
		if decision == "acceptForSession" {
			decision = "approved_for_session"
		} else if decision == "accept" {
			decision = "approved"
		} else {
			decision = "denied"
		}
	}
	c.replyResult(m.ID, map[string]any{"decision": decision})
}

func supportsAllowAlways(method string, availableDecisions json.RawMessage) bool {
	return method == "execCommandApproval" || method == "applyPatchApproval" ||
		rawJSONContainsString(availableDecisions, "acceptForSession")
}

func rawJSONContainsString(raw json.RawMessage, want string) bool {
	if len(raw) == 0 {
		return false
	}
	var values []json.RawMessage
	if json.Unmarshal(raw, &values) != nil {
		return false
	}
	for _, value := range values {
		var decision string
		if json.Unmarshal(value, &decision) == nil && decision == want {
			return true
		}
	}
	return false
}

func (c *Client) died(cmd *exec.Cmd, err error) {
	c.failProcess(cmd, fmt.Errorf("codex app-server exited: %w", err))
}

func (c *Client) failProcess(cmd *exec.Cmd, err error) {
	c.mu.Lock()
	if c.cmd != cmd {
		c.mu.Unlock()
		return
	}
	if c.init != nil && !c.init.finished {
		c.init.err = err
		c.init.finished = true
		close(c.init.done)
	}
	c.cmd = nil
	c.in = nil
	c.waitDone = nil
	pending := c.pending
	turns := c.turns
	c.pending = map[string]chan response{}
	c.turns = map[string]*turnStream{}
	c.active = map[string]string{}
	c.threads = map[string]string{}
	c.goals = nil
	c.commands = nil
	c.mu.Unlock()
	for _, ch := range pending {
		ch <- response{err: err}
	}
	for _, stream := range turns {
		stream.finish(TurnResult{Status: "failed"})
	}
}
func (c *Client) stopProcess(cmd *exec.Cmd, reason error) {
	c.mu.Lock()
	if c.cmd != cmd {
		c.mu.Unlock()
		return
	}
	in := c.in
	c.mu.Unlock()
	if in != nil {
		_ = in.Close()
	}
	_ = procutil.KillGroup(cmd)
	c.failProcess(cmd, reason)
}
func (c *Client) Shutdown() {
	c.mu.Lock()
	cmd := c.cmd
	in := c.in
	done := c.waitDone
	c.mu.Unlock()
	if cmd == nil {
		return
	}
	if in != nil {
		_ = in.Close()
	}
	if done != nil {
		select {
		case <-done:
			return
		case <-time.After(2 * time.Second):
		}
	}
	c.stopProcess(cmd, errors.New("app-server shutdown timeout"))
}

func cloneMap(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
func (c *Client) threadParams(cwd, model, approval string) map[string]any {
	config := cloneMap(c.config)
	if model != "" {
		config["model"] = model
	}
	if _, ok := config["mcp_servers.usher.command"]; ok {
		config["mcp_servers.usher.cwd"] = cwd
	}
	p := map[string]any{"cwd": cwd, "approvalPolicy": "on-request", "config": config}
	for k, v := range c.sandbox {
		p[k] = v
	}
	if approval != "" {
		p["approvalsReviewer"] = reviewer(approval)
	}
	return p
}

// reviewer answers Codex's approval requests under an approval: in full, usher allows
// each one as the user.
func reviewer(approval string) string {
	if approval == core.ApprovalAuto {
		return "auto_review"
	}
	return "user"
}

func (c *Client) approvalFor(id string) string {
	if c.interactions == nil {
		return ""
	}
	return c.interactions.Approval(id)
}

func (c *Client) StartThread(ctx context.Context, cwd, model, approval string) (string, error) {
	if err := c.ensure(ctx); err != nil {
		return "", err
	}
	params := c.threadParamsFor(ctx, cwd, model, approval)
	var out struct {
		Thread struct {
			ID string `json:"id"`
		} `json:"thread"`
	}
	if err := c.call(ctx, "thread/start", params, &out); err != nil {
		return "", err
	}
	c.mu.Lock()
	c.threads[out.Thread.ID] = cwd
	c.mu.Unlock()
	return out.Thread.ID, nil
}

func (c *Client) Skills(ctx context.Context, cwd string) ([]Skill, error) {
	if err := c.ensure(ctx); err != nil {
		return nil, err
	}
	var out struct {
		Data []struct {
			Cwd    string  `json:"cwd"`
			Skills []Skill `json:"skills"`
		} `json:"data"`
	}
	if err := c.call(ctx, "skills/list", map[string]any{"cwds": []string{cwd}, "forceReload": false}, &out); err != nil {
		return nil, err
	}
	var skills []Skill
	for _, entry := range out.Data {
		if entry.Cwd != "" && entry.Cwd != cwd {
			continue
		}
		skills = append(skills, entry.Skills...)
	}
	return skills, nil
}

func (c *Client) MCPServers(ctx context.Context, threadID string) ([]backend.MCPServer, error) {
	if err := c.ensure(ctx); err != nil {
		return nil, err
	}
	servers := []backend.MCPServer{}
	params := map[string]any{"threadId": threadID, "detail": "toolsAndAuthOnly"}
	for {
		var out struct {
			Data []struct {
				Name          string `json:"name"`
				RuntimeStatus string `json:"runtimeStatus"`
				AuthStatus    string `json:"authStatus"`
			} `json:"data"`
			NextCursor string `json:"nextCursor"`
		}
		if err := c.call(ctx, "mcpServerStatus/list", params, &out); err != nil {
			return nil, err
		}
		for _, server := range out.Data {
			servers = append(servers, backend.MCPServer{
				Name:   server.Name,
				Status: mcpStatus(server.RuntimeStatus, server.AuthStatus),
			})
		}
		if out.NextCursor == "" {
			return servers, nil
		}
		params["cursor"] = out.NextCursor
	}
}

func mcpStatus(runtime, auth string) string {
	switch runtime {
	case "connected", "failed", "disabled":
		return runtime
	case "authenticationRequired":
		return "needs-auth"
	case "cancelled":
		return "failed"
	}
	if auth == "notLoggedIn" {
		return "needs-auth"
	}
	if runtime == "starting" || runtime == "notStarted" {
		return "pending"
	}
	return ""
}

func (c *Client) Plugins(ctx context.Context, cwd string) ([]backend.Plugin, []string, error) {
	if err := c.ensure(ctx); err != nil {
		return nil, nil, err
	}
	var out struct {
		Marketplaces []struct {
			Plugins []struct {
				Name         string `json:"name"`
				LocalVersion string `json:"localVersion"`
				Installed    bool   `json:"installed"`
				Enabled      bool   `json:"enabled"`
			} `json:"plugins"`
		} `json:"marketplaces"`
		LoadErrors []struct {
			Message string `json:"message"`
		} `json:"marketplaceLoadErrors"`
	}
	if err := c.call(ctx, "plugin/installed", map[string]any{"cwds": []string{cwd}}, &out); err != nil {
		return nil, nil, err
	}
	plugins := []backend.Plugin{}
	for _, marketplace := range out.Marketplaces {
		for _, plugin := range marketplace.Plugins {
			if plugin.Installed {
				plugins = append(plugins, backend.Plugin{Name: plugin.Name, Version: plugin.LocalVersion, Disabled: !plugin.Enabled})
			}
		}
	}
	failures := []string{}
	for _, failure := range out.LoadErrors {
		failures = append(failures, failure.Message)
	}
	return plugins, failures, nil
}

// StartTurn starts a turn; a non-empty model, effort or approval switches the
// thread to it from this turn on.
func (c *Client) StartTurn(ctx context.Context, id, prompt, cwd, model, effort, approval string) (<-chan TurnResult, <-chan Delta, error) {
	if err := c.ensure(ctx); err != nil {
		return nil, nil, err
	}
	c.mu.Lock()
	_, ok := c.threads[id]
	c.mu.Unlock()
	if !ok {
		params := c.threadParamsFor(ctx, cwd, "", c.approvalFor(id))
		params["threadId"] = id
		if err := c.call(ctx, "thread/resume", params, nil); err != nil {
			return nil, nil, resumeError(err)
		}
		c.mu.Lock()
		c.threads[id] = cwd
		c.mu.Unlock()
	}
	params := map[string]any{
		"threadId": id, "input": []map[string]string{{"type": "text", "text": prompt}},
	}
	if model != "" {
		params["model"] = model
	}
	if effort != "" {
		params["effort"] = effort
	}
	if approval != "" {
		params["approvalsReviewer"] = reviewer(approval)
	}
	return c.startOperation(ctx, id, "turn/start", params)
}

func (c *Client) startOperation(ctx context.Context, id, method string, params any) (<-chan TurnResult, <-chan Delta, error) {
	stream := &turnStream{done: make(chan TurnResult, 1), deltas: make(chan Delta, 256)}
	c.mu.Lock()
	c.turns[id] = stream
	c.mu.Unlock()
	if err := c.call(ctx, method, params, nil); err != nil {
		c.mu.Lock()
		delete(c.turns, id)
		c.mu.Unlock()
		return nil, nil, err
	}
	return stream.done, stream.deltas, nil
}

// Steer adds text to the thread's running turn; the model reads it at its
// next step. app-server rejects it once the turn has ended.
func (c *Client) Steer(ctx context.Context, id, text string) error {
	c.mu.Lock()
	turnID := c.active[id]
	c.mu.Unlock()
	if turnID == "" {
		return errors.New("no running turn to steer")
	}
	return c.call(ctx, "turn/steer", map[string]any{
		"threadId": id, "expectedTurnId": turnID,
		"input": []map[string]string{{"type": "text", "text": text}},
	}, nil)
}

func (c *Client) Compact(ctx context.Context, id string) (<-chan TurnResult, <-chan Delta, error) {
	return c.startOperation(ctx, id, "thread/compact/start", map[string]any{"threadId": id})
}

func (c *Client) Review(ctx context.Context, id, instructions string) (<-chan TurnResult, <-chan Delta, error) {
	target := map[string]any{"type": "uncommittedChanges"}
	if instructions != "" {
		target = map[string]any{"type": "custom", "instructions": instructions}
	}
	return c.startOperation(ctx, id, "review/start", map[string]any{
		"threadId": id, "delivery": "inline", "target": target,
	})
}

func (c *Client) ResumeThread(ctx context.Context, id, cwd string) error {
	if err := c.ensure(ctx); err != nil {
		return err
	}
	params := c.threadParamsFor(ctx, cwd, "", c.approvalFor(id))
	params["threadId"] = id
	if err := c.call(ctx, "thread/resume", params, nil); err != nil {
		return resumeError(err)
	}
	c.mu.Lock()
	c.threads[id] = cwd
	c.mu.Unlock()
	return nil
}

// resumeError names the cause when another Codex process holds the thread:
// Codex lets one process at a time write a thread.
func resumeError(err error) error {
	if strings.Contains(err.Error(), "already has an active writer") {
		return errors.New("this session is open in another Codex client; close it there to continue here")
	}
	return err
}

// RenameThread updates display metadata without starting a turn.
func (c *Client) RenameThread(ctx context.Context, id, title string) error {
	if err := c.ensure(ctx); err != nil {
		return err
	}
	return c.call(ctx, "thread/name/set", map[string]any{
		"threadId": id,
		"name":     title,
	}, nil)
}

func (c *Client) Interrupt(ctx context.Context, id string) error {
	c.mu.Lock()
	running := c.cmd != nil
	_, turning := c.turns[id]
	turnID, active := c.active[id]
	if active {
		turning = true
	}
	c.mu.Unlock()
	if !running || !turning {
		return nil
	}
	// An empty turn ID covers the window before turn/started arrives.
	return c.call(ctx, "turn/interrupt", map[string]any{"threadId": id, "turnId": turnID}, nil)
}
func (c *Client) Has(id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.threads[id]
	return ok
}

func (c *Client) Running() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cmd != nil
}

func (c *Client) Busy(id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, turning := c.turns[id]
	_, active := c.active[id]
	return turning || active
}

// ChildTurns counts spawned agents still mid-turn: every active thread but id.
func (c *Client) ChildTurns(id string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for tid := range c.active {
		if tid != id {
			n++
		}
	}
	return n
}

// Commands counts commands still running in this process.
func (c *Client) Commands() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.commands)
}

// Goal is the thread's goal, nil when none.
func (c *Client) Goal(id string) *core.Goal {
	c.mu.Lock()
	defer c.mu.Unlock()
	if g, ok := c.goals[id]; ok {
		return &g
	}
	return nil
}

// SetGoal sets or clears the thread's goal. Setting one on an idle thread
// makes Codex start a turn toward it at once.
func (c *Client) SetGoal(ctx context.Context, id, objective string) error {
	if objective == "" {
		return c.call(ctx, "thread/goal/clear", map[string]any{"threadId": id}, nil)
	}
	return c.call(ctx, "thread/goal/set", map[string]any{"threadId": id, "objective": objective}, nil)
}

// GoalStatus asks app-server for the thread's goal status, "" when it has none:
// a worker just resumed may not have heard the goal yet.
func (c *Client) GoalStatus(ctx context.Context, id string) (string, error) {
	var res struct {
		Goal *struct {
			Status string `json:"status"`
		} `json:"goal"`
	}
	if err := c.call(ctx, "thread/goal/get", map[string]any{"threadId": id}, &res); err != nil {
		return "", err
	}
	if res.Goal == nil {
		return "", nil
	}
	return res.Goal.Status, nil
}

// ResumeGoal sets the thread's goal active again. On an idle thread Codex then
// starts a turn toward it.
func (c *Client) ResumeGoal(ctx context.Context, id string) error {
	return c.call(ctx, "thread/goal/set", map[string]any{"threadId": id, "origin": "user", "status": "active"}, nil)
}

func (c *Client) LiveSessions() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, 0, len(c.threads))
	for id := range c.threads {
		out = append(out, id)
	}
	return out
}
func (c *Client) Kill(ctx context.Context, id string) error {
	_ = c.Interrupt(ctx, id)
	c.mu.Lock()
	stream := c.turns[id]
	delete(c.threads, id)
	delete(c.turns, id)
	c.mu.Unlock()
	if stream != nil {
		stream.finish(TurnResult{Status: "interrupted"})
	}
	return nil
}

func retryDetail(message, cause string) string {
	var attempt, max int
	_, _ = fmt.Sscanf(message, "Reconnecting... %d/%d", &attempt, &max)
	if cause == "" {
		cause = message
	}
	return backend.RetryDetail(attempt, max, cause)
}

// fileChange is one file of an app-server fileChange item. diff is a unified
// diff for an update and the whole file for an add or delete.
type fileChange struct {
	Path string `json:"path"`
	Kind struct {
		Type string `json:"type"`
	} `json:"kind"`
	Diff string `json:"diff"`
}

func patchPreview(changes []fileChange) *core.TurnPart {
	paths := make([]string, 0, len(changes))
	var body []string
	for _, ch := range changes {
		paths = append(paths, ch.Path)
		diff := strings.TrimSuffix(ch.Diff, "\n")
		switch ch.Kind.Type {
		case "add":
			diff = "+" + strings.ReplaceAll(diff, "\n", "\n+")
		case "delete":
			diff = "-" + strings.ReplaceAll(diff, "\n", "\n-")
		}
		body = append(body, diff)
	}
	return &core.TurnPart{
		Type:        "tool",
		ToolName:    "Edit",
		ToolTarget:  strings.Join(paths, ", "),
		Content:     textutil.ClampBody(strings.Join(body, "\n")),
		ContentKind: core.ContentDiff,
	}
}

// shellScript unwraps the `bash -lc '<script>'` an approval's command string
// usually is; anything else comes back as is.
func shellScript(command string) string {
	shell, rest, ok := strings.Cut(command, " ")
	if !ok {
		return command
	}
	switch filepath.Base(shell) {
	case "bash", "zsh", "sh":
	default:
		return command
	}
	flag, word, ok := strings.Cut(rest, " ")
	if !ok || (flag != "-lc" && flag != "-c") {
		return command
	}
	if script, ok := unquoteWord(word); ok {
		return script
	}
	return command
}

// unquoteWord undoes POSIX shell quoting of exactly one word.
func unquoteWord(s string) (string, bool) {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		switch c := s[i]; c {
		case '\'':
			j := strings.IndexByte(s[i+1:], '\'')
			if j < 0 {
				return "", false
			}
			b.WriteString(s[i+1 : i+1+j])
			i += j + 1
		case '"':
			for i++; ; i++ {
				if i >= len(s) {
					return "", false
				}
				if s[i] == '"' {
					break
				}
				if s[i] == '\\' && i+1 < len(s) && strings.IndexByte("\"\\$`", s[i+1]) >= 0 {
					i++
				}
				b.WriteByte(s[i])
			}
		case '\\':
			if i+1 >= len(s) {
				return "", false
			}
			i++
			b.WriteByte(s[i])
		case ' ', '\t', '\n', ';', '&', '|', '<', '>', '(', ')':
			return "", false
		default:
			b.WriteByte(c)
		}
	}
	return b.String(), true
}
