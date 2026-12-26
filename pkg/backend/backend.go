// Package backend defines the backend-neutral contracts between the router and
// concrete coding-agent adapters. It contains no backend implementations.
package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"

	"github.com/nexustar/usher/pkg/core"
)

// Event is one raw transcript record or synthesized runtime event emitted by a
// backend. Type identifies the stable usher event vocabulary below.
type Event struct {
	Type string
	Raw  json.RawMessage
}

// CompletedOperation reports a local command that created no model turn.
func CompletedOperation(cwd string) <-chan Event {
	ch := make(chan Event, 2)
	started, _ := json.Marshal(ProcessStartedPayload{Cwd: cwd})
	ch <- Event{Type: EventTurnStarted, Raw: started}
	ch <- Event{Type: EventTurnEnded, Raw: json.RawMessage(`{}`)}
	close(ch)
	return ch
}

const (
	EventTurnStarted = "turn.started"
	EventTurnEnded   = "turn.ended"
	EventTurnFailed  = "turn.failed"
	EventTurnDelta   = "turn.delta"
	EventTurnStatus  = "turn.status"
	EventRuntime     = "session.runtime"
	EventTurnPrompt  = "turn.prompt"
	EventTurnPart    = "turn.part"
	EventTurnNotice  = "turn.notice"
	// EventTurnLimited precedes the end of a turn the subscription usage
	// limit refused; its payload is UsageLimitPayload.
	EventTurnLimited = "turn.limited"
)

// AbortedTurnMessage is the live wording for a turn that ended without
// completing. Only the live path shares it. Persisted markers deliberately keep
// whatever the backend itself recorded — pi's own errorMessage, codex's abort
// reason — so one interrupt can read differently before and after a reload.
// Claude uses neither side: it writes its own user-visible record instead.
const AbortedTurnMessage = "turn aborted before completion"

// Stable payloads for synthesized events. Persisted backend records remain raw
// because their schemas belong to the concrete transcript implementation.
type ProcessStartedPayload struct {
	Cwd   string `json:"cwd"`
	Fresh bool   `json:"fresh"`
}

type ErrorPayload struct {
	Message string `json:"message"`
}

// UsageLimitPayload: ResetsAt is when the exhausted window resets, in Unix
// seconds.
type UsageLimitPayload struct {
	ResetsAt int64 `json:"resets_at"`
}

type PartDeltaPayload struct {
	Delta string `json:"delta"`
}

type TurnStatusPayload struct {
	Status string `json:"status"`
	Detail string `json:"detail,omitempty"`
}

func RetryDetail(attempt, max int, reason string) string {
	if max <= 0 {
		return reason
	}
	if reason == "" {
		return fmt.Sprintf("%d/%d", attempt, max)
	}
	return fmt.Sprintf("%d/%d · %s", attempt, max, reason)
}

// IsControlEvent reports whether an event is an usher runtime signal rather
// than a persisted backend transcript record suitable for an Assembler.
func IsControlEvent(t string) bool {
	switch t {
	case EventTurnStarted, EventTurnEnded, EventTurnFailed, EventTurnDelta,
		EventTurnStatus, EventRuntime, EventTurnLimited:
		return true
	default:
		return false
	}
}

// Assembler projects one backend's persisted records into display turns.
type Assembler interface {
	FeedLine(raw []byte) (completed []core.Turn, part *core.TurnPart)
	Flush() *core.Turn
	Model() string
}

// ColdStartAssembler can be started partway through a log. MissedContext
// reports, then forgets, whether anything fed since the last call drew on
// state from lines the Assembler never saw.
type ColdStartAssembler interface {
	Assembler
	MissedContext() bool
}

// MultiPartAssembler optionally exposes every display part stored in one record.
type MultiPartAssembler interface {
	Assembler
	FeedLineParts(raw []byte) (completed []core.Turn, parts []*core.TurnPart)
}

// Transcript owns one backend's persisted session format.
type Transcript interface {
	// ReadBefore returns the turns just before cursor before ("" for the
	// newest): at most limit (0: all), possibly fewer. more reports whether
	// older turns exist.
	ReadBefore(path, before string, limit int) (turns []core.Turn, more bool, err error)
	// ReadFrom returns the turn at cursor from and every turn after it, or
	// nothing when no turn starts there any more.
	ReadFrom(path, from string) ([]core.Turn, error)
	NewAssembler() Assembler
	// TurnEnded reports whether the log ending in tail finished its last turn.
	TurnEnded(tail []byte) bool
}

func LastLine(tail []byte) []byte {
	tail = bytes.TrimRight(tail, "\r\n")
	if i := bytes.LastIndexByte(tail, '\n'); i >= 0 {
		tail = tail[i+1:]
	}
	return tail
}

