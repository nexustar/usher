package agy

import (
	"context"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/nexustar/usher/pkg/acp"
	"github.com/nexustar/usher/pkg/backend"
)

// Layout under agy's brain directory: <root>/<id>/.system_generated/logs/.
var logRel = filepath.Join(".system_generated", "logs", "transcript_full.jsonl")

// TranscriptPath is where agy logs conversation id.
func TranscriptPath(root, id string) string { return filepath.Join(root, id, logRel) }

// Source discovers agy conversations by their transcripts.
type Source struct {
	root  string
	index *Index
}

func NewSource(root string, index *Index) *Source { return &Source{root: root, index: index} }

func (s *Source) Backend() string { return "agy" }
func (s *Source) Root() string    { return s.root }
func (s *Source) Sparse() bool    { return true }

func (s *Source) IsSessionFile(path string) bool { return s.SessionID(path) != "" }

func (s *Source) SessionID(path string) string {
	rel, err := filepath.Rel(s.root, path)
	if err != nil {
		return ""
	}
	id, rest, ok := strings.Cut(rel, string(os.PathSeparator))
	if !ok || rest != logRel || id == "" || strings.HasPrefix(id, ".") {
		return ""
	}
	return id
}

func (s *Source) NewMetaScanner(path string) backend.MetaScanner {
	m := &MetaScanner{index: s.index}
	m.meta.ID = s.SessionID(path)
	return m
}

// IndexEntry is what agy's own conversation list knows and its transcript
// does not.
type IndexEntry struct {
	Cwd, Title string
}

// Index maps conversation ids to their cwd and title, read from agy's ACP
// session/list: agy keeps them only in SQLite. A miss schedules a refresh,
// at most one per refreshEvery; OnChange then names the ids it changed.
type Index struct {
	bin    string
	logger *slog.Logger

	mu      sync.Mutex
	entries map[string]IndexEntry
	// missed are ids asked for since the last refresh. One the list still
	// lacks (another app's conversation) is not asked for again until skip
	// says so.
	missed     map[string]bool
	skip       map[string]time.Time
	last       time.Time
	timer      *time.Timer
	refreshing bool
	again      bool
	onChange   func(ids []string)
}

var (
	refreshEvery = 30 * time.Second
	missBackoff  = 10 * time.Minute
)

func NewIndex(bin string, logger *slog.Logger) *Index {
	if logger == nil {
		logger = slog.Default()
	}
	return &Index{bin: bin, logger: logger.With("backend", "agy"),
		entries: map[string]IndexEntry{}, missed: map[string]bool{}, skip: map[string]time.Time{}}
}

// SetOnChange registers the callback for refreshed ids.
func (x *Index) SetOnChange(f func(ids []string)) {
	x.mu.Lock()
	x.onChange = f
	x.mu.Unlock()
}

// Get returns id's entry, scheduling a refresh when it has none.
func (x *Index) Get(id string) (IndexEntry, bool) {
	if id == "" {
		return IndexEntry{}, false
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	e, ok := x.entries[id]
	if !ok && time.Now().After(x.skip[id]) {
		x.missed[id] = true
		x.scheduleLocked()
	}
	return e, ok
}

// Put records a conversation usher created, whose cwd it already knows.
func (x *Index) Put(id, cwd string) {
	x.mu.Lock()
	e := x.entries[id]
	e.Cwd = cwd
	x.entries[id] = e
	x.mu.Unlock()
}

// Stale schedules a refresh: agy titles a conversation after its first turns.
func (x *Index) Stale() {
	x.mu.Lock()
	x.scheduleLocked()
	x.mu.Unlock()
}

func (x *Index) scheduleLocked() {
	if x.refreshing {
		x.again = true
		return
	}
	if x.timer != nil {
		return
	}
	x.timer = time.AfterFunc(max(0, refreshEvery-time.Since(x.last)), func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := x.Refresh(ctx); err != nil {
			x.logger.Warn("conversation list refresh failed", "err", err)
		}
	})
}

// Refresh reads agy's whole conversation list.
func (x *Index) Refresh(ctx context.Context) error {
	x.mu.Lock()
	if x.timer != nil {
		x.timer.Stop()
		x.timer = nil
	}
	x.refreshing = true
	x.mu.Unlock()
	sessions, err := x.list(ctx)
	x.mu.Lock()
	x.refreshing, x.last = false, time.Now()
	var changed []string
	if err == nil {
		for _, s := range sessions {
			e := IndexEntry{Cwd: listedPath(s.Cwd), Title: s.Title}
			if old, ok := x.entries[s.SessionID]; !ok || old != e {
				x.entries[s.SessionID] = e
				changed = append(changed, s.SessionID)
			}
			delete(x.missed, s.SessionID)
		}
		for id := range x.missed {
			x.skip[id] = x.last.Add(missBackoff)
		}
		clear(x.missed)
	}
	if x.again {
		x.again = false
		x.scheduleLocked()
	}
	onChange := x.onChange
	x.mu.Unlock()
	if len(changed) > 0 && onChange != nil {
		onChange(changed)
	}
	return err
}

// listedPath undoes the URL escaping agy's list applies to a cwd, one
// segment at a time. A segment that would decode to a separator or NUL, or
// does not decode, stays as written.
func listedPath(p string) string {
	segments := strings.Split(p, "/")
	for i, s := range segments {
		if d, err := url.PathUnescape(s); err == nil && !strings.ContainsAny(d, "/\x00") {
			segments[i] = d
		}
	}
	return strings.Join(segments, "/")
}

func (x *Index) list(ctx context.Context) ([]acp.SessionInfo, error) {
	home, _ := os.UserHomeDir()
	c, err := acp.Start(x.bin, []string{"acp"}, home, acp.Handlers{})
	if err != nil {
		return nil, err
	}
	defer c.Close(2 * time.Second)
	if err := initialize(ctx, c); err != nil {
		return nil, err
	}
	var all []acp.SessionInfo
	cursor := ""
	for {
		var res acp.ListSessionsResult
		if err := c.Call(ctx, "session/list", acp.ListSessionsParams{Cursor: cursor}, &res); err != nil {
			return nil, err
		}
		all = append(all, res.Sessions...)
		if res.NextCursor == "" || res.NextCursor == cursor {
			return all, nil
		}
		cursor = res.NextCursor
	}
}

func initialize(ctx context.Context, c *acp.Conn) error {
	return c.Call(ctx, "initialize", acp.InitializeParams{ProtocolVersion: acp.ProtocolVersion}, nil)
}
