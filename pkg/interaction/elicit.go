package interaction

import (
	"context"
	"encoding/json"
)

// Elicitation is an MCP server's request for user input, relayed by a backend.
type Elicitation struct {
	SessionID string
	Cwd       string
	Server    string
	Mode      string // "form" or "url"; backends map their aliases onto these
	Message   string
	URL       string
	Required  int             // required fields in the form's schema
	Raw       json.RawMessage // the backend's request, shown as the tool input
}

// Elicit asks the user and returns the MCP action and content. A confirmation
// form (no required fields) is a permission; a URL request is a link the user
// must open. Forms needing input are declined.
func (m *Manager) Elicit(ctx context.Context, e Elicitation) (action string, content any) {
	tool := "MCP"
	if e.Server != "" {
		tool += ": " + e.Server
	}
	req := Request{SessionID: e.SessionID, ToolName: tool, ToolInput: e.Raw, Cwd: e.Cwd}
	switch {
	case e.Mode == "url" && e.URL != "":
		// Accepting only consents to the visit; the user finishes out of band.
		// KindLink keeps full approval from accepting a page nobody opened.
		req.Kind, req.Reason = KindLink, e.Message
	case e.Mode == "form" && e.Required == 0:
		content = map[string]any{}
	default:
		return "decline", nil
	}
	if r, err := m.Submit(ctx, req); err != nil || r.Behavior != "allow" {
		return "decline", nil
	}
	return "accept", content
}
