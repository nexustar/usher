package claude

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/nexustar/usher/pkg/backend"
	"github.com/nexustar/usher/pkg/core"
	"github.com/nexustar/usher/pkg/interaction"
)

func fakeClaude(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "args")
	script := filepath.Join(dir, "claude")
	body := `#!/bin/sh
printf '%s\n' "$*" >> "$FAKE_CLAUDE_LOG"
while IFS= read -r line; do
  printf '%s\n' "$line" >> "${FAKE_CLAUDE_LOG}.input"
  case "$line" in
    *'"subtype":"initialize"'*)
      request_id=$(printf '%s\n' "$line" | sed -n 's/.*"request_id":"\([^"]*\)".*/\1/p')
      printf '{"type":"control_response","response":{"subtype":"success","request_id":"%s","response":{"commands":[{"name":"rename"},{"name":"compact"}]}}}\n' "$request_id"
      ;;
    *'"subtype":"set_model"'*|*'"subtype":"apply_flag_settings"'*)
      request_id=$(printf '%s\n' "$line" | sed -n 's/.*"request_id":"\([^"]*\)".*/\1/p')
      printf '{"type":"control_response","response":{"subtype":"success","request_id":"%s"}}\n' "$request_id"
      ;;
    *'"subtype":"mcp_status"'*)
      request_id=$(printf '%s\n' "$line" | sed -n 's/.*"request_id":"\([^"]*\)".*/\1/p')
      printf '{"type":"system","subtype":"init","plugins":[{"name":"fmt","version":"1.2.0"}],"plugin_errors":[{"plugin":"bad","type":"load","message":"no manifest"}]}\n'
      printf '{"type":"control_response","response":{"subtype":"success","request_id":"%s","response":{"mcpServers":[{"name":"sentry","status":"needs-auth","scope":"user"}]}}}\n' "$request_id"
      ;;
    *control_request*) ;;
    *)
      uuid=$(printf '%s\n' "$line" | sed -n 's/.*"uuid":"\([^"]*\)".*/\1/p')
      printf '{"type":"command_lifecycle","command_uuid":"%s","state":"completed"}\n' "$uuid"
      ;;
  esac
done
`
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	return script, log
}

func TestLongRunningProcessServesMultipleTurns(t *testing.T) {
	bin, log := fakeClaude(t)
	m := New(bin, `{"hooks":{}}`, "/tmp/h.sock", nil, 4, nil, nil)
	m.processes = map[string]*process{}
	os.Setenv("FAKE_CLAUDE_LOG", log)
	t.Cleanup(func() { os.Unsetenv("FAKE_CLAUDE_LOG"); m.Shutdown() })
	for i := 0; i < 2; i++ {
		ch, _, fresh, _, err := m.Send(context.Background(), "sid", "hello", "/tmp", "", "", nil, false)
		if err != nil {
			t.Fatal(err)
		}
		if fresh != (i == 0) {
			t.Fatalf("turn %d fresh=%v", i, fresh)
		}
		select {
		case r := <-ch:
			if r.IsError {
				t.Fatalf("result=%+v", r)
			}
		case <-time.After(time.Second):
			t.Fatal("result timeout")
		}
	}
	b, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if lines := strings.Count(strings.TrimSpace(string(b)), "\n") + 1; lines != 1 {
		t.Fatalf("spawn count=%d args=%s", lines, b)
	}
	if !strings.Contains(string(b), "--session-id sid") || !strings.Contains(string(b), "--input-format stream-json") || !strings.Contains(string(b), "--include-partial-messages") {
		t.Fatalf("args=%s", b)
	}
	in, _ := os.ReadFile(log + ".input")
	if !strings.Contains(string(in), `"content":[{"text":"hello","type":"text"}]`) {
		t.Fatalf("user message is not content-block array: %s", in)
	}
	if !strings.Contains(string(in), `"uuid":"`) {
		t.Fatalf("user message has no lifecycle uuid: %s", in)
	}
}

func TestAppendSystemPromptPassedOnFreshSpawn(t *testing.T) {
	bin, log := fakeClaude(t)
	m := New(bin, `{"hooks":{}}`, "/tmp/h.sock", nil, 4, nil, nil)
	t.Setenv("FAKE_CLAUDE_LOG", log)
	t.Cleanup(m.Shutdown)
	ch, _, _, _, err := m.Send(
		context.Background(), "sid", "hello", "/tmp", "", "Be concise.", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	<-ch
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "--append-system-prompt Be concise.") {
		t.Fatalf("args = %s", data)
	}
}

func TestExtraArgsPassedOnSpawn(t *testing.T) {
	bin, log := fakeClaude(t)
	m := New(bin, `{"hooks":{}}`, "/tmp/h.sock", []string{"--permission-mode", "default"}, 4, nil, nil)
	t.Setenv("FAKE_CLAUDE_LOG", log)
	t.Cleanup(m.Shutdown)
	ch, _, _, _, err := m.Send(
		context.Background(), "sid", "hello", "/tmp", "", "",
		[]string{"--permission-mode", "plan"}, false)
	if err != nil {
		t.Fatal(err)
	}
	<-ch
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	// Per-session flags must land after the manager-wide ones so a repeat wins.
	if !strings.Contains(string(data), "--permission-mode default --permission-mode plan") {
		t.Fatalf("args = %s", data)
	}
}