// StartRequest describes the first turn of a new backend session. Runtimes
// must record Approval before submitting the prompt: escalations are
// answered by session id, so an approval recorded later misses the first turn.
type StartRequest struct {
	Cwd                string
	Prompt             string
	Model              string
	Effort             string
	AppendSystemPrompt string
	ExtraArgs          []string
	Approval           string
	// Router asks for usher's session-routing MCP tools: a new session has no
	// id to be designated by until its process is already running.
	Router bool
}

// LiveSession is one warm worker. Running: a turn is in flight, usher's or
// the backend's own (a /loop tick). Activity: what else the worker holds.
// Evictable only when both are clear; send leases pin too but stay internal.
type LiveSession struct {
	ID       string
	Running  bool
	Activity core.Activity
}

// SendRequest is one prompt for an existing session. Cwd is where a cold
// worker is respawned.
type SendRequest struct {
	SessionID string
	Prompt    string
	Cwd       string
}

// ResumeRequest brings a session's worker online without a prompt.
type ResumeRequest struct {
	SessionID string
	Cwd       string
}

// Runtime owns live workers for one coding-agent backend.
type Runtime interface {
	// Start creates a session and returns its id with the first turn's events.
	Start(context.Context, StartRequest) (string, <-chan Event, error)
	// Send streams one turn; the channel closes when the turn ends or ctx is
	// cancelled.
	Send(context.Context, SendRequest) (<-chan Event, error)
	Resume(context.Context, ResumeRequest) error
	// Has reports whether the session has a live worker.
	Has(sessionID string) bool
	LiveSessions() []LiveSession
	// Interrupt stops the session's running turn; Kill stops its worker.
	Interrupt(sessionID string) error
	Kill(sessionID string) error
	Shutdown()
}

// ComposerItem is one completion advertised by a backend. Name is the bare
// command or skill identity; the frontend derives its / or $ sigil from the
// response source and Kind.
type ComposerItem struct {
	Name        string `json:"name"`
	Kind        string `json:"kind,omitempty"`
	Description string `json:"description,omitempty"`
}

// ComposerCatalog reports whether a backend could provide its authoritative
// catalog. Items must only be consumed when Available is true.
type ComposerCatalog struct {
	Items     []ComposerItem
	Available bool
}

// ComposerProvider is an optional runtime capability for cwd-dependent
// completions. Available is false when discovery deliberately avoids starting
// a cold backend.
type ComposerProvider interface {
	ComposerItems(ctx context.Context, sessionID, cwd string) (ComposerCatalog, error)
}

// MCPServer's Status is connected, needs-auth, failed, pending, disabled or empty.
type MCPServer struct {
	Name   string `json:"name"`
	Status string `json:"status,omitempty"`
}

type Plugin struct {
	Name     string `json:"name"`
	Version  string `json:"version,omitempty"`
	Disabled bool   `json:"disabled,omitempty"`
}

// Extensions is what a session has loaded: Available needs a live process, Supported a capable backend.
type Extensions struct {
	Supported    bool        `json:"supported"`
	Available    bool        `json:"available"`
	MCP          []MCPServer `json:"mcp"`
	Plugins      []Plugin    `json:"plugins"`
	PluginErrors []string    `json:"plugin_errors"`
}

// ExtensionProvider must not start a cold backend.
type ExtensionProvider interface {
	Extensions(ctx context.Context, sessionID, cwd string) (Extensions, error)
}

// MCPAuthenticator signs a live session's MCP server in with OAuth. The
// browser may be on another machine, so its final redirect to the CLI's
// loopback callback can fail to load: the user pastes that address back, and
// an empty one means the browser reached the callback itself.
type MCPAuthenticator interface {
	StartMCPLogin(ctx context.Context, sessionID, server string) (url string, err error)
	FinishMCPLogin(ctx context.Context, sessionID, server, callbackURL string) error
	// ReconnectMCP redials a server that failed, such as after a network error.
	ReconnectMCP(ctx context.Context, sessionID, server string) error
}

// ErrNotLive is returned for work that needs the session's running process.
var ErrNotLive = errors.New("session is not running")

// Forker is an optional capability because backends use materially different
// branching mechanisms and some may not support it at all. It copies the
// session at path up to and including the turn afterID into a new session,
// returning the new id and its path.
type Forker interface {
	Fork(ctx context.Context, sessionID, path, afterID string) (newID, newPath string, err error)
}

// Deleter is an optional capability for backends that keep more of a session
// than its transcript. Without one, deleting removes the file at path.
type Deleter interface {
	Delete(ctx context.Context, sessionID, path string) error
}

// Renamer writes a title to backend-native metadata. path is the transcript.
type Renamer interface {
	Rename(ctx context.Context, sessionID, path, title string) error
}

// SystemPrompter is an optional runtime capability: restoring a session's
// appended system prompt when a cold worker is rebuilt. StartRequest carries
// the prompt into a brand-new session, but no backend keeps it in the
// transcript, so a runtime that respawns processes (eviction, restart, resume)
// must ask for it again by session id. Runtimes that don't implement this lose
// the prompt on respawn.
type SystemPrompter interface {
	SetSystemPromptLookup(lookup func(sessionID string) string)
}

