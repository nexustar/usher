package agy

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nexustar/usher/pkg/backend"
	"github.com/nexustar/usher/pkg/core"
)

// Lines as agy 1.5.20 writes them, trimmed.
const (
	lineUser  = `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-01T07:11:18Z","content":"<USER_REQUEST>\nCreate b.txt, then cat it.\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\nThe current local time is: 2026-12-01T16:11:18+09:00.\n</ADDITIONAL_METADATA>"}`
	lineCall  = `{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-01T07:11:18Z","model":"gemini-4-hydrogen-high","input_tokens":10019,"cache_read_tokens":0,"output_tokens":130,"tool_calls":[{"name":"write_file","args":{"Content":"hi","Overwrite":true,"Path":"/tmp/ws/b.txt"}},{"name":"run_command","args":{"CommandLine":"cat b.txt","toolSummary":"Read b.txt"}}]}`
	lineOut1  = `{"step_index":2,"source":"MODEL","type":"GENERIC","status":"DONE","created_at":"2026-12-01T07:11:21Z","content":"Created At: 2026-12-01T16:11:21+09:00\nCompleted At: 2026-12-01T16:11:21+09:00\nCreated file."}`
	lineRetry = `{"step_index":3,"source":"SYSTEM","type":"ERROR_MESSAGE","status":"DONE","error":"API error (attempt 1): transport error (Unavailable, HTTP 503)","created_at":"2026-12-01T07:11:22Z"}`
	lineOut2  = `{"step_index":4,"source":"MODEL","type":"GENERIC","status":"DONE","created_at":"2026-12-01T07:11:29Z","content":"Created At: 2026-12-01T16:11:29+09:00\nCommand exited with code 0.\n\nCommand output:\nhi"}`
	lineReply = `{"step_index":5,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-01T07:11:29Z","model":"gemini-4-hydrogen-high","input_tokens":2194,"cache_read_tokens":8183,"output_tokens":50,"content":"Done: hi"}`
	lineFail  = `{"step_index":6,"source":"SYSTEM","type":"ERROR_MESSAGE","status":"DONE","error":"quota exhausted","created_at":"2026-12-01T07:12:00Z"}`
)

func TestAssemblerGroupsTurn(t *testing.T) {
	a := NewAssembler()
	var users []string
	for _, line := range []string{lineUser, lineCall, lineOut1, lineRetry, lineOut2, lineReply} {
		done, _ := a.FeedLineParts([]byte(line))
		for _, turn := range done {
			users = append(users, turn.Role+":"+turn.Content)
		}
	}
	if len(users) != 1 || users[0] != "user:Create b.txt, then cat it." {
		t.Fatalf("completed turns = %q", users)
	}
	turn := a.Flush()
	if turn == nil || len(turn.Parts) != 3 {
		t.Fatalf("assistant turn = %+v", turn)
	}
	write, run, text := turn.Parts[0], turn.Parts[1], turn.Parts[2]
	if write.ToolName != "write_file" || write.ToolTarget != "/tmp/ws/b.txt" || write.Content != "Created file." {
		t.Errorf("write part = %+v", write)
	}
	if run.ToolName != "run_command" || run.ToolTarget != "Read b.txt" || run.ToolInput != "cat b.txt" ||
		!strings.HasSuffix(run.Content, "Command output:\nhi") {
		t.Errorf("run part = %+v", run)
	}
	if text.Type != "text" || text.Content != "Done: hi" {
		t.Errorf("text part = %+v", text)
	}
	if a.Model() != "gemini-4-hydrogen" || turn.Model != "gemini-4-hydrogen" {
		t.Errorf("model = %q / %q", a.Model(), turn.Model)
	}
}

func TestAssemblerFinalErrorEndsTurn(t *testing.T) {
	a := NewAssembler()
	a.FeedLineParts([]byte(lineUser))
	a.FeedLineParts([]byte(lineReply))
	done, _ := a.FeedLineParts([]byte(lineFail))
	if len(done) != 2 || done[0].Role != "assistant" || done[1].Role != "error" || done[1].Content != "quota exhausted" {
		t.Fatalf("turns = %+v", done)
	}
}

func TestAssemblerSkipsInputWithoutRequest(t *testing.T) {
	a := NewAssembler()
	done, _ := a.FeedLineParts([]byte(`{"step_index":0,"source":"SYSTEM","type":"USER_INPUT","content":"<ADDITIONAL_METADATA>x</ADDITIONAL_METADATA>"}`))
	if len(done) != 0 {
		t.Fatalf("turns = %+v", done)
	}
}