func TestRuntimeSwitchReachesLiveProcessAndRespawns(t *testing.T) {
	bin, log := fakeClaude(t)
	m := New(bin, `{"hooks":{}}`, "/tmp/h.sock", nil, 4, nil, nil)
	t.Setenv("FAKE_CLAUDE_LOG", log)
	t.Cleanup(m.Shutdown)
	ch, _, _, _, err := m.Send(context.Background(), "sid", "hello", "/tmp", "", "", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	<-ch

	if err := m.SetRuntime(context.Background(), "sid", "opus", "max"); err != nil {
		t.Fatal(err)
	}
	in, _ := os.ReadFile(log + ".input")
	if !strings.Contains(string(in), `"model":"opus","subtype":"set_model"`) ||
		!strings.Contains(string(in), `"settings":{"effortLevel":"max"},"subtype":"apply_flag_settings"`) {
		t.Fatalf("control requests = %s", in)
	}

	// Back to the default: Claude clears its flag, and no spawn passes one.
	if err := m.SetRuntime(context.Background(), "sid", "", "default"); err != nil {
		t.Fatal(err)
	}
	if in, _ := os.ReadFile(log + ".input"); !strings.Contains(string(in), `"settings":{"effortLevel":null}`) {
		t.Fatalf("control requests = %s", in)
	}

	if err := m.Kill("sid"); err != nil {
		t.Fatal(err)
	}
	ch, _, _, _, err = m.Send(context.Background(), "sid", "again", "/tmp", "", "",
		[]string{"--model", "sonnet"}, true)
	if err != nil {
		t.Fatal(err)
	}
	<-ch
	args, _ := os.ReadFile(log)
	spawns := strings.Split(strings.TrimSpace(string(args)), "\n")
	if len(spawns) != 2 || !strings.HasSuffix(spawns[1], "--model sonnet --model opus") {
		t.Fatalf("respawn args = %q", spawns)
	}
}

// Only the designated router session loads the routing MCP config, and it keeps
// loading it on the cold resumes that follow a restart.
func TestRouterSessionSpawnsWithRoutingTools(t *testing.T) {
	bin, log := fakeClaude(t)
	m := New(bin, `{"hooks":{}}`, "/tmp/h.sock", []string{"--mcp-config", "/tmp/mcp.json"}, 4, nil, nil)
	m.SetRouterArgs([]string{"--mcp-config", "/tmp/mcp-router.json"})
	m.SetRouterSession("router-sid")
	t.Setenv("FAKE_CLAUDE_LOG", log)
	t.Cleanup(m.Shutdown)

	if err := m.Resume(context.Background(), "other-sid", "/tmp", "", nil); err != nil {
		t.Fatal(err)
	}
	if err := m.Resume(context.Background(), "router-sid", "/tmp", "", nil); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		wantRouter := strings.Contains(line, "--resume router-sid")
		if got := strings.Contains(line, "/tmp/mcp-router.json"); got != wantRouter {
			t.Fatalf("router config in %q = %v, want %v", line, got, wantRouter)
		}
	}
}

func TestResumePassesPersistedSystemPrompt(t *testing.T) {
	bin, log := fakeClaude(t)
	m := New(bin, `{"hooks":{}}`, "/tmp/h.sock", nil, 4, nil, nil)
	t.Setenv("FAKE_CLAUDE_LOG", log)
	t.Cleanup(m.Shutdown)
	if err := m.Resume(
		context.Background(), "sid", "/tmp", "Persisted prompt.", nil); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "--append-system-prompt Persisted prompt.") ||
		!strings.Contains(string(data), "--resume sid") {
		t.Fatalf("args = %s", data)
	}
}

func TestRenameUsesInitializedCommandCatalog(t *testing.T) {
	bin, log := fakeClaude(t)
	m := New(bin, `{"hooks":{}}`, "/tmp/h.sock", nil, 4, nil, nil)
	m.processes = map[string]*process{}
	t.Setenv("FAKE_CLAUDE_LOG", log)
	t.Cleanup(m.Shutdown)

	ch, _, _, _, err := m.Send(context.Background(), "sid", "/rename hhh", "/tmp", "", "", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case result := <-ch:
		if result.IsError {
			t.Fatalf("result = %+v", result)
		}
	case <-time.After(time.Second):
		t.Fatal("rename did not complete")
	}

	input, err := os.ReadFile(log + ".input")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(input), `"text":"/rename hhh"`) {
		t.Fatalf("rename was not forwarded unchanged: %s", input)
	}
}

func TestCommandLifecycleCompletesMatchingTurnAndIgnoresResult(t *testing.T) {
	req1 := &turnRequest{done: make(chan Result, 1), deltas: make(chan Delta), uuid: "u1"}
	req2 := &turnRequest{done: make(chan Result, 1), deltas: make(chan Delta), uuid: "u2"}
	p := &process{turns: []*turnRequest{req1, req2}}
	m := &Manager{}
	input := strings.NewReader(
		"{\"type\":\"command_lifecycle\",\"command_uuid\":\"u1\",\"state\":\"completed\"}\n" +
			"{\"type\":\"result\",\"subtype\":\"success\"}\n" +
			"{\"type\":\"command_lifecycle\",\"command_uuid\":\"u2\",\"state\":\"completed\"}\n")

	m.readLoop(p, input)
	if got := <-req1.done; got.IsError || got.Subtype != "completed" {
		t.Fatalf("first lifecycle result = %+v", got)
	}
	if got := <-req2.done; got.IsError || got.Subtype != "completed" {
		t.Fatalf("second lifecycle result = %+v", got)
	}
	if len(p.turns) != 0 {
		t.Fatalf("turn bookkeeping = turns:%d", len(p.turns))
	}
}

func TestCanUseToolControlRequest(t *testing.T) {
	h := interaction.New()
	m := New("", "", "", nil, 2, h, nil)
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	p := &process{id: "sid", cwd: "/work", in: w}
	m.handleControlRequest(p, []byte(`{
		"type":"control_request","request_id":"req-1","request":{
			"subtype":"can_use_tool","tool_name":"Edit","tool_use_id":"tool-1",
			"input":{"file_path":"/work/a"},
			"permission_suggestions":[{"type":"addRules","behavior":"allow","destination":"session","rules":[{"toolName":"Edit"}]}]
		}}`))
	deadline := time.Now().Add(time.Second)
	for len(h.List()) == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	pending := h.List()
	if len(pending) != 1 || !pending[0].AllowAlways || pending[0].ToolName != "Edit" {
		t.Fatalf("pending permission = %+v", pending)
	}
	if err := h.Respond(pending[0].ID, interaction.Response{Behavior: "allow", Scope: "always"}); err != nil {
		t.Fatal(err)
	}

	line := make(chan []byte, 1)
	go func() {
		b, _ := bufio.NewReader(r).ReadBytes('\n')
		line <- b
	}()
	select {
	case b := <-line:
		var got struct {
			Type     string `json:"type"`
			Response struct {
				Subtype   string         `json:"subtype"`
				RequestID string         `json:"request_id"`
				Response  map[string]any `json:"response"`
			} `json:"response"`
		}
		if err := json.Unmarshal(b, &got); err != nil {
			t.Fatal(err)
		}
		if got.Type != "control_response" || got.Response.Subtype != "success" || got.Response.RequestID != "req-1" {
			t.Fatalf("response envelope = %s", b)
		}
		if got.Response.Response["behavior"] != "allow" {
			t.Fatalf("decision = %#v", got.Response.Response)
		}
		input, ok := got.Response.Response["updatedInput"].(map[string]any)
		if !ok || input["file_path"] != "/work/a" {
			t.Fatalf("updatedInput = %#v", got.Response.Response["updatedInput"])
		}
		permissions, ok := got.Response.Response["updatedPermissions"].([]any)
		if !ok || len(permissions) != 1 {
			t.Fatalf("updatedPermissions = %#v", got.Response.Response["updatedPermissions"])
		}
	case <-time.After(time.Second):
		t.Fatal("control response timeout")
	}
}