// ExtraArgser is the same capability for a session's extra spawn arguments
// (agent-profile flags): StartRequest carries them into a brand-new session,
// and respawns must ask for them again by session id.
type ExtraArgser interface {
	SetExtraArgsLookup(lookup func(sessionID string) []string)
}

// RouterDesignator is an optional runtime capability: keeping the routing MCP
// tools attached to usher's router session across cold worker rebuilds.
type RouterDesignator interface {
	SetRouterSession(sessionID string)
}

// GoalResumer is an optional runtime capability: restarting a goal the usage
// limit stopped. It reports false when the session has no such goal.
type GoalResumer interface {
	ResumeGoal(ctx context.Context, sessionID, cwd string) (bool, error)
}

// RuntimeSetter is an optional runtime capability: switching a session's model
// and effort, from its next model request on. An empty value keeps the
// current one; effort "default" drops a switch, where the backend can.
type RuntimeSetter interface {
	SetRuntime(ctx context.Context, sessionID, cwd, model, effort string) error
}

// Approver is an optional runtime capability: the approvals a
// backend supports, and switching a live session to one. The approval itself is
// recorded in interaction.Manager, which a runtime reads at spawn.
type Approver interface {
	Approvals() []string
	SetApproval(ctx context.Context, sessionID, approval string) error
}

// Model is the backend-neutral model-picker projection. An Alias names
// whichever model the CLI currently picks for it; a running session reports
// the model instead.
type Model struct {
	ID             string   `json:"id"`
	DisplayName    string   `json:"display_name,omitempty"`
	Alias          bool     `json:"alias,omitempty"`
	ThinkingLevels []string `json:"thinking_levels,omitempty"`
}

// ModelProvider is an optional account-aware model catalog.
type ModelProvider interface {
	Models(context.Context) ([]Model, error)
	ValidateModel(context.Context, string) error
	DefaultEffort(context.Context, string) (string, error)
}

// Replier is an optional capability: the prompt that answers questions a text
// part asked in place (core.TurnPart.Questions). answers is keyed by title;
// "" when nothing was answered.
type Replier interface {
	QuestionReply(questions []core.Question, answers map[string]string) string
}

// TurnWatcher is an optional runtime capability for turns a backend starts
// on its own (Claude's task notifications, /loop, cron). Busy reports any turn
// in flight. The SetTurnHook callback runs with running=true when such a turn
// starts, and running=false when the worker has no turn left, whoever started
// the last one.
type TurnWatcher interface {
	Busy(sessionID string) bool
	SetTurnHook(func(sessionID string, running bool))
}

// Steerer is an optional runtime capability: text added to a session's
// running turn, read by the model at its next step. Fails when no turn runs.
type Steerer interface {
	Steer(ctx context.Context, sessionID, text string) error
}

// Source describes where one backend's session logs live on disk and how to
// read them, so discovery can scan every backend side by side without knowing
// any layout. Discovery handles the watching and caching; a Source only
// answers "is this file a session, what's its id, and what's its metadata".
type Source interface {
	// Backend names the agent CLI this source's sessions belong to; stamped
	// onto each discovered core.Session.
	Backend() string
	// Root is the directory to scan and recursively watch.
	Root() string
	// IsSessionFile reports whether path is a root or subagent session log, as
	// opposed to a tool-result blob or unrelated nested artifact.
	IsSessionFile(path string) bool
	// SessionID extracts the session id from a session file path, or "" if none.
	SessionID(path string) string
	// NewMetaScanner starts a read of the log at path.
	NewMetaScanner(path string) MetaScanner
	// Sparse reports whether a log's first and last lines hold what a listing
	// needs, so the ones between can go unread.
	Sparse() bool
}

// MetaScanner folds a session log's lines, fed in file order, into the
// descriptor used for listing. Lines may be skipped, never reordered.
type MetaScanner interface {
	Feed(line []byte)
	Meta() core.SessionMeta
}

// MetadataSource is an optional Source capability: metadata files that affect
// cached sessions, and the session-id to title map one of them holds.
type MetadataSource interface {
	MetadataFiles() []string
	RefreshMetadata(path string) (map[string]string, error)
}

// Backend explicitly composes the capabilities registered for one agent CLI.
// Runtime and Transcript are required; Source enables discovery of the
// backend's sessions on disk. CLI, when set, must be found for sessions to be
// written; they stay readable without it. There is deliberately no global init
// registry: usher.New assembles the built-in backends and Options.Backends adds
// others.
type Backend struct {
	CLI        string
	Runtime    Runtime
	Transcript Transcript
	Source     Source
	Forker     Forker
	Deleter    Deleter
	Renamer    Renamer
	Models     ModelProvider
	Replier    Replier
}

// Installed looks per call, so a newly installed CLI needs no restart.
func (b Backend) Installed() bool {
	if b.CLI == "" {
		return true
	}
	_, err := exec.LookPath(b.CLI)
	return err == nil
}
