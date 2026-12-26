package agy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/nexustar/usher/pkg/acp"
	"github.com/nexustar/usher/pkg/backend"
)

var _ backend.Forker = (*Runtime)(nil)

// Fork branches a conversation after the turn holding step afterID. agy copies
// the history it keeps in its database but starts the branch's transcript
// empty, continuing the step numbers, so usher writes the inherited part.
func (r *Runtime) Fork(ctx context.Context, sourceID, path, afterID string) (string, string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	r.mu.Lock()
	w := r.workers[sourceID]
	busy := w != nil && w.busy
	r.mu.Unlock()
	if busy {
		return "", "", fmt.Errorf("agy session %s is busy", sourceID)
	}
	log, err := os.ReadFile(path)
	if err != nil {
		return "", "", err
	}
	history, err := throughTurn(log, afterID)
	if err != nil {
		return "", "", err
	}
	cwd, err := r.cwdOf(ctx, sourceID)
	if err != nil {
		return "", "", err
	}
	if cwd == "" {
		return "", "", errors.New("agy: no working directory for the session")
	}
	// A process of its own: the branch must not stay open in the source's.
	conn, err := acp.Start(r.bin, []string{"acp"}, cwd, acp.Handlers{})
	if err != nil {
		return "", "", err
	}
	defer conn.Close(closeGrace)
	if err := initialize(ctx, conn); err != nil {
		return "", "", err
	}
	var res acp.SessionResult
	if err := conn.Call(ctx, "session/fork", acp.NewSessionParams{
		SessionID: sourceID, Cwd: cwd, MCPServers: []any{},
		Meta: map[string]any{"jetbrains": map[string]any{"air": map[string]any{
			"fork": map[string]string{"messageId": "step-" + afterID}}}},
	}, &res); err != nil {
		return "", "", err
	}
	if res.SessionID == "" {
		return "", "", errors.New("agy session/fork returned no session id")
	}
	newPath := TranscriptPath(r.root, res.SessionID)
	if err := os.MkdirAll(filepath.Dir(newPath), 0o755); err != nil {
		return "", "", err
	}
	if err := os.WriteFile(newPath, history, 0o600); err != nil {
		return "", "", err
	}
	r.index.Put(res.SessionID, cwd)
	r.index.Stale()
	return res.SessionID, newPath, nil
}

// throughTurn is the part of a transcript agy keeps when forking at a step:
// everything before the next user input. An answered question is not a new
// turn to agy, so its answer stays.
func throughTurn(log []byte, afterID string) ([]byte, error) {
	step, err := strconv.Atoi(afterID)
	if err != nil {
		return nil, fmt.Errorf("agy fork point %q is not a step", afterID)
	}
	found := false
	end := 0
	for line := range bytes.Lines(log) {
		var rec record
		if line[len(line)-1] != '\n' {
			break // still being written
		}
		if json.Unmarshal(line, &rec) == nil {
			if found && rec.Type == typeUserInput {
				break
			}
			found = found || rec.StepIndex == step
		}
		end += len(line)
	}
	if !found {
		return nil, fmt.Errorf("agy fork point %q not found", afterID)
	}
	return log[:end], nil
}