func TestUncheckedAutoModeCallGoesToUser(t *testing.T) {
	h := interaction.New()
	m := New("", "", "", nil, 2, h, nil)
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	p := &process{id: "sid", cwd: "/work", in: w}
	m.handleControlRequest(p, []byte(`{
		"type":"control_request","request_id":"req-1","request":{
			"subtype":"can_use_tool","tool_name":"Bash","tool_use_id":"tool-1",
			"input":{"command":"make"},"auto_mode_unchecked":true,"decision_reason":"No verdict.",
			"permission_suggestions":[{"type":"addRules","behavior":"allow","destination":"session","rules":[{"toolName":"Bash"}]}]
		}}`))
	deadline := time.Now().Add(time.Second)
	for len(h.List()) == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	pending := h.List()
	if len(pending) != 1 || pending[0].AllowAlways || pending[0].Reason != autoUncheckedReason+" No verdict." {
		t.Fatalf("pending = %+v", pending)
	}
	if err := h.Respond(pending[0].ID, interaction.Response{Behavior: "allow"}); err != nil {
		t.Fatal(err)
	}
	if got := readControlResponse(t, r, "req-1"); got["behavior"] != "allow" || got["updatedPermissions"] != nil {
		t.Fatalf("decision = %#v", got)
	}
}

// readControlResponse returns the next control_response's inner response.
func readControlResponse(t *testing.T, r *os.File, requestID string) map[string]any {
	t.Helper()
	line := make(chan []byte, 1)
	go func() {
		b, _ := bufio.NewReader(r).ReadBytes('\n')
		line <- b
	}()
	select {
	case b := <-line:
		var got struct {
			Response struct {
				Subtype   string         `json:"subtype"`
				RequestID string         `json:"request_id"`
				Response  map[string]any `json:"response"`
			} `json:"response"`
		}
		if err := json.Unmarshal(b, &got); err != nil || got.Response.Subtype != "success" || got.Response.RequestID != requestID {
			t.Fatalf("control response = %s", b)
		}
		return got.Response.Response
	case <-time.After(time.Second):
		t.Fatal("control response timeout")
	}
	return nil
}

// Claude hands MCP elicitations to the host; a URL request waits for the user
// even under full approval.
func TestElicitationControlRequest(t *testing.T) {
	h := interaction.New()
	h.SetApproval("sid", core.ApprovalFull)
	m := New("", "", "", nil, 2, h, nil)
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	p := &process{id: "sid", cwd: "/work", in: w}

	m.handleControlRequest(p, []byte(`{"type":"control_request","request_id":"e-1","request":{
		"subtype":"elicitation","mcp_server_name":"billing","message":"Enter a code",
		"requested_schema":{"type":"object","required":["code"],"properties":{"code":{"type":"string"}}}}}`))
	if got := readControlResponse(t, r, "e-1"); got["action"] != "decline" {
		t.Fatalf("form with input = %#v", got)
	}

	m.handleControlRequest(p, []byte(`{"type":"control_request","request_id":"e-2","request":{
		"subtype":"elicitation","mcp_server_name":"billing","message":"Finish checkout",
		"mode":"url","url":"https://example.com/pay","elicitation_id":"x"}}`))
	deadline := time.Now().Add(time.Second)
	for len(h.List()) == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	pending := h.List()
	if len(pending) != 1 || pending[0].Kind != interaction.KindLink || pending[0].ToolName != "MCP: billing" ||
		!strings.Contains(string(pending[0].ToolInput), `"url":"https://example.com/pay"`) {
		t.Fatalf("pending = %+v", pending)
	}
	if err := h.Respond(pending[0].ID, interaction.Response{Behavior: "allow"}); err != nil {
		t.Fatal(err)
	}
	if got := readControlResponse(t, r, "e-2"); got["action"] != "accept" || got["content"] != nil {
		t.Fatalf("url = %#v", got)
	}
}

// The classifier's escalation carries its reason in color and may forbid a
// standing rule.
func TestCanUseToolCarriesPreviewAndReason(t *testing.T) {
	h := interaction.New()
	m := New("", "", "", nil, 2, h, nil)
	_, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	p := &process{id: "sid", cwd: "/work", in: w, done: make(chan struct{})}
	defer close(p.done)
	m.handleControlRequest(p, []byte(`{
		"type":"control_request","request_id":"req-2","request":{
			"subtype":"can_use_tool","tool_name":"Bash","tool_use_id":"tool-2",
			"input":{"command":"rm -rf build"},
			"decision_reason":"\u001b[1mDeletes\u001b[0m files","decision_reason_type":"classifier",
			"suppress_always_allow_rule":true,
			"permission_suggestions":[{"type":"addRules","behavior":"allow","destination":"session","rules":[{"toolName":"Bash"}]}]
		}}`))
	deadline := time.Now().Add(time.Second)
	for len(h.List()) == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	pending := h.List()
	if len(pending) != 1 {
		t.Fatalf("pending = %+v", pending)
	}
	got := pending[0]
	if got.AllowAlways || got.Reason != "Deletes files" || got.Preview == nil || got.Preview.ToolInput != "rm -rf build" {
		t.Fatalf("pending = %+v preview = %+v", got, got.Preview)
	}
}