func TestTurnEnded(t *testing.T) {
	for line, want := range map[string]bool{
		lineUser: false, lineCall: false, lineOut1: false, lineRetry: false, lineReply: true, lineFail: true,
	} {
		if got := (Transcript{}).TurnEnded([]byte(line + "\n")); got != want {
			t.Errorf("TurnEnded(%.60s) = %v", line, got)
		}
	}
}

func TestSplitModel(t *testing.T) {
	for in, want := range map[string][2]string{
		"gemini-4-hydrogen-high":  {"gemini-4-hydrogen", "high"},
		"gemini-4-hydrogen-xhigh": {"gemini-4-hydrogen", "xhigh"},
		"gemini-4-hydrogen":       {"gemini-4-hydrogen", ""},
	} {
		if m, e := splitModel(in); m != want[0] || e != want[1] {
			t.Errorf("splitModel(%q) = %q, %q", in, m, e)
		}
	}
}

func TestReadBeforeAndMeta(t *testing.T) {
	root := t.TempDir()
	path := TranscriptPath(root, "c1")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	body := strings.Join([]string{lineUser, lineCall, lineOut1, lineOut2, lineReply}, "\n") + "\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	turns, more, err := (Transcript{}).ReadBefore(path, "", 0)
	if err != nil || more || len(turns) != 2 || turns[0].Role != "user" || turns[1].Role != "assistant" {
		t.Fatalf("turns = %+v more=%v err=%v", turns, more, err)
	}

	index := NewIndex("agy-not-run", nil)
	index.Put("c1", "/tmp/ws")
	src := NewSource(root, index)
	if !src.IsSessionFile(path) || src.SessionID(path) != "c1" {
		t.Fatalf("SessionID(%s) = %q", path, src.SessionID(path))
	}
	if src.IsSessionFile(filepath.Join(root, "c1", ".system_generated", "logs", "transcript.jsonl")) {
		t.Error("the abridged transcript is not a session file")
	}
	s := src.NewMetaScanner(path)
	for _, line := range strings.Split(strings.TrimSpace(body), "\n") {
		s.Feed([]byte(line))
	}
	meta := s.Meta()
	if meta.ID != "c1" || meta.Cwd != "/tmp/ws" || meta.Prompt != "Create b.txt, then cat it." ||
		meta.Runtime.Model != "gemini-4-hydrogen" || meta.Runtime.Effort != "high" ||
		meta.Runtime.ContextTokens != 2194+8183+50 {
		t.Fatalf("meta = %+v", meta)
	}
}

func TestTailTranscriptCopiesTimestamp(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.jsonl")
	if err := os.WriteFile(path, []byte(lineUser+"\n"+`{"type":"PLANNER`), 0o600); err != nil {
		t.Fatal(err)
	}
	out := make(chan backend.Event, 4)
	var off int64
	lines, err := tailTranscript(path, &off, out)
	if err != nil || len(out) != 1 || len(lines) != 1 || !bytes.Equal(lines[0], []byte(lineUser)) || off != int64(len(lineUser)+1) {
		t.Fatalf("tail: n=%d off=%d err=%v", len(out), off, err)
	}
	ev := <-out
	var v struct {
		Timestamp string `json:"timestamp"`
		Type      string `json:"type"`
	}
	if ev.Type != typeUserInput || json.Unmarshal(ev.Raw, &v) != nil || v.Timestamp != "2026-12-01T07:11:18Z" {
		t.Fatalf("event = %s %s", ev.Type, ev.Raw)
	}
}

const lineAsk = `{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-01T09:53:42Z","model":"gemini-4-hydrogen-high","tool_calls":[{"name":"ask_question","args":{"questions":[{"is_multi_select":false,"options":["Red","Blue"],"question":"Do you prefer red or blue?"}]}}]}`

