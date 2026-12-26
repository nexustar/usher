package agy

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nexustar/usher/pkg/acp"
	"github.com/nexustar/usher/pkg/backend"
	"github.com/nexustar/usher/pkg/core"
	"github.com/nexustar/usher/pkg/interaction"
)

// The test binary stands in for `agy acp` when fakeAgentEnv names the brain
// directory it should log to.
const fakeAgentEnv = "USHER_FAKE_AGY_ROOT"

func TestMain(m *testing.M) {
	if root := os.Getenv(fakeAgentEnv); root != "" {
		if len(os.Args) > 1 && os.Args[1] == "-p" {
			fmt.Println(fakeUsage)
		} else if len(os.Args) > 1 && os.Args[1] == "conversations" {
			fakeClean(root, os.Args[2:])
		} else {
			fakeAgent(root)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

var fakeConfig = []acp.ConfigOption{
	{ID: optModel, CurrentValue: "m1", Options: []acp.ConfigValue{{Value: "m1", Name: "Model One"}}},
	{ID: optEffort, CurrentValue: "high", Options: []acp.ConfigValue{{Value: "low"}, {Value: "high"}}},
	{ID: optMode, CurrentValue: modeDefault, Options: []acp.ConfigValue{{Value: modeDefault}, {Value: modeAuto}}},
}

// fakeUsage answers `agy -p /usage --output-format json`.
var fakeUsage = `{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[` +
	`{"id":"w","name":"Weekly","window":"weekly","remaining_fraction":0,"reset_time":"` +
	time.Now().Add(48*time.Hour).UTC().Format(time.RFC3339) + `"}]}]}}}`

// fakeClean is `agy conversations clean --yes <id>`: like agy's, it matches id
// prefixes and leaves the transcripts.
func fakeClean(root string, args []string) {
	if len(args) != 3 || args[0] != "clean" || args[1] != "--yes" {
		os.Exit(2)
	}
	dbs, _ := filepath.Glob(filepath.Join(filepath.Dir(root), "conversations", args[2]+"*.db"))
	for _, db := range dbs {
		if b, _ := os.ReadFile(db); string(b) == "locked" {
			fmt.Fprintln(os.Stderr, "Error: database is locked")
			os.Exit(1)
		}
		_ = os.Remove(db)
	}
}

// fakeAgent speaks just enough ACP: one conversation "c1". A prompt
// containing "perm" asks permission first; "slow" waits for session/cancel;
// "long" runs until the next prompt steers it, which agy answers by ending
// the earlier prompt at once; "quota" fails on the account's limit.
func fakeAgent(root string) {
	var mu sync.Mutex
	enc := json.NewEncoder(os.Stdout)
	send := func(v any) { mu.Lock(); _ = enc.Encode(v); mu.Unlock() }
	path := TranscriptPath(root, "c1")
	step := 0
	logStep := func(fields map[string]any) {
		fields["step_index"], fields["created_at"] = step, time.Now().UTC().Format(time.RFC3339)
		step++
		b, _ := json.Marshal(fields)
		// Not at startup: a process only listing conversations can outlive
		// the test and would race its TempDir cleanup.
		_ = os.MkdirAll(filepath.Dir(path), 0o700)
		f, _ := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		_, _ = f.Write(append(b, '\n'))
		_ = f.Close()
	}
	replies := map[string]chan json.RawMessage{}
	cancel := make(chan struct{}, 1)
	steered := make(chan struct{}, 1)
	effort, mode := "high", modeDefault
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		var m struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
			Result json.RawMessage `json:"result"`
		}
		_ = json.Unmarshal(sc.Bytes(), &m)
		if m.Method == "" {
			mu.Lock()
			ch := replies[string(m.ID)]
			mu.Unlock()
			if ch != nil {
				ch <- m.Result
			}
			continue
		}
		reply := func(result any) { send(map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": result}) }
		switch m.Method {
		case "initialize":
			reply(map[string]any{"protocolVersion": 1})
		case "session/new", "session/resume":
			var p acp.NewSessionParams
			_ = json.Unmarshal(m.Params, &p)
			if p.Meta != nil {
				fmt.Fprintln(os.Stderr, "system prompt set")
			}
			reply(map[string]any{"sessionId": "c1", "configOptions": fakeConfig})
			send(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": "c1",
				"update": map[string]any{"sessionUpdate": "available_commands_update", "availableCommands": []any{map[string]string{"name": "compact"}}}}})
		case "session/set_config_option":
			var p acp.SetConfigOptionParams
			_ = json.Unmarshal(m.Params, &p)
			if p.ConfigID == optEffort {
				effort = p.Value
			}
			if p.ConfigID == optMode {
				mode = p.Value
			}
			opts := append([]acp.ConfigOption(nil), fakeConfig...)
			opts[1].CurrentValue, opts[2].CurrentValue = effort, mode
			reply(map[string]any{"configOptions": opts})
		case "session/fork":
			var p struct {
				SessionID string `json:"sessionId"`
				Meta      struct {
					Jetbrains struct {
						Air struct {
							Fork struct {
								MessageID string `json:"messageId"`
							} `json:"fork"`
						} `json:"air"`
					} `json:"jetbrains"`
				} `json:"_meta"`
			}
			_ = json.Unmarshal(m.Params, &p)
			reply(map[string]any{"sessionId": p.SessionID + "-" + p.Meta.Jetbrains.Air.Fork.MessageID})
		case "session/cancel":
			cancel <- struct{}{}
		case "session/prompt":
			var p acp.PromptParams
			_ = json.Unmarshal(m.Params, &p)
			text := p.Prompt[0].Text
			select {
			case steered <- struct{}{}:
			default:
			}
			go func() {
				logStep(map[string]any{"type": typeUserInput, "source": sourceUser, "content": "<USER_REQUEST>\n" + text + "\n</USER_REQUEST>"})
				update := func(u map[string]any) {
					send(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": "c1", "update": u}})
				}
				answer := "ok"
				if strings.Contains(text, "perm") {
					ch := make(chan json.RawMessage, 1)
					mu.Lock()
					replies[`"p1"`] = ch
					mu.Unlock()
					send(map[string]any{"jsonrpc": "2.0", "id": "p1", "method": "session/request_permission", "params": map[string]any{
						"sessionId": "c1",
						"toolCall":  map[string]any{"toolCallId": "t1", "title": "rm x", "kind": "execute", "name": "run_command", "args": map[string]any{"CommandLine": "rm x"}},
						"options": []map[string]string{
							{"optionId": "yes", "name": "Allow", "kind": acp.AllowOnce},
							{"optionId": "no", "name": "Deny", "kind": acp.RejectOnce},
						},
					}})
					var res acp.PermissionResult
					_ = json.Unmarshal(<-ch, &res)
					answer = "permission:" + res.Outcome.OptionID
				}
				if strings.Contains(text, "long") {
					<-steered // our own arrival
					select {
					case <-steered:
						reply(map[string]any{"stopReason": acp.StopEndTurn})
						return
					case <-time.After(10 * time.Second):
					}
				}
				if strings.Contains(text, "quota") {
					logStep(map[string]any{"type": typeError, "source": "SYSTEM", "error": "You have exhausted your quota on this model."})
					reply(map[string]any{"stopReason": acp.StopEndTurn})
					return
				}
				if strings.Contains(text, "slow") {
					select {
					case <-cancel:
						reply(map[string]any{"stopReason": acp.StopCancelled})
						return
					case <-time.After(10 * time.Second):
					}
				}
				update(map[string]any{"sessionUpdate": acp.UpdateAgentMessageChunk, "content": map[string]string{"type": "text", "text": answer}})
				update(map[string]any{"sessionUpdate": acp.UpdateUsage, "used": 100, "size": 1000})
				// The reply may beat the last step to the transcript.
				reply(map[string]any{"stopReason": acp.StopEndTurn})
				time.Sleep(50 * time.Millisecond)
				logStep(map[string]any{"type": typeResponse, "source": "MODEL", "model": "m1-" + effort, "content": answer})
			}()
		default:
			send(map[string]any{"jsonrpc": "2.0", "id": m.ID, "error": map[string]any{"code": -32601, "message": "nope"}})
		}
	}
}

func testRuntime(t *testing.T) (*Runtime, string) {
	t.Helper()
	root := t.TempDir()
	t.Setenv(fakeAgentEnv, root)
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	r := NewRuntime(bin, root, 2, Models{Path: filepath.Join(root, "models.json")}, NewIndex(bin, logger), interaction.New(), logger)
	t.Cleanup(r.Shutdown)
	return r, root
}

func collect(t *testing.T, ch <-chan backend.Event) []backend.Event {
	t.Helper()
	var out []backend.Event
	timeout := time.After(15 * time.Second)
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				return out
			}
			out = append(out, ev)
		case <-timeout:
			t.Fatalf("timed out after %d events", len(out))
		}
	}
}