func TestPermissionPromptToolFlagWhenHandlerConfigured(t *testing.T) {
	bin, log := fakeClaude(t)
	os.Setenv("FAKE_CLAUDE_LOG", log)
	defer os.Unsetenv("FAKE_CLAUDE_LOG")
	m := New(bin, "", "", nil, 4, interaction.New(), nil)
	defer m.Shutdown()
	ch, _, _, _, err := m.Send(context.Background(), "sid", "hello", "/tmp", "", "", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	<-ch
	b, _ := os.ReadFile(log)
	if !strings.Contains(string(b), "--permission-prompt-tool stdio") {
		t.Fatalf("args=%s", b)
	}
}

func TestClaudePermissionControlE2E(t *testing.T) {
	if os.Getenv("USHER_CLAUDE_E2E") == "" {
		t.Skip("set USHER_CLAUDE_E2E=1 to run against the installed Claude CLI")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "edit.txt")
	if err := os.WriteFile(path, []byte("before\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var idBytes [16]byte
	if _, err := rand.Read(idBytes[:]); err != nil {
		t.Fatal(err)
	}
	idBytes[6] = (idBytes[6] & 0x0f) | 0x40
	idBytes[8] = (idBytes[8] & 0x3f) | 0x80
	id := fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		idBytes[0:4], idBytes[4:6], idBytes[6:8], idBytes[8:10], idBytes[10:16])

	h := interaction.New()
	m := New("claude", "", "", []string{"--permission-mode", "default"}, 1, h, nil)
	defer m.Shutdown()
	result, _, _, _, err := m.Send(context.Background(), id,
		"Use Edit to replace the exact text before with after in "+path+", then reply only done.", dir, "", "", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for len(h.List()) == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	pending := h.List()
	if len(pending) != 1 || pending[0].ToolName != "Edit" {
		t.Fatalf("pending permission = %+v", pending)
	}
	if err := h.Respond(pending[0].ID, interaction.Response{Behavior: "allow", Scope: "once"}); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-result:
		if got.IsError {
			t.Fatalf("Claude result = %+v", got)
		}
		if got.ContextWindow <= 0 {
			t.Fatalf("Claude lifecycle lost result runtime metadata: %+v", got)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("Claude result timeout")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != "after\n" {
		t.Fatalf("edited file = %q", b)
	}
}

func TestResumeUsesResumeFlag(t *testing.T) {
	bin, log := fakeClaude(t)
	os.Setenv("FAKE_CLAUDE_LOG", log)
	defer os.Unsetenv("FAKE_CLAUDE_LOG")
	m := New(bin, "", "", nil, 4, nil, nil)
	defer m.Shutdown()
	ch, _, _, _, err := m.Send(context.Background(), "sid", "hello", "/tmp", "", "", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	<-ch
	b, _ := os.ReadFile(log)
	if !strings.Contains(string(b), "--resume sid") {
		t.Fatalf("args=%s", b)
	}
}

// waitTurns polls until the process queue holds n turns.
func waitTurns(t *testing.T, p *process, n int) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for queuedTurns(p) != n {
		if time.Now().After(deadline) {
			t.Fatalf("turn queue = %d, want %d", queuedTurns(p), n)
		}
		time.Sleep(time.Millisecond)
	}
}

func queuedTurns(p *process) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.turns)
}

// A foreign started frame pins the process and keeps its output and result
// away from a user turn queued behind it.
func TestForeignTurnIsTrackedAndDoesNotStealNextResult(t *testing.T) {
	m := New("", "", "", nil, 2, nil, nil)
	p := &process{id: "s", lastUsed: time.Now()}
	m.processes["s"] = p
	r, w := io.Pipe()
	done := make(chan struct{})
	go func() { m.readLoop(p, r); close(done) }()
	_, _ = io.WriteString(w, `{"type":"command_lifecycle","command_uuid":"foreign","state":"started"}`+"\n")
	waitTurns(t, p, 1)
	p.mu.Lock()
	head := p.turns[0]
	p.mu.Unlock()
	if !head.foreign || !head.started || head.uuid != "foreign" {
		t.Fatalf("foreign entry = %+v", head)
	}
	if live := m.LiveSessions(); len(live) != 1 || !live[0].Running {
		t.Fatalf("live = %+v, want running", live)
	}
	user := &turnRequest{done: make(chan Result, 1), deltas: make(chan Delta, 1), uuid: "user-1"}
	p.mu.Lock()
	p.turns = append(p.turns, user)
	p.mu.Unlock()
	_, _ = io.WriteString(w, `{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"foreign"}}}`+"\n"+
		`{"type":"result","subtype":"success"}`+"\n"+
		`{"type":"command_lifecycle","command_uuid":"foreign","state":"completed"}`+"\n"+
		`{"type":"rate_limit_event"}`+"\n")
	select {
	case <-user.done:
		t.Fatal("foreign result was delivered to the user turn")
	case d := <-user.deltas:
		t.Fatalf("foreign delta leaked to the user turn: %+v", d)
	case <-time.After(20 * time.Millisecond):
	}
	waitTurns(t, p, 1)
	_, _ = io.WriteString(w, `{"type":"command_lifecycle","command_uuid":"user-1","state":"completed"}`+"\n")
	select {
	case <-user.done:
	case <-time.After(time.Second):
		t.Fatal("user result not delivered")
	}
	_ = w.Close()
	<-done
	if n := queuedTurns(p); n != 0 {
		t.Fatalf("turn queue stuck: %d", n)
	}
}

// A background subagent's tail after its parent turn has no started frame
// and must not pin the process.
func TestOutputWithoutATurnIsIgnored(t *testing.T) {
	m := New("", "", "", nil, 2, nil, nil)
	p := &process{id: "s", lastUsed: time.Now()}
	r, w := io.Pipe()
	done := make(chan struct{})
	go func() { m.readLoop(p, r); close(done) }()
	_, _ = io.WriteString(w, `{"type":"stream_event","event":{"type":"message_start"}}`+"\n"+
		`{"type":"assistant","message":{"model":"claude-opus-4-7"},"parent_tool_use_id":"toolu_1"}`+"\n"+
		`{"type":"user"}`+"\n"+
		`{"type":"result","subtype":"success"}`+"\n"+
		`{"type":"command_lifecycle","command_uuid":"never-started","state":"completed"}`+"\n")
	_ = w.Close()
	<-done
	if n := queuedTurns(p); n != 0 {
		t.Fatalf("turn queue = %d, want none", n)
	}
}

func TestExtensionsCombineInitAndMCPStatus(t *testing.T) {
	bin, log := fakeClaude(t)
	m := New(bin, `{"hooks":{}}`, "/tmp/h.sock", nil, 4, nil, nil)
	m.processes = map[string]*process{}
	t.Setenv("FAKE_CLAUDE_LOG", log)
	t.Cleanup(m.Shutdown)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if ext, err := m.Extensions(ctx, "sid"); err != nil || ext.Available {
		t.Fatalf("cold session = (%#v, %v), want unavailable", ext, err)
	}
	ch, _, _, _, err := m.Send(ctx, "sid", "hello", "/tmp", "", "", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	<-ch
	if ext, err := m.Extensions(ctx, "sid"); err != nil || ext.Available {
		t.Fatalf("before system/init = (%#v, %v), want unavailable", ext, err)
	}

	m.mu.Lock()
	p := m.processes["sid"]
	m.mu.Unlock()
	p.mu.Lock()
	p.initSeen = true
	p.mu.Unlock()
	if _, err := m.Extensions(ctx, "sid"); err != nil { // the fake emits init here
		t.Fatal(err)
	}
	ext, err := m.Extensions(ctx, "sid")
	if err != nil {
		t.Fatal(err)
	}
	want := backend.Extensions{
		Available:    true,
		MCP:          []backend.MCPServer{{Name: "sentry", Status: "needs-auth"}},
		Plugins:      []backend.Plugin{{Name: "fmt", Version: "1.2.0"}},
		PluginErrors: []string{"bad: no manifest"},
	}
	if !reflect.DeepEqual(ext, want) {
		t.Fatalf("Extensions = %#v, want %#v", ext, want)
	}
}

func TestInitAdvertisesSlashCommands(t *testing.T) {
	m := New("", "", "", nil, 2, nil, nil)
	p := &process{id: "s", lastUsed: time.Now()}
	m.processes["s"] = p
	r, w := io.Pipe()
	done := make(chan struct{})
	go func() { m.readLoop(p, r); close(done) }()
	if commands, complete := m.CommandsIfLive("s"); commands != nil || complete {
		t.Fatalf("catalog before init = (%#v, %v), want (nil, false)", commands, complete)
	}

	_, _ = io.WriteString(w, `{"type":"system","subtype":"init","slash_commands":["compact","/review","simplify","compact","","clear"],"skills":["simplify"]}`+"\n")
	deadline := time.Now().Add(time.Second)
	for len(m.Commands("s")) != 3 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	commands := m.Commands("s")
	want := []Command{
		{Name: "compact", Kind: "command"},
		{Name: "review", Kind: "command"},
		{Name: "simplify", Kind: "skill"},
	}
	if !reflect.DeepEqual(commands, want) {
		t.Fatalf("Commands = %#v, want %#v", commands, want)
	}
	if _, complete := m.CommandsIfLive("s"); !complete {
		t.Fatal("catalog remained incomplete after system/init")
	}

	// Callers receive a copy and cannot corrupt the live catalog.
	commands[0].Name = "changed"
	if got := m.Commands("s")[0].Name; got != "compact" {
		t.Fatalf("Commands returned shared storage: %q", got)
	}
	_ = w.Close()
	<-done
}

func TestLeadingSlashCommandValidation(t *testing.T) {
	commands := []Command{{Name: "compact"}, {Name: "my-skill"}}
	tests := []struct {
		prompt  string
		command string
		known   bool
		parsed  bool
	}{
		{prompt: "/compact", command: "/compact", known: true, parsed: true},
		{prompt: "/my-skill args", command: "/my-skill", known: true, parsed: true},
		{prompt: "/wtf", command: "/wtf", parsed: true},
		// Not parsed as a command, so Send forwards it instead of failing the
		// turn with "unknown command: /home/dev/x.go".
		{prompt: "/home/dev/x.go is broken"},
		{prompt: "//not-a-command"},
		{prompt: "normal prompt"},
		{prompt: " /compact"},
	}
	for _, tt := range tests {
		command, _, parsed := backend.ParseSlashCommand(tt.prompt)
		if command != tt.command || parsed != tt.parsed {
			t.Errorf("ParseSlashCommand(%q) = (%q, %v), want (%q, %v)", tt.prompt, command, parsed, tt.command, tt.parsed)
			continue
		}
		gotKnown := hasCommand(commands, strings.TrimPrefix(command, "/"))
		if parsed && gotKnown != tt.known {
			t.Errorf("known command %q = %v, want %v", command, gotKnown, tt.known)
		}
	}
}

func TestPartialTextDeltaRoutesToCurrentTurn(t *testing.T) {
	m := New("", "", "", nil, 2, nil, nil)
	req := &turnRequest{done: make(chan Result, 1), deltas: make(chan Delta, 2), uuid: "u1"}
	p := &process{id: "s", lastUsed: time.Now(), turns: []*turnRequest{req}}
	r, w := io.Pipe()
	done := make(chan struct{})
	go func() { m.readLoop(p, r); close(done) }()
	_, _ = io.WriteString(w, `{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"hello"}}}`+"\n")
	select {
	case d := <-req.deltas:
		if d.Text != "hello" {
			t.Fatalf("delta = %+v", d)
		}
	case <-time.After(time.Second):
		t.Fatal("delta timeout")
	}
	_, _ = io.WriteString(w, `{"type":"command_lifecycle","command_uuid":"u1","state":"completed"}`+"\n")
	<-req.done
	_ = w.Close()
	<-done
}

func TestLifecycleCarriesResultRuntimeMetadata(t *testing.T) {
	m := New("", "", "", nil, 2, nil, nil)
	req := &turnRequest{done: make(chan Result, 1), deltas: make(chan Delta, 1), uuid: "u1"}
	p := &process{id: "s", lastUsed: time.Now(), turns: []*turnRequest{req}}
	r, w := io.Pipe()
	done := make(chan struct{})
	go func() { m.readLoop(p, r); close(done) }()
	_, _ = io.WriteString(w, `{"type":"command_lifecycle","command_uuid":"u1","state":"started"}`+"\n")
	_, _ = io.WriteString(w, `{"type":"assistant","message":{"model":"claude-opus-4-7"}}`+"\n")
	_, _ = io.WriteString(w, `{"type":"result","subtype":"success","modelUsage":{"claude-sonnet-4-6":{"contextWindow":200000},"claude-opus-4-7":{"contextWindow":1000000}}}`+"\n")
	_, _ = io.WriteString(w, `{"type":"command_lifecycle","command_uuid":"u1","state":"completed"}`+"\n")
	result := <-req.done
	if result.Model != "claude-opus-4-7" || result.ContextWindow != 1000000 {
		t.Fatalf("result runtime = %+v", result)
	}
	_ = w.Close()
	<-done
}

func TestErrorResultPreservesMessageAndSubtypeAtLifecycleEnd(t *testing.T) {
	m := New("", "", "", nil, 1, nil, nil)
	req := &turnRequest{
		done:    make(chan Result, 1),
		deltas:  make(chan Delta, 1),
		uuid:    "u1",
		started: true,
	}
	p := &process{turns: []*turnRequest{req}}
	r, w := io.Pipe()
	done := make(chan struct{})
	go func() { m.readLoop(p, r); close(done) }()
	_, _ = io.WriteString(w, `{"type":"result","subtype":"error_during_execution","is_error":true,"errors":["tool timed out","ENOENT: missing file"]}`+"\n")
	_, _ = io.WriteString(w, `{"type":"command_lifecycle","command_uuid":"u1","state":"completed"}`+"\n")
	got := <-req.done
	if !got.IsError || got.Subtype != "error_during_execution" ||
		got.Error != "tool timed out; ENOENT: missing file" {
		t.Fatalf("result = %+v", got)
	}
	_ = w.Close()
	<-done
}

func TestLateResultDoesNotContaminateUnstartedNextTurn(t *testing.T) {
	req1 := &turnRequest{done: make(chan Result, 1), deltas: make(chan Delta), uuid: "u1", started: true}
	req2 := &turnRequest{done: make(chan Result, 1), deltas: make(chan Delta), uuid: "u2"}
	p := &process{turns: []*turnRequest{req1, req2}}
	m := &Manager{}
	input := strings.NewReader(
		"{\"type\":\"command_lifecycle\",\"command_uuid\":\"u1\",\"state\":\"completed\"}\n" +
			"{\"type\":\"result\",\"modelUsage\":{\"stale\":{\"contextWindow\":123}}}\n" +
			"{\"type\":\"command_lifecycle\",\"command_uuid\":\"u2\",\"state\":\"completed\"}\n")

	m.readLoop(p, input)
	<-req1.done
	if got := <-req2.done; got.ContextWindow != 0 || got.Model == "stale" {
		t.Fatalf("late result contaminated next turn: %+v", got)
	}
}

func TestMaxLiveDoesNotGrowWhenAllProcessesBusy(t *testing.T) {
	m := New("missing", "", "", nil, 1, nil, nil)
	m.processes["busy"] = &process{id: "busy", turns: []*turnRequest{{uuid: "cron", foreign: true}}}
	if _, _, err := m.ensureProcess(context.Background(), "new", "/tmp", "", "", nil, true, false); err == nil {
		t.Fatal("expected max-live busy error")
	}
	if len(m.processes) != 1 {
		t.Fatalf("process count=%d, want hard cap 1", len(m.processes))
	}
}

func TestMaxLiveDoesNotEvictLeasedProcess(t *testing.T) {
	m := New("missing", "", "", nil, 1, nil, nil)
	p := &process{id: "leased"}
	m.processes[p.id] = p
	got, fresh, err := m.ensureProcess(context.Background(), p.id, "/tmp", "", "", nil, true, true)
	if err != nil || got != p || fresh || p.leases != 1 {
		t.Fatalf("leased ensure = (%p, %v, %v), leases=%d; want existing process with one lease", got, fresh, err, p.leases)
	}
	// Assert the reason: spawning the missing binary would also error, which
	// would let this pass even if the lease guard had failed.
	_, _, err = m.ensureProcess(context.Background(), "new", "/tmp", "", "", nil, true, false)
	if err == nil || !strings.Contains(err.Error(), "all busy") {
		t.Fatalf("ensure alongside a leased process = %v, want all busy", err)
	}
	if m.processes[p.id] != p {
		t.Fatal("leased process was evicted")
	}
	releaseProcess(p)
	if p.leases != 0 {
		t.Fatalf("leases after release = %d, want 0", p.leases)
	}
}

func TestRefusedAndDiscardedAreTerminal(t *testing.T) {
	for _, state := range []string{"refused", "discarded"} {
		m := New("", "", "", nil, 2, nil, nil)
		req := &turnRequest{done: make(chan Result, 1), deltas: make(chan Delta, 1), uuid: "u1"}
		p := &process{id: "s", lastUsed: time.Now(), turns: []*turnRequest{req}}
		r, w := io.Pipe()
		done := make(chan struct{})
		go func() { m.readLoop(p, r); close(done) }()
		_, _ = io.WriteString(w, `{"type":"command_lifecycle","command_uuid":"u1","state":"`+state+`"}`+"\n")
		select {
		case got := <-req.done:
			if !got.IsError || got.Subtype != state {
				t.Fatalf("%s result = %+v", state, got)
			}
		case <-time.After(time.Second):
			t.Fatalf("%s did not end the turn", state)
		}
		_ = w.Close()
		<-done
		if n := queuedTurns(p); n != 0 {
			t.Fatalf("turn queue stuck after %s: %d", state, n)
		}
	}
}

func setInterruptGrace(t *testing.T, d time.Duration) {
	t.Helper()
	old := interruptGrace
	interruptGrace = d
	t.Cleanup(func() { interruptGrace = old })
}

// drainedProcess discards stdin so Interrupt's control request does not block.
func drainedProcess(turns ...*turnRequest) *process {
	pr, pw := io.Pipe()
	go func() { _, _ = io.Copy(io.Discard, pr) }()
	return &process{id: "s", in: pw, lastUsed: time.Now(), turns: turns, logger: slog.Default()}
}

func TestInterruptGraceCancelsUnansweredTurn(t *testing.T) {
	setInterruptGrace(t, 20*time.Millisecond)
	m := New("", "", "", nil, 2, nil, nil)
	req := &turnRequest{done: make(chan Result, 1), deltas: make(chan Delta, 1), uuid: "u1", started: true}
	p := drainedProcess(req)
	m.processes["s"] = p
	if err := m.Interrupt("s"); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-req.done:
		if !got.IsError || got.Subtype != "cancelled" {
			t.Fatalf("result = %+v", got)
		}
	case <-time.After(time.Second):
		t.Fatal("interrupt without a lifecycle answer never ended the turn")
	}
	if n := queuedTurns(p); n != 0 {
		t.Fatalf("turn queue stuck: %d", n)
	}
}

func TestInterruptGraceYieldsToLifecycleAnswer(t *testing.T) {
	setInterruptGrace(t, 30*time.Millisecond)
	m := New("", "", "", nil, 2, nil, nil)
	req := &turnRequest{done: make(chan Result, 1), deltas: make(chan Delta, 1), uuid: "u1", started: true}
	p := drainedProcess(req)
	m.processes["s"] = p
	r, w := io.Pipe()
	done := make(chan struct{})
	go func() { m.readLoop(p, r); close(done) }()
	if err := m.Interrupt("s"); err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(w, `{"type":"command_lifecycle","command_uuid":"u1","state":"cancelled"}`+"\n")
	if got := <-req.done; got.Subtype != "cancelled" {
		t.Fatalf("result = %+v", got)
	}
	// A second finish would close req.done twice and panic; wait the window out.
	time.Sleep(80 * time.Millisecond)
	if n := queuedTurns(p); n != 0 {
		t.Fatalf("turn queue = %d", n)
	}
	_ = w.Close()
	<-done
}

func writeFrames(t *testing.T, m *Manager, p *process, frames ...string) {
	t.Helper()
	m.readLoop(p, strings.NewReader(strings.Join(frames, "\n")+"\n"))
}

func TestBackgroundAgentPinsProcessUntilItSettles(t *testing.T) {
	m := New("missing", "", "", nil, 1, nil, nil)
	p := &process{id: "s", lastUsed: time.Now()}
	m.processes["s"] = p
	writeFrames(t, m, p,
		`{"type":"system","subtype":"task_started","task_id":"t1","task_type":"local_agent","description":"explore"}`,
		`{"type":"system","subtype":"task_started","task_id":"sh1","task_type":"local_bash","description":"tail -f"}`)
	// The agent pins the process but is not a turn: the session stays open to input.
	if live := m.LiveSessions(); len(live) != 1 || live[0].Running || live[0].Activity.Agents != 1 {
		t.Fatalf("live = %+v, want idle with one agent", live)
	}
	if _, _, err := m.ensureProcess(context.Background(), "new", "/tmp", "", "", nil, true, false); err == nil || !strings.Contains(err.Error(), "all busy") {
		t.Fatalf("ensure alongside a running agent = %v, want all busy", err)
	}
	writeFrames(t, m, p, `{"type":"system","subtype":"task_notification","task_id":"t1","status":"completed","summary":"done"}`)
	if live := m.LiveSessions(); live[0].Activity.Pins() {
		t.Fatal("still pinned after the agent's notification; the shell task must not count")
	}
}

// Loop timers never reach stdout; the transcript lookup is what keeps an idle
// process with a schedule out of the eviction scan.
func TestScheduledSessionIsNotEvicted(t *testing.T) {
	m := New("missing", "", "", nil, 1, nil, nil)
	p := drainedProcess()
	p.done = make(chan struct{})
	close(p.done) // stop() finds the process already gone
	m.processes["s"] = p
	scheduled := true
	m.SetScheduled(func(id string) bool { return id == "s" && scheduled })
	if _, _, err := m.ensureProcess(context.Background(), "new", "/tmp", "", "", nil, true, false); err == nil || !strings.Contains(err.Error(), "all busy") {
		t.Fatalf("ensure alongside a scheduled session = %v, want all busy", err)
	}
	// Pinned by its schedule, not running: the pin must not surface as a turn.
	if live := m.LiveSessions(); len(live) != 1 || live[0].Running {
		t.Fatalf("live = %+v, want idle", live)
	}
	scheduled = false
	// The spawn itself fails (no binary), but only after the idle process was evicted.
	_, _, _ = m.ensureProcess(context.Background(), "new", "/tmp", "", "", nil, true, false)
	if m.Has("s") {
		t.Fatal("unscheduled idle process survived the scan")
	}
}

func TestTaskUpdatedTerminalStatusReleasesProcess(t *testing.T) {
	m := New("", "", "", nil, 1, nil, nil)
	p := &process{id: "s", lastUsed: time.Now()}
	writeFrames(t, m, p,
		`{"type":"system","subtype":"task_started","task_id":"t1","task_type":"local_workflow","description":"w"}`,
		`{"type":"system","subtype":"task_updated","task_id":"t1","patch":{"status":"running"}}`)
	p.mu.Lock()
	busy := p.busy()
	p.mu.Unlock()
	if !busy {
		t.Fatal("a running patch released the task")
	}
	writeFrames(t, m, p, `{"type":"system","subtype":"task_updated","task_id":"t1","patch":{"status":"killed"}}`)
	p.mu.Lock()
	busy = p.busy()
	p.mu.Unlock()
	if busy {
		t.Fatal("terminal patch did not release the task")
	}
}

// Send can queue a request before the foreign started frame is read; the
// foreign turn is the one running and must go ahead of it.
func TestForeignStartedReadAfterSendGoesAheadOfUnstartedRequest(t *testing.T) {
	m := New("", "", "", nil, 2, nil, nil)
	user := &turnRequest{done: make(chan Result, 1), deltas: make(chan Delta, 4), uuid: "user-1"}
	p := &process{id: "s", lastUsed: time.Now(), turns: []*turnRequest{user}}
	r, w := io.Pipe()
	done := make(chan struct{})
	go func() { m.readLoop(p, r); close(done) }()
	_, _ = io.WriteString(w, `{"type":"command_lifecycle","command_uuid":"foreign","state":"started"}`+"\n")
	waitTurns(t, p, 2)
	p.mu.Lock()
	order := []bool{p.turns[0].foreign, p.turns[1].foreign}
	p.mu.Unlock()
	if !order[0] || order[1] {
		t.Fatalf("queue order foreign=%v, want the foreign turn first", order)
	}
	_, _ = io.WriteString(w, `{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"foreign"}}}`+"\n"+
		`{"type":"assistant","message":{"model":"foreign-model"}}`+"\n"+
		`{"type":"result","subtype":"success"}`+"\n"+
		`{"type":"command_lifecycle","command_uuid":"foreign","state":"completed"}`+"\n")
	waitTurns(t, p, 1)
	select {
	case d := <-user.deltas:
		t.Fatalf("foreign delta reached the queued user turn: %+v", d)
	default:
	}
	_, _ = io.WriteString(w, `{"type":"command_lifecycle","command_uuid":"user-1","state":"started"}`+"\n"+
		`{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"mine"}}}`+"\n"+
		`{"type":"assistant","message":{"model":"my-model"}}`+"\n"+
		`{"type":"command_lifecycle","command_uuid":"user-1","state":"completed"}`+"\n")
	got := <-user.done
	if got.Model != "my-model" {
		t.Fatalf("user result model = %q, want the user turn's own model", got.Model)
	}
	if d := <-user.deltas; d.Text != "mine" {
		t.Fatalf("user delta = %+v", d)
	}
	_ = w.Close()
	<-done
}

// started for a foreign turn while a user turn is mid-flight means Claude
// folded it into that turn: the running user turn keeps the head.
func TestForeignStartedDuringRunningTurnStaysBehindIt(t *testing.T) {
	m := New("", "", "", nil, 2, nil, nil)
	running := &turnRequest{done: make(chan Result, 1), deltas: make(chan Delta, 4), uuid: "u1", started: true}
	queued := &turnRequest{done: make(chan Result, 1), deltas: make(chan Delta, 4), uuid: "u2"}
	p := &process{id: "s", lastUsed: time.Now(), turns: []*turnRequest{running, queued}}
	writeFrames(t, m, p,
		`{"type":"command_lifecycle","command_uuid":"foreign","state":"started"}`,
		`{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"still u1"}}}`)
	if got := []string{p.turns[0].uuid, p.turns[1].uuid, p.turns[2].uuid}; got[0] != "u1" || got[1] != "foreign" || got[2] != "u2" {
		t.Fatalf("queue order = %v, want u1, foreign, u2", got)
	}
	if d := <-running.deltas; d.Text != "still u1" {
		t.Fatalf("running turn delta = %+v", d)
	}
}

// A background shell reports like any task but is not one the SDK waits on.
func TestBackgroundShellHoldsProcess(t *testing.T) {
	p := &process{id: "s", lastUsed: time.Now()}
	held := func() bool { p.mu.Lock(); defer p.mu.Unlock(); return p.busy() }
	trackTask(p, "task_started", "b1", "local_bash", "")
	if !held() || len(p.tasks) != 0 {
		t.Fatalf("held=%v tasks=%d, want held with no agent task", held(), len(p.tasks))
	}
	trackTask(p, "task_updated", "b1", "", "completed")
	if held() {
		t.Fatal("exited shell still holds the process")
	}
}

func TestReapIdleSparesScheduledAndBackgroundWork(t *testing.T) {
	m := New("missing", "", "", nil, 8, nil, nil)
	defer m.Shutdown()
	now := time.Now()
	add := func(id string) *process {
		p := drainedProcess()
		p.id, p.lastUsed = id, now.Add(-time.Hour)
		p.done = make(chan struct{})
		close(p.done) // stop() finds the process already gone
		m.processes[id] = p
		return p
	}
	add("idle")
	add("loop")
	add("agent").tasks = map[string]struct{}{"t1": {}}
	trackTask(add("shell"), "task_started", "b1", "local_bash", "")
	m.SetScheduled(func(id string) bool { return id == "loop" })
	live := func(want map[string]bool) {
		t.Helper()
		for id, w := range want {
			if m.Has(id) != w {
				t.Errorf("%s live = %v, want %v", id, m.Has(id), w)
			}
		}
	}

	m.reapIdle(now, time.Minute)
	live(map[string]bool{"idle": true, "loop": true, "agent": true, "shell": true})
	m.reapIdle(now.Add(2*time.Minute), time.Minute)
	live(map[string]bool{"idle": false, "loop": true, "agent": true, "shell": true})
	trackTask(m.processes["shell"], "task_notification", "b1", "", "")
	m.reapIdle(now.Add(3*time.Minute), time.Minute)
	live(map[string]bool{"shell": true})
	m.reapIdle(now.Add(5*time.Minute), time.Minute)
	live(map[string]bool{"loop": true, "agent": true, "shell": false})
}

// Claude's own switches are recorded; a report that matches the recorded approval,
// as default does for full, leaves it alone.
func TestObserveMode(t *testing.T) {
	h := interaction.New()
	m := New("", "", "", nil, 2, h, nil)
	h.SetApproval("s", core.ApprovalFull)
	m.observeMode("s", "default")
	if got := h.Approval("s"); got != core.ApprovalFull {
		t.Fatalf("default over full = %q, want full kept", got)
	}
	m.observeMode("s", "auto")
	if got := h.Approval("s"); got != core.ApprovalAuto {
		t.Fatalf("after auto report = %q", got)
	}
	m.observeMode("s", "plan")
	if got := h.Approval("s"); got != core.ApprovalAuto {
		t.Fatalf("plan report changed the approval to %q", got)
	}
}

func TestRefusalFallbackReplacesSwitchedModel(t *testing.T) {
	m := New("missing", "", "", nil, 1, nil, nil)
	p := &process{id: "s", lastUsed: time.Now(), logger: slog.Default()}
	m.processes["s"] = p
	m.runtimes["s"] = Runtime{Model: "claude-opus-5-5", Effort: "high"}
	writeFrames(t, m, p,
		`{"type":"system","subtype":"model_refusal_fallback","scope":"local","original_model":"claude-opus-5-5","fallback_model":"claude-haiku-5-5"}`)
	if got := m.runtimes["s"]; got.Model != "claude-opus-5-5" {
		t.Fatalf("local fallback changed the session model: %+v", got)
	}
	writeFrames(t, m, p,
		`{"type":"system","subtype":"model_refusal_fallback","scope":"session","original_model":"claude-opus-5-5","fallback_model":"claude-sonnet-5-5"}`)
	if got := m.runtimes["s"]; got != (Runtime{Model: "claude-sonnet-5-5", Effort: "high"}) {
		t.Fatalf("runtime = %+v", got)
	}
}

// A command Claude folds into its own turn is tracked through its lifecycle
// frames, and the idle callback fires once, when the hosting turn ends.
func TestFoldedCommandInSelfStartedTurnThenIdle(t *testing.T) {
	m := New("", "", "", nil, 2, nil, nil)
	idle := make(chan string, 2)
	m.SetTurnHook(func(id string, running bool) {
		if !running {
			idle <- id
		}
	})
	p := &process{id: "s", lastUsed: time.Now()}
	m.processes["s"] = p
	r, w := io.Pipe()
	go m.readLoop(p, r)

	_, _ = io.WriteString(w, `{"type":"command_lifecycle","command_uuid":"notif","state":"started"}`+"\n")
	waitTurns(t, p, 1)
	if !m.Busy("s") {
		t.Fatal("not busy during Claude's own turn")
	}
	_, _ = io.WriteString(w, `{"type":"command_lifecycle","command_uuid":"folded","state":"queued"}`+"\n"+
		`{"type":"command_lifecycle","command_uuid":"folded","state":"started"}`+"\n"+
		`{"type":"command_lifecycle","command_uuid":"folded","state":"completed"}`+"\n")
	waitTurns(t, p, 1)
	select {
	case <-idle:
		t.Fatal("idle while the hosting turn still runs")
	case <-time.After(20 * time.Millisecond):
	}
	_, _ = io.WriteString(w, `{"type":"command_lifecycle","command_uuid":"notif","state":"completed"}`+"\n")
	select {
	case id := <-idle:
		if id != "s" || m.Busy("s") {
			t.Fatalf("idle %q busy=%v", id, m.Busy("s"))
		}
	case <-time.After(time.Second):
		t.Fatal("no idle callback")
	}
	_ = w.Close()
}

// A task-notification turn sends no lifecycle frames: system/init opens it and
// its result closes it.
func TestUnframedTurnTrackedFromInitToResult(t *testing.T) {
	m := New("", "", "", nil, 2, nil, nil)
	idle := make(chan string, 1)
	started := make(chan string, 1)
	m.SetTurnHook(func(id string, running bool) {
		if running {
			started <- id
		} else {
			idle <- id
		}
	})
	p := &process{id: "s", lastUsed: time.Now(), initDone: make(chan struct{})}
	m.processes["s"] = p
	r, w := io.Pipe()
	go m.readLoop(p, r)
	_, _ = io.WriteString(w, `{"type":"system","subtype":"init"}`+"\n")
	waitTurns(t, p, 1)
	if !m.Busy("s") {
		t.Fatal("not busy on a task-notification turn")
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("no start reported for the task-notification turn")
	}
	_, _ = io.WriteString(w, `{"type":"result","subtype":"success"}`+"\n")
	select {
	case <-idle:
	case <-time.After(time.Second):
		t.Fatal("no idle callback")
	}
	if m.Busy("s") {
		t.Fatal("still busy after the result")
	}
	_ = w.Close()
}

// An usher turn ending after its send was already released (a cancel) still
// reports the worker idle, so a queue behind it wakes.
func TestCancelledUsherTurnReportsIdle(t *testing.T) {
	m := New("", "", "", nil, 2, nil, nil)
	idle := make(chan string, 1)
	m.SetTurnHook(func(id string, running bool) {
		if !running {
			idle <- id
		}
	})
	user := &turnRequest{done: make(chan Result, 1), deltas: make(chan Delta, 1), uuid: "u1", started: true}
	p := &process{id: "s", lastUsed: time.Now(), turns: []*turnRequest{user}}
	m.processes["s"] = p
	r, w := io.Pipe()
	go m.readLoop(p, r)
	_, _ = io.WriteString(w, `{"type":"result","subtype":"error_during_execution"}`+"\n"+
		`{"type":"command_lifecycle","command_uuid":"u1","state":"cancelled"}`+"\n")
	select {
	case <-idle:
	case <-time.After(time.Second):
		t.Fatal("no idle after the cancelled usher turn")
	}
	_ = w.Close()
}