func TestAskQuestionIsInPlace(t *testing.T) {
	a := NewAssembler()
	a.FeedLineParts([]byte(lineUser))
	_, parts := a.FeedLineParts([]byte(lineAsk))
	if len(parts) != 1 || parts[0].Type != "text" || parts[0].Content != "Do you prefer red or blue?\n- Red\n- Blue" {
		t.Fatalf("parts = %+v", parts)
	}
	q := parts[0].Questions
	if len(q) != 1 || q[0].ID != "1:0" || q[0].Title != "Do you prefer red or blue?" || strings.Join(q[0].Options, ",") != "Red,Blue" {
		t.Fatalf("questions = %+v", q)
	}
	if !(Transcript{}).TurnEnded([]byte(lineAsk + "\n")) {
		t.Error("ask_question ends the turn")
	}
	// agy takes the next user message as the tool's output; it reads as the
	// user's answer between the two assistant turns.
	done, _ := a.FeedLineParts([]byte(`{"step_index":2,"type":"GENERIC","status":"DONE","created_at":"2026-12-01T09:55:55Z","content":"Created At: x\nCompleted At: y\nA1: Blue"}`))
	if len(done) != 2 || done[0].Role != "assistant" || done[1].Role != "user" || done[1].Content != "Blue" {
		t.Fatalf("turns = %+v", done)
	}
	if got := (Transcript{}).QuestionReply(q, map[string]string{"Do you prefer red or blue?": "Blue"}); got != "Blue" {
		t.Fatalf("reply = %q", got)
	}
	two := []core.Question{{Title: "Red or blue?"}, {Title: "Cats or dogs?"}}
	if got := (Transcript{}).QuestionReply(two, map[string]string{"Red or blue?": "blue", "Cats or dogs?": "dogs"}); got != "Red or blue? blue\nCats or dogs? dogs" {
		t.Fatalf("reply = %q", got)
	}
	if got := answerText("Created At: x\nA1: Red or blue? blue\nCats or dogs? dogs\nA2: Red or blue? blue\nCats or dogs? dogs"); got != "Red or blue? blue\nCats or dogs? dogs" {
		t.Fatalf("answerText = %q", got)
	}
	if (Transcript{}).QuestionReply(q, nil) != "" {
		t.Error("an unanswered reply must be empty")
	}
}

const (
	lineTask   = `{"step_index":0,"source":"SYSTEM","type":"SYSTEM_MESSAGE","status":"DONE","created_at":"2026-12-01T10:53:53Z","content":"The following is a <SYSTEM_MESSAGE> not actually sent by the user.\n\n<SYSTEM_MESSAGE>\n[Message] timestamp=2026-12-01T10:53:53Z sender=p1 priority=MESSAGE_PRIORITY_HIGH content=Ask the user red or blue.\n</SYSTEM_MESSAGE>"}`
	lineReport = `{"step_index":4,"source":"SYSTEM","type":"SYSTEM_MESSAGE","status":"DONE","created_at":"2026-12-01T10:55:55Z","content":"<SYSTEM_MESSAGE>\n[Message] timestamp=2026-12-01T10:55:55Z sender=c1 priority=MESSAGE_PRIORITY_HIGH content=The user answered: Blue.\n</SYSTEM_MESSAGE>"}`
	lineNotice = `{"step_index":7,"source":"SYSTEM","type":"SYSTEM_MESSAGE","status":"DONE","created_at":"2026-12-01T10:56:00Z","content":"<SYSTEM_MESSAGE>\nA subagent was interrupted.\n</SYSTEM_MESSAGE>"}`
)

func TestSubagentMeta(t *testing.T) {
	index := NewIndex("agy-not-run", nil)
	index.Put("p1", "/tmp/ws")
	s := &MetaScanner{index: index}
	s.meta.ID = "c1"
	s.Feed([]byte(lineTask))
	meta := s.Meta()
	if !meta.IsSubagent || meta.ParentID != "p1" || meta.Cwd != "/tmp/ws" || meta.Prompt != "Ask the user red or blue." {
		t.Fatalf("meta = %+v", meta)
	}
}

func TestAgentMessagesRender(t *testing.T) {
	a := NewAssembler()
	done, _ := a.FeedLineParts([]byte(lineTask))
	if len(done) != 1 || done[0].Role != "user" || done[0].Origin != originAgent || done[0].Content != "Ask the user red or blue." {
		t.Fatalf("task = %+v", done)
	}
	a.FeedLineParts([]byte(lineReply))
	done, _ = a.FeedLineParts([]byte(lineReport))
	if len(done) != 2 || done[1].Content != "The user answered: Blue." {
		t.Fatalf("report = %+v", done)
	}
	if done, _ := a.FeedLineParts([]byte(lineNotice)); len(done) != 0 {
		t.Fatalf("notice = %+v", done)
	}
}

func TestShowImage(t *testing.T) {
	a := NewAssembler()
	a.FeedLineParts([]byte(lineUser))
	call := `{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"2026-12-02T08:06:49Z","model":"m-high","tool_calls":[{"name":"mcp_usher_show_image","args":{"file_path":"/tmp/shot.png","toolSummary":"Show"}}]}`
	out := `{"step_index":2,"type":"GENERIC","status":"DONE","created_at":"2026-12-02T08:06:51Z","content":"Created At: x\nCompleted At: y\n{\"h\":10,\"message\":\"Showing shot.png to the user.\",\"w\":20}"}`
	a.FeedLineParts([]byte(call))
	_, parts := a.FeedLineParts([]byte(out))
	if len(parts) != 1 || parts[0].ToolName != "show_image" || parts[0].ToolTarget != "/tmp/shot.png" || !strings.HasPrefix(parts[0].Content, `{"h":10`) {
		t.Fatalf("parts = %+v", parts)
	}
}
