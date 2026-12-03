// Package agy adapts Antigravity CLI (agy) sessions to usher: its ACP server
// drives turns, and the transcript_full.jsonl agy keeps beside each
// conversation is the content source.
package agy

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/nexustar/usher/pkg/backend"
	"github.com/nexustar/usher/pkg/core"
	"github.com/nexustar/usher/pkg/textutil"
	"github.com/nexustar/usher/pkg/window"
)

// record is one step of an agy conversation, as transcript_full.jsonl keeps it.
type record struct {
	StepIndex       int        `json:"step_index"`
	Source          string     `json:"source"`
	Type            string     `json:"type"`
	Status          string     `json:"status"`
	CreatedAt       time.Time  `json:"created_at"`
	Content         string     `json:"content"`
	Error           string     `json:"error"`
	Model           string     `json:"model"`
	InputTokens     int64      `json:"input_tokens"`
	CacheReadTokens int64      `json:"cache_read_tokens"`
	OutputTokens    int64      `json:"output_tokens"`
	ToolCalls       []toolCall `json:"tool_calls"`
}

type toolCall struct {
	Name string          `json:"name"`
	Args json.RawMessage `json:"args"`
}

// Step types and sources usher reads.
const (
	typeUserInput = "USER_INPUT"
	typeResponse  = "PLANNER_RESPONSE"
	typeToolOut   = "GENERIC"
	typeError     = "ERROR_MESSAGE"
	typeSystem    = "SYSTEM_MESSAGE"
	sourceUser    = "USER_EXPLICIT"
	// askTool asks without waiting: agy ends the turn and takes the next user
	// message, whole, as the tool's output — once per question, "A1: …".
	askTool = "ask_question"
)

var answerPrefix = regexp.MustCompile(`^A\d+: `)

// agentMessage is how one agent's message reaches another: a subagent's task
// opens its log, and its report lands in its parent's.
var agentMessage = regexp.MustCompile(`(?s)\[Message\] timestamp=\S+ sender=(\S+) priority=\S+ content=(.*?)\s*</SYSTEM_MESSAGE>`)

// messageFrom returns the sender and text of an agent message, or ok false
// for any other system message.
func messageFrom(r record) (sender, text string, ok bool) {
	if r.Type != typeSystem {
		return "", "", false
	}
	m := agentMessage.FindStringSubmatch(r.Content)
	if m == nil {
		return "", "", false
	}
	return m[1], strings.TrimSpace(m[2]), true
}

// originAgent marks a user-role turn another agent sent.
const originAgent = "agent-message"

// answerText is the message an ask_question output quotes: its first answer,
// since agy repeats the whole message for each question.
func answerText(output string) string {
	text := answerPrefix.ReplaceAllString(toolOutput(output), "")
	if i := strings.Index(text, "\nA2: "); i >= 0 {
		text = text[:i]
	}
	return strings.TrimSpace(text)
}

type askArgs struct {
	Questions []struct {
		Question string   `json:"question"`
		Options  []string `json:"options"`
	} `json:"questions"`
}

// askPart renders an ask_question call as the text agy streams for it, with
// its questions for the router to raise.
func askPart(uuid string, args json.RawMessage) (core.TurnPart, bool) {
	var a askArgs
	if json.Unmarshal(args, &a) != nil || len(a.Questions) == 0 {
		return core.TurnPart{}, false
	}
	p := core.TurnPart{Type: "text"}
	var text []string
	for i, q := range a.Questions {
		block := q.Question
		for _, o := range q.Options {
			block += "\n- " + o
		}
		text = append(text, block)
		p.Questions = append(p.Questions, core.Question{ID: uuid + ":" + strconv.Itoa(i), Title: q.Question, Options: q.Options})
	}
	p.Content = strings.Join(text, "\n\n")
	return p, true
}

// onlyAsks reports a response whose every call is ask_question: agy ends
// the turn there.
func onlyAsks(calls []toolCall) bool {
	for _, c := range calls {
		if c.Name != askTool {
			return false
		}
	}
	return len(calls) > 0
}

var userRequest = regexp.MustCompile(`(?s)<USER_REQUEST>\n?(.*?)\n?</USER_REQUEST>`)

// userText is what the user typed: agy wraps it in tags beside metadata
// meant only for the model. Input without the wrapper is not the user's.
func userText(content string) string {
	m := userRequest.FindStringSubmatch(content)
	if m == nil {
		return ""
	}
	return strings.TrimSpace(m[1])
}

// retried reports an API error agy recovered from by retrying: it logs every
// attempt, and only a failure without one ends the turn.
func retried(r record) bool {
	return strings.Contains(r.Error, "(attempt ")
}

// efforts are the thinking levels agy appends to a model id in transcripts.
var efforts = map[string]bool{"minimal": true, "low": true, "medium": true, "high": true, "xhigh": true, "max": true}