func types(evs []backend.Event) []string {
	var out []string
	for _, ev := range evs {
		out = append(out, ev.Type)
	}
	return out
}

func TestStartStreamsTurn(t *testing.T) {
	r, root := testRuntime(t)
	ctx := context.Background()
	id, ch, err := r.Start(ctx, backend.StartRequest{Cwd: t.TempDir(), Prompt: "hello", Effort: "low", AppendSystemPrompt: "extra"})
	if err != nil {
		t.Fatal(err)
	}
	if id != "c1" {
		t.Fatalf("id = %q", id)
	}
	evs := collect(t, ch)
	got := strings.Join(types(evs), " ")
	// Tailed steps and live updates interleave by timing; the response step
	// lands after the reply and must still be tailed before the end.
	for _, typ := range []string{typeUserInput, backend.EventTurnDelta} {
		if !strings.Contains(got, typ) {
			t.Errorf("no %s in %s", typ, got)
		}
	}
	if !strings.HasPrefix(got, backend.EventTurnStarted) ||
		!strings.HasSuffix(got, "PLANNER_RESPONSE session.runtime turn.ended") {
		t.Fatalf("events = %s", got)
	}
	var rt core.SessionRuntime
	_ = json.Unmarshal(evs[len(evs)-2].Raw, &rt)
	if rt.Model != "m1" || rt.Effort != "low" {
		t.Errorf("runtime = %+v", rt)
	}
	if !r.Has("c1") {
		t.Error("worker not live after the turn")
	}
	items, _ := r.ComposerItems(ctx, "c1", "")
	if !items.Available || len(items.Items) != 1 || items.Items[0].Name != "compact" {
		t.Errorf("composer = %+v", items)
	}
	models, _ := r.models.Models(ctx)
	if len(models) != 1 || models[0].ID != "m1" || len(models[0].ThinkingLevels) != 2 {
		t.Errorf("models = %+v", models)
	}
	if _, err := os.Stat(TranscriptPath(root, "c1")); err != nil {
		t.Error(err)
	}
}

