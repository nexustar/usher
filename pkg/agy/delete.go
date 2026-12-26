package agy

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/nexustar/usher/pkg/backend"
)

var _ backend.Deleter = (*Runtime)(nil)

var conversationID = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

// Delete removes a conversation from agy's database, with its subagents, then
// its brain directory, which agy leaves behind.
func (r *Runtime) Delete(ctx context.Context, id, _ string) error {
	// agy takes any id prefix, so a partial one would delete another
	// conversation.
	if !conversationID.MatchString(id) {
		return fmt.Errorf("agy: %q is not a conversation id", id)
	}
	// The command always works on agy's own store: run it only when that is
	// the one this root belongs to and it still has the conversation.
	stored, err := filepath.Glob(filepath.Join(filepath.Dir(r.root), "conversations", id+".*"))
	if err != nil {
		return err
	}
	if len(stored) > 0 {
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, r.bin, "conversations", "clean", "--yes", id).CombinedOutput()
		if err != nil {
			return fmt.Errorf("agy conversations clean: %w: %s", err, strings.TrimSpace(string(out)))
		}
	}
	return os.RemoveAll(filepath.Join(r.root, id))
}