// splitModel separates "gemini-4-hydrogen-high" into the model and the
// thinking level, matching what the ACP config options call them.
func splitModel(id string) (model, effort string) {
	if i := strings.LastIndexByte(id, '-'); i > 0 && efforts[id[i+1:]] {
		return id[:i], id[i+1:]
	}
	return id, ""
}

// toolOutput drops the timing header agy puts above every tool's output.
func toolOutput(content string) string {
	lines := strings.Split(content, "\n")
	i := 0
	for i < len(lines) && (strings.HasPrefix(lines[i], "Created At:") || strings.HasPrefix(lines[i], "Completed At:")) {
		i++
	}
	return strings.Join(lines[i:], "\n")
}

// showImageTool is usher's show_image as agy names an MCP tool:
// mcp_<server>_<tool>.
const showImageTool = "mcp_usher_show_image"

// toolPart renders a call the way a transcript card shows it. Shared with
// permission previews so both read alike.
func toolPart(name string, args json.RawMessage) core.TurnPart {
	var v map[string]any
	_ = json.Unmarshal(args, &v)
	str := func(key string) string { s, _ := v[key].(string); return s }
	if name == showImageTool {
		// Clients show the image at the target; its output carries the size.
		return core.TurnPart{Type: "tool", ToolName: "show_image", ToolTarget: str("file_path")}
	}
	if name == "run_command" {
		command := str("CommandLine")
		return core.NewToolPart(name, core.ToolTitle(str("toolSummary"), command), command, "")
	}
	target := ""
	for _, key := range []string{"Path", "AbsolutePath", "TargetFile", "File", "DirectoryPath", "SearchPath", "Query", "Url", "URL", "Pattern"} {
		if s := str(key); s != "" {
			target = textutil.FirstLine(s)
			break
		}
	}
	input := ""
	if len(v) > 0 {
		input = textutil.IndentJSON(v)
	}
	return core.NewToolPart(name, target, input, "")
}

// Transcript reads agy conversations.
type Transcript struct{}

var conversationLog = window.Reader{NewAssembler: func() backend.Assembler { return NewAssembler() }}

func (Transcript) ReadBefore(path, before string, limit int) ([]core.Turn, bool, error) {
	return conversationLog.Before(path, before, limit)
}

func (Transcript) ReadFrom(path, from string) ([]core.Turn, error) {
	return conversationLog.From(path, from)
}

func (Transcript) NewAssembler() backend.Assembler { return NewAssembler() }

var _ backend.Replier = Transcript{}

// QuestionReply answers ask_question as the user would in agy: a plain
// message. agy hands the whole message to every question, so with several
// each answer names its question.
func (Transcript) QuestionReply(questions []core.Question, answers map[string]string) string {
	var out []string
	for _, q := range questions {
		answer := strings.TrimSpace(answers[q.Title])
		if answer == "" {
			continue
		}
		if len(questions) > 1 {
			answer = strings.ReplaceAll(q.Title, "\n", " ") + " " + answer
		}
		out = append(out, answer)
	}
	return strings.Join(out, "\n")
}

// TurnEnded: a turn ends on a response that calls no tool, or on an error
// agy gave up on.
func (Transcript) TurnEnded(tail []byte) bool { return turnEnded(backend.LastLine(tail)) }

func turnEnded(line []byte) bool {
	var r record
	if json.Unmarshal(line, &r) != nil {
		return false
	}
	switch r.Type {
	case typeResponse:
		return len(r.ToolCalls) == 0 || onlyAsks(r.ToolCalls)
	case typeError:
		return !retried(r)
	}
	return false
}

// Assembler groups steps into turns: a user input opens one, and the
// responses and tool outputs after it belong to the assistant turn.
type Assembler struct {
	cur   *core.Turn
	model string
	// open are the indexes, in cur.Parts, of tool calls whose output has not
	// arrived, -1 for an ask_question. agy logs outputs in call order without
	// naming the call.
	open []int
}

func NewAssembler() *Assembler     { return &Assembler{} }
func (a *Assembler) Model() string { return a.model }

func (a *Assembler) FeedLine(raw []byte) ([]core.Turn, *core.TurnPart) {
	completed, parts := a.FeedLineParts(raw)
	if len(parts) == 0 {
		return completed, nil
	}
	return completed, parts[len(parts)-1]
}