func TestPermissionGoesToUser(t *testing.T) {
	r, _ := testRuntime(t)
	ctx := context.Background()
	_, ch, err := r.Start(ctx, backend.StartRequest{Cwd: t.TempDir(), Prompt: "perm please"})
	if err != nil {
		t.Fatal(err)
	}
	var pending interaction.Pending
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if list := r.interactions.List(); len(list) > 0 {
			pending = list[0]
			break
		}
	}
	if pending.ID == "" {
		t.Fatal("no pending interaction")
	}
	if pending.Kind != interaction.KindPermission || pending.ToolName != "run_command" || pending.Preview == nil || pending.Preview.ToolTarget != "rm x" {
		t.Fatalf("pending = %+v", pending)
	}
	if err := r.interactions.Respond(pending.ID, interaction.Response{Behavior: "deny"}); err != nil {
		t.Fatal(err)
	}
	var text string
	for _, ev := range collect(t, ch) {
		if ev.Type == backend.EventTurnDelta {
			var d backend.PartDeltaPayload
			_ = json.Unmarshal(ev.Raw, &d)
			text += d.Delta
		}
	}
	if text != "permission:no" {
		t.Fatalf("agent saw %q", text)
	}
}

func TestCancelEndsTurnAborted(t *testing.T) {
	r, _ := testRuntime(t)
	cwd := t.TempDir()
	_, ch, err := r.Start(context.Background(), backend.StartRequest{Cwd: cwd, Prompt: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	collect(t, ch)
	ctx, cancel := context.WithCancel(context.Background())
	ch, err = r.Send(ctx, backend.SendRequest{SessionID: "c1", Prompt: "slow", Cwd: cwd})
	if err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(300*time.Millisecond, cancel)
	evs := collect(t, ch)
	var failed string
	for _, ev := range evs {
		if ev.Type == backend.EventTurnFailed {
			failed = string(ev.Raw)
		}
	}
	if !strings.Contains(failed, backend.AbortedTurnMessage) || evs[len(evs)-1].Type != backend.EventTurnEnded {
		t.Fatalf("events = %v failed=%s", types(evs), failed)
	}
}

func TestSendResumesColdSession(t *testing.T) {
	r, _ := testRuntime(t)
	cwd := t.TempDir()
	if err := r.SetRuntime(context.Background(), "c1", cwd, "", "low"); err != nil {
		t.Fatal(err)
	}
	ch, err := r.Send(context.Background(), backend.SendRequest{SessionID: "c1", Prompt: "again", Cwd: cwd})
	if err != nil {
		t.Fatal(err)
	}
	evs := collect(t, ch)
	if evs[len(evs)-1].Type != backend.EventTurnEnded {
		t.Fatalf("events = %v", types(evs))
	}
	var rt core.SessionRuntime
	_ = json.Unmarshal(evs[len(evs)-2].Raw, &rt)
	if rt.Effort != "low" {
		t.Errorf("switch not applied: %+v", rt)
	}
	if err := r.Kill("c1"); err != nil || r.Has("c1") {
		t.Fatalf("kill: %v", err)
	}
}

func TestRouterRefused(t *testing.T) {
	r, _ := testRuntime(t)
	if _, _, err := r.Start(context.Background(), backend.StartRequest{Cwd: t.TempDir(), Prompt: "x", Router: true}); err == nil {
		t.Fatal("router session started")
	}
}

func TestPermissionMapping(t *testing.T) {
	opts := []acp.PermissionOption{{OptionID: "a1", Kind: acp.AllowOnce}, {OptionID: "aa", Kind: acp.AllowAlways}, {OptionID: "r1", Kind: acp.RejectOnce}}
	for _, c := range []struct {
		d    interaction.Response
		want string
	}{
		{interaction.Response{Behavior: "allow"}, "a1"},
		{interaction.Response{Behavior: "allow", Scope: "always"}, "aa"},
		{interaction.Response{Behavior: "deny"}, "r1"},
	} {
		if got := permissionAnswer(opts, c.d).Outcome.OptionID; got != c.want {
			t.Errorf("%+v -> %q, want %q", c.d, got, c.want)
		}
	}
	ev := permissionRequest(acp.RequestPermissionParams{SessionID: "s", Options: opts,
		ToolCall: acp.ToolCall{ToolCallID: "t", Name: "write_file", Args: json.RawMessage(`{"Path":"/a"}`)}}, "/")
	if ev.Kind != interaction.KindPermission || !ev.AllowAlways || ev.Preview.ToolTarget != "/a" {
		t.Errorf("permission request = %+v", ev)
	}
	if got := permissionAnswer([]acp.PermissionOption{{OptionID: "x", Kind: "other"}}, interaction.Response{Behavior: "allow"}); got.Outcome.Outcome != "cancelled" {
		t.Errorf("unknown options -> %+v", got)
	}
}

func TestBypassSandboxSaysSo(t *testing.T) {
	ev := permissionRequest(acp.RequestPermissionParams{ToolCall: acp.ToolCall{Name: "run_command",
		Args: json.RawMessage(`{"BypassSandbox":true,"CommandLine":"make"}`)}}, "/")
	if ev.Reason == "" || ev.Preview.ToolTarget != "make" {
		t.Errorf("permission request = %+v", ev)
	}
}

func liveMode(r *Runtime, id string) string {
	r.mu.Lock()
	w := r.workers[id]
	r.mu.Unlock()
	return w.option(optMode)
}

func TestApprovalSwitchesMode(t *testing.T) {
	r, _ := testRuntime(t)
	ctx, cwd := context.Background(), t.TempDir()
	_, ch, err := r.Start(ctx, backend.StartRequest{Cwd: cwd, Prompt: "hi", Approval: core.ApprovalAuto})
	if err != nil {
		t.Fatal(err)
	}
	collect(t, ch)
	if got := liveMode(r, "c1"); got != modeAuto {
		t.Fatalf("mode after start = %q", got)
	}
	for _, c := range []struct{ approval, mode string }{
		{core.ApprovalFull, modeDefault}, {core.ApprovalAuto, modeAuto}, {core.ApprovalAsk, modeDefault}, {core.ApprovalAuto, modeAuto},
	} {
		r.interactions.SetApproval("c1", c.approval)
		if err := r.SetApproval(ctx, "c1", c.approval); err != nil {
			t.Fatal(err)
		}
		if got := liveMode(r, "c1"); got != c.mode {
			t.Fatalf("mode in %s = %q, want %q", c.approval, got, c.mode)
		}
	}
	// A respawned worker starts in agy's default mode and is put back.
	if err := r.Kill("c1"); err != nil {
		t.Fatal(err)
	}
	if err := r.Resume(ctx, backend.ResumeRequest{SessionID: "c1", Cwd: cwd}); err != nil {
		t.Fatal(err)
	}
	if got := liveMode(r, "c1"); got != modeAuto {
		t.Fatalf("mode after resume = %q", got)
	}
}

func TestForkKeepsHistoryThroughTurn(t *testing.T) {
	r, root := testRuntime(t)
	r.index.Put("c1", t.TempDir())
	step := func(n int, typ string) string { return fmt.Sprintf(`{"step_index":%d,"type":"%s"}`+"\n", n, typ) }
	first := step(0, typeUserInput) + step(1, typeResponse) + step(2, typeToolOut) + step(3, typeResponse)
	all := first + step(4, typeUserInput) + step(5, typeResponse)
	path := TranscriptPath(root, "c1")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(all), 0o600); err != nil {
		t.Fatal(err)
	}
	for after, want := range map[string]string{"1": first, "3": first, "5": all} {
		id, newPath, err := r.Fork(context.Background(), "c1", path, after)
		if err != nil {
			t.Fatal(err)
		}
		if id != "c1-step-"+after || newPath != TranscriptPath(root, id) {
			t.Errorf("fork at %s = %q, %q", after, id, newPath)
		}
		if got, _ := os.ReadFile(newPath); string(got) != want {
			t.Errorf("fork at %s holds:\n%s", after, got)
		}
	}
	for _, after := range []string{"", "9", "x"} {
		if _, _, err := r.Fork(context.Background(), "c1", path, after); err == nil {
			t.Errorf("forked at %q", after)
		}
	}
}

func TestSteerJoinsRunningTurn(t *testing.T) {
	r, _ := testRuntime(t)
	ctx := context.Background()
	_, ch, err := r.Start(ctx, backend.StartRequest{Cwd: t.TempDir(), Prompt: "long task"})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	if err := r.Steer(ctx, "c1", "steer: wrap up"); err != nil {
		t.Fatal(err)
	}
	// The first prompt's early reply must not end the turn: the steer's
	// reply does, after its response is tailed.
	evs := collect(t, ch)
	got := strings.Join(types(evs), " ")
	if strings.Count(got, typeUserInput) != 2 || !strings.HasSuffix(got, "PLANNER_RESPONSE session.runtime turn.ended") ||
		strings.Count(got, backend.EventTurnEnded) != 1 {
		t.Fatalf("events = %s", got)
	}
	if err := r.Steer(ctx, "c1", "late"); err == nil {
		t.Fatal("steered a finished turn")
	}
}

func TestQuotaErrorReportsLimit(t *testing.T) {
	r, _ := testRuntime(t)
	_, ch, err := r.Start(context.Background(), backend.StartRequest{Cwd: t.TempDir(), Prompt: "quota"})
	if err != nil {
		t.Fatal(err)
	}
	var limit backend.UsageLimitPayload
	for _, ev := range collect(t, ch) {
		if ev.Type == backend.EventTurnLimited {
			_ = json.Unmarshal(ev.Raw, &limit)
		}
	}
	if d := time.Until(time.Unix(limit.ResetsAt, 0)); d < 47*time.Hour || d > 49*time.Hour {
		t.Fatalf("resets in %v", d)
	}
}

func TestUsage(t *testing.T) {
	r, _ := testRuntime(t)
	u, err := r.Usage(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	if len(u.Windows) != 1 || u.Windows[0].Minutes != 7*24*60 || u.Windows[0].UsedPercent != 100 || u.Windows[0].Model != "" ||
		u.Account == nil || !u.Account.SignedIn || u.Account.Method != "google" {
		t.Fatalf("usage = %+v", u)
	}
	cached, _ := r.Usage(context.Background(), false)
	if len(cached.Windows) != 1 {
		t.Fatalf("cached = %+v", cached)
	}
}

func TestWindowMinutesAndQuota(t *testing.T) {
	for in, want := range map[string]int{"weekly": 10080, "daily": 1440, "5h": 300, "5-hour": 300, "odd": 0} {
		if got := windowMinutes(in); got != want {
			t.Errorf("windowMinutes(%q) = %d", in, got)
		}
	}
	if !quotaError("You have exhausted your quota on this model.") || quotaError("API error (attempt 1): 503") {
		t.Error("quotaError")
	}
}

func TestExhaustedNeedsEmptyBucket(t *testing.T) {
	var rep usageReport
	at := time.Now().Add(time.Hour).UTC()
	rep.Command.Data.Groups = append(rep.Command.Data.Groups, struct {
		Name    string        `json:"name"`
		Buckets []usageBucket `json:"buckets"`
	}{Buckets: []usageBucket{{Window: "weekly", Remaining: 0.4, ResetTime: at}}})
	if !rep.exhausted().IsZero() {
		t.Fatal("a bucket with room reported exhausted")
	}
	rep.Command.Data.Groups[0].Buckets[0].Remaining = 0
	if !rep.exhausted().Equal(at) {
		t.Fatal("empty bucket not reported")
	}
}

func TestListedPath(t *testing.T) {
	for in, want := range map[string]string{
		"/tmp/agy-probe/my%20project": "/tmp/agy-probe/my project",
		"/tmp/my%2520project":         "/tmp/my%20project",
		"/tmp/a%2Fb":                  "/tmp/a%2Fb",
		"/tmp/bad%zz":                 "/tmp/bad%zz",
		"/plain/path":                 "/plain/path",
	} {
		if got := listedPath(in); got != want {
			t.Errorf("listedPath(%q) = %q, want %q", in, got, want)
		}
	}
}

// agy resumes on its default thinking level; the worker restores the one
// the transcript's last response used.
func TestResumeRestoresEffort(t *testing.T) {
	r, root := testRuntime(t)
	path := TranscriptPath(root, "c1")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"step_index":0,"type":"PLANNER_RESPONSE","model":"m1-low","content":"x"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := r.Resume(context.Background(), backend.ResumeRequest{SessionID: "c1", Cwd: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	w := r.workers["c1"]
	r.mu.Unlock()
	if rt := w.runtime(); rt.Model != "m1" || rt.Effort != "low" {
		t.Fatalf("runtime after resume = %+v", rt)
	}
}

func TestDeleteRemovesWholeConversation(t *testing.T) {
	r, root := testRuntime(t)
	const id, other = "11111111-1111-4111-8111-111111111111", "11111111-1111-4111-8111-222222222222"
	db := func(id string) string { return filepath.Join(filepath.Dir(root), "conversations", id+".db") }
	exists := func(path string) bool { _, err := os.Stat(path); return err == nil }
	write := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{id, other} {
		write(db(id), "")
		write(TranscriptPath(root, id), "{}\n")
	}
	ctx := context.Background()

	for _, bad := range []string{"", "11111111", "..", "--older-than=0s"} {
		if err := r.Delete(ctx, bad, ""); err == nil {
			t.Errorf("Delete(%q) succeeded", bad)
		}
	}
	if !exists(db(id)) || !exists(db(other)) || !exists(TranscriptPath(root, id)) {
		t.Fatal("a rejected id deleted something")
	}

	// agy refusing keeps the transcript, so the session can be deleted again.
	write(db(id), "locked")
	if err := r.Delete(ctx, id, ""); err == nil || !strings.Contains(err.Error(), "database is locked") {
		t.Fatalf("err = %v, want agy's own", err)
	}
	if !exists(TranscriptPath(root, id)) {
		t.Fatal("transcript removed although agy kept the conversation")
	}

	write(db(id), "")
	if err := r.Delete(ctx, id, ""); err != nil {
		t.Fatal(err)
	}
	if exists(db(id)) || exists(filepath.Join(root, id)) {
		t.Error("conversation left on disk")
	}
	if !exists(db(other)) || !exists(TranscriptPath(root, other)) {
		t.Error("another conversation was deleted")
	}

	// Already cleaned in agy: only the transcript is left to remove.
	write(TranscriptPath(root, id), "{}\n")
	if err := r.Delete(ctx, id, ""); err != nil || exists(filepath.Join(root, id)) {
		t.Errorf("leftover transcript: err = %v", err)
	}
}
