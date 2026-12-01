package acp

import "encoding/json"

// Wire types for the ACP methods usher uses. Fields usher never reads are
// left out; unknown ones are ignored on decode.

type InitializeParams struct {
	ProtocolVersion    int                `json:"protocolVersion"`
	ClientCapabilities ClientCapabilities `json:"clientCapabilities"`
}

// ClientCapabilities declares no fs or terminal support: the agent keeps
// file and shell access to itself.
type ClientCapabilities struct {
	FS       FSCapabilities `json:"fs"`
	Terminal bool           `json:"terminal"`
}

type FSCapabilities struct {
	ReadTextFile  bool `json:"readTextFile"`
	WriteTextFile bool `json:"writeTextFile"`
}

type InitializeResult struct {
	ProtocolVersion   int               `json:"protocolVersion"`
	AgentCapabilities AgentCapabilities `json:"agentCapabilities"`
}

type AgentCapabilities struct {
	LoadSession         bool                `json:"loadSession"`
	SessionCapabilities SessionCapabilities `json:"sessionCapabilities"`
}

// SessionCapabilities fields are present, as empty objects, when supported.
type SessionCapabilities struct {
	Resume *struct{} `json:"resume"`
	List   *struct{} `json:"list"`
	Close  *struct{} `json:"close"`
}

// NewSessionParams also serves session/resume and session/load, which add
// SessionID. MCPServers must be present even when empty.
type NewSessionParams struct {
	SessionID  string         `json:"sessionId,omitempty"`
	Cwd        string         `json:"cwd"`
	MCPServers []any          `json:"mcpServers"`
	Meta       map[string]any `json:"_meta,omitempty"`
}

type SessionResult struct {
	SessionID     string          `json:"sessionId"`
	ConfigOptions []ConfigOption  `json:"configOptions"`
	Meta          json.RawMessage `json:"_meta"`
}

// ConfigOption is one session setting, such as the model or thinking level.
type ConfigOption struct {
	ID           string        `json:"id"`
	Name         string        `json:"name"`
	Category     string        `json:"category"`
	Type         string        `json:"type"`
	CurrentValue string        `json:"currentValue"`
	Options      []ConfigValue `json:"options"`
}

type ConfigValue struct {
	Value       string `json:"value"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

type SetConfigOptionParams struct {
	SessionID string `json:"sessionId"`
	ConfigID  string `json:"configId"`
	Value     string `json:"value"`
}

type SetConfigOptionResult struct {
	ConfigOptions []ConfigOption `json:"configOptions"`
}

type ListSessionsParams struct {
	Cursor string `json:"cursor,omitempty"`
}

type ListSessionsResult struct {
	Sessions   []SessionInfo `json:"sessions"`
	NextCursor string        `json:"nextCursor,omitempty"`
}

type SessionInfo struct {
	SessionID string `json:"sessionId"`
	Cwd       string `json:"cwd"`
	Title     string `json:"title"`
	UpdatedAt string `json:"updatedAt"`
}

type PromptParams struct {
	SessionID string         `json:"sessionId"`
	Prompt    []ContentBlock `json:"prompt"`
}

type ContentBlock struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
}

// Stop reasons of a finished prompt turn.
const (
	StopEndTurn   = "end_turn"
	StopCancelled = "cancelled"
	StopMaxTokens = "max_tokens"
	StopRefusal   = "refusal"
)

type PromptResult struct {
	StopReason string `json:"stopReason"`
}

type CancelParams struct {
	SessionID string `json:"sessionId"`
}

// SessionNotification is the params of session/update.
type SessionNotification struct {
	SessionID string          `json:"sessionId"`
	Update    json.RawMessage `json:"update"`
}

// Update is the union of session/update payloads usher reads, discriminated
// by SessionUpdate.
type Update struct {
	SessionUpdate string `json:"sessionUpdate"`
	// agent_message_chunk, user_message_chunk, agent_thought_chunk
	Content json.RawMessage `json:"content"`
	// usage_update
	Used int64 `json:"used"`
	Size int64 `json:"size"`
	// available_commands_update
	AvailableCommands []Command `json:"availableCommands"`
}

// Session update kinds.
const (
	UpdateAgentMessageChunk = "agent_message_chunk"
	UpdateAgentThoughtChunk = "agent_thought_chunk"
	UpdateUsage             = "usage_update"
	UpdateAvailableCommands = "available_commands_update"
	UpdateConfigOptions     = "config_option_update"
)

type Command struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

// TextOf returns a content block's text, or "" for other block types.
func TextOf(raw json.RawMessage) string {
	var b ContentBlock
	if json.Unmarshal(raw, &b) != nil || b.Type != "text" {
		return ""
	}
	return b.Text
}

// ToolCall is the tool call a permission request is about. Name and Args are
// Antigravity extensions carrying the native tool's name and arguments.
type ToolCall struct {
	ToolCallID string          `json:"toolCallId"`
	Title      string          `json:"title"`
	Kind       string          `json:"kind"`
	RawInput   json.RawMessage `json:"rawInput"`
	Name       string          `json:"name"`
	Args       json.RawMessage `json:"args"`
}

type RequestPermissionParams struct {
	SessionID string             `json:"sessionId"`
	ToolCall  ToolCall           `json:"toolCall"`
	Options   []PermissionOption `json:"options"`
}

// Permission option kinds.
const (
	AllowOnce    = "allow_once"
	AllowAlways  = "allow_always"
	RejectOnce   = "reject_once"
	RejectAlways = "reject_always"
)

type PermissionOption struct {
	OptionID string `json:"optionId"`
	Name     string `json:"name"`
	Kind     string `json:"kind"`
}

// PermissionResult answers session/request_permission: Selected picks an
// option, or the zero value cancels.
type PermissionResult struct {
	Outcome PermissionOutcome `json:"outcome"`
}

type PermissionOutcome struct {
	Outcome  string `json:"outcome"`
	OptionID string `json:"optionId,omitempty"`
}

func Selected(optionID string) PermissionResult {
	return PermissionResult{Outcome: PermissionOutcome{Outcome: "selected", OptionID: optionID}}
}

func Cancelled() PermissionResult {
	return PermissionResult{Outcome: PermissionOutcome{Outcome: "cancelled"}}
}