func (a *Assembler) FeedLineParts(raw []byte) ([]core.Turn, []*core.TurnPart) {
	var r record
	if json.Unmarshal(raw, &r) != nil {
		return nil, nil
	}
	uuid := strconv.Itoa(r.StepIndex)
	switch r.Type {
	case typeUserInput:
		text := userText(r.Content)
		if r.Source != sourceUser || text == "" {
			return nil, nil
		}
		var done []core.Turn
		if t := a.Flush(); t != nil {
			done = append(done, *t)
		}
		return append(done, core.Turn{Role: "user", Content: text, Time: r.CreatedAt, EndTime: r.CreatedAt, UUID: uuid}), nil
	case typeSystem:
		_, text, ok := messageFrom(r)
		if !ok || text == "" {
			return nil, nil
		}
		var done []core.Turn
		if t := a.Flush(); t != nil {
			done = append(done, *t)
		}
		return append(done, core.Turn{Role: "user", Content: text, Origin: originAgent, Time: r.CreatedAt, EndTime: r.CreatedAt, UUID: uuid}), nil
	case typeResponse:
		if a.cur == nil {
			a.cur = &core.Turn{Role: "assistant", Time: r.CreatedAt, UUID: uuid}
		}
		if r.Model != "" {
			a.model, _ = splitModel(r.Model)
			a.cur.Model = a.model
		}
		var parts []*core.TurnPart
		add := func(p core.TurnPart) {
			p.SourceUUID = uuid
			a.cur.Parts = append(a.cur.Parts, p)
			cp := p
			parts = append(parts, &cp)
		}
		if strings.TrimSpace(r.Content) != "" {
			add(core.TurnPart{Type: "text", Content: r.Content})
		}
		for _, call := range r.ToolCalls {
			if call.Name == askTool {
				if p, ok := askPart(uuid, call.Args); ok {
					a.open = append(a.open, -1)
					add(p)
					continue
				}
			}
			a.open = append(a.open, len(a.cur.Parts))
			add(toolPart(call.Name, call.Args))
		}
		a.cur.Touch(r.CreatedAt)
		return nil, parts
	case typeToolOut:
		if a.cur == nil || len(a.open) == 0 {
			return nil, nil
		}
		i := a.open[0]
		a.open = a.open[1:]
		if i < 0 {
			// The answer is the user's message: show it as their turn.
			var done []core.Turn
			if t := a.Flush(); t != nil {
				done = append(done, *t)
			}
			if text := answerText(r.Content); text != "" {
				done = append(done, core.Turn{Role: "user", Content: text, Time: r.CreatedAt, EndTime: r.CreatedAt, UUID: uuid})
			}
			return done, nil
		}
		p := &a.cur.Parts[i]
		p.Content = textutil.ClampBody(toolOutput(r.Content))
		p.ToolError = r.Status == "ERROR"
		a.cur.Touch(r.CreatedAt)
		cp := *p
		return nil, []*core.TurnPart{&cp}
	case typeError:
		if retried(r) || r.Error == "" {
			return nil, nil
		}
		var done []core.Turn
		if t := a.Flush(); t != nil {
			done = append(done, *t)
		}
		return append(done, core.Turn{Role: "error", Content: r.Error, Time: r.CreatedAt, EndTime: r.CreatedAt, UUID: uuid}), nil
	}
	return nil, nil
}

func (a *Assembler) Flush() *core.Turn {
	t := a.cur
	a.cur, a.open = nil, nil
	if t == nil || len(t.Parts) == 0 {
		return nil
	}
	return t
}

// MetaScanner folds a conversation's steps into its listing metadata. The
// cwd and title are not in the transcript; the index supplies them.
type MetaScanner struct {
	meta  core.SessionMeta
	index *Index
}

func (s *MetaScanner) Feed(raw []byte) {
	var r record
	if json.Unmarshal(raw, &r) != nil {
		return
	}
	meta := &s.meta
	if meta.StartedAt.IsZero() {
		meta.StartedAt = r.CreatedAt
	}
	meta.LastEventAt = r.CreatedAt
	switch r.Type {
	case typeSystem:
		// A subagent's log opens with the task its parent sent.
		if sender, text, ok := messageFrom(r); ok && r.StepIndex == 0 {
			meta.ParentID, meta.IsSubagent = sender, true
			meta.Prompt = textutil.Truncate(text, 60)
		}
	case typeUserInput:
		text := userText(r.Content)
		if r.Source != sourceUser || text == "" {
			return
		}
		if meta.Prompt == "" {
			meta.Prompt = textutil.Truncate(text, 60)
		}
		meta.LastInputAt = r.CreatedAt
	case typeResponse:
		if r.Model != "" {
			meta.Runtime.Model, meta.Runtime.Effort = splitModel(r.Model)
		}
		if tokens := r.InputTokens + r.CacheReadTokens + r.OutputTokens; tokens > 0 {
			meta.Runtime.ContextTokens = tokens
		}
	}
}

func (s *MetaScanner) Meta() core.SessionMeta {
	meta := s.meta
	// agy's list leaves subagents out: one works in its parent's directory.
	id := meta.ID
	if meta.IsSubagent {
		id = meta.ParentID
	}
	if e, ok := s.index.Get(id); ok {
		meta.Cwd = e.Cwd
		if !meta.IsSubagent {
			meta.Title = e.Title
		}
	}
	return meta
}
