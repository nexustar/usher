// Package acp is a minimal Agent Client Protocol client: JSON-RPC 2.0 over
// an agent process's stdio. It owns the transport and the protocol's wire
// types; what a session means to usher stays with each backend.
package acp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ProtocolVersion is the ACP version usher speaks.
const ProtocolVersion = 1

// Request is a call the agent makes to the client.
type Request struct {
	ID     json.RawMessage
	Method string
	Params json.RawMessage
}

// Handlers receive what the agent sends unprompted. Notify runs on the read
// loop, in order, and must not block; Request runs on its own goroutine and
// must answer through Conn.Reply or Conn.ReplyError.
type Handlers struct {
	Notify  func(method string, params json.RawMessage)
	Request func(Request)
}

// Error is a JSON-RPC error returned by the agent.
type Error struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *Error) Error() string { return fmt.Sprintf("%s (%d)", e.Message, e.Code) }

// CodeMethodNotFound answers a request the client does not implement.
const CodeMethodNotFound = -32601

type response struct {
	Result json.RawMessage
	Err    *Error
}

// Conn is one agent process.
type Conn struct {
	cmd      *exec.Cmd
	in       io.WriteCloser
	handlers Handlers
	stderr   *tailBuffer

	writeMu sync.Mutex
	mu      sync.Mutex
	seq     int64
	pending map[string]chan response
	done    chan struct{}
	err     error
}

// Start spawns bin with args in dir and serves its stdio.
func Start(bin string, args []string, dir string, h Handlers) (*Conn, error) {
	cmd := exec.Command(bin, args...)
	cmd.Dir = dir
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	c := &Conn{cmd: cmd, in: in, handlers: h, stderr: &tailBuffer{max: 4 << 10},
		pending: map[string]chan response{}, done: make(chan struct{})}
	cmd.Stderr = c.stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	go c.readLoop(out)
	return c, nil
}

// Args is the command line the process was started with.
func (c *Conn) Args() []string { return c.cmd.Args }

// Done closes when the process has exited.
func (c *Conn) Done() <-chan struct{} { return c.done }

func (c *Conn) readLoop(r io.Reader) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 64<<20)
	for sc.Scan() {
		var m struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
			Result json.RawMessage `json:"result"`
			Error  *Error          `json:"error"`
		}
		if json.Unmarshal(sc.Bytes(), &m) != nil {
			continue
		}
		hasID := len(m.ID) > 0 && string(m.ID) != "null"
		switch {
		case m.Method != "" && hasID:
			req := Request{ID: append(json.RawMessage(nil), m.ID...), Method: m.Method, Params: m.Params}
			if c.handlers.Request != nil {
				go c.handlers.Request(req)
			} else {
				_ = c.ReplyError(req.ID, CodeMethodNotFound, "method not found")
			}
		case m.Method != "":
			if c.handlers.Notify != nil {
				c.handlers.Notify(m.Method, m.Params)
			}
		case hasID:
			key := idKey(m.ID)
			c.mu.Lock()
			ch := c.pending[key]
			delete(c.pending, key)
			c.mu.Unlock()
			if ch != nil {
				ch <- response{Result: m.Result, Err: m.Error}
			}
		}
	}
	c.mu.Lock()
	c.err = sc.Err()
	for key, ch := range c.pending {
		close(ch)
		delete(c.pending, key)
	}
	c.mu.Unlock()
	if err := c.cmd.Wait(); err != nil {
		c.mu.Lock()
		if c.err == nil {
			c.err = err
		}
		c.mu.Unlock()
	}
	close(c.done)
}

// idKey normalizes an id echoed back as a number or a string.
func idKey(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return strings.TrimSpace(string(raw))
}

func (c *Conn) write(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_, err = c.in.Write(append(b, '\n'))
	return err
}

// Call sends a request and decodes its result into result, when non-nil.
func (c *Conn) Call(ctx context.Context, method string, params, result any) error {
	c.mu.Lock()
	c.seq++
	id := c.seq
	key := strconv.FormatInt(id, 10)
	ch := make(chan response, 1)
	c.pending[key] = ch
	c.mu.Unlock()
	if err := c.write(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
		c.forget(key)
		return err
	}
	select {
	case <-ctx.Done():
		c.forget(key)
		return ctx.Err()
	case resp, ok := <-ch:
		if !ok {
			return c.exitError(method)
		}
		if resp.Err != nil {
			return fmt.Errorf("%s: %w", method, resp.Err)
		}
		if result == nil || len(resp.Result) == 0 {
			return nil
		}
		return json.Unmarshal(resp.Result, result)
	}
}

func (c *Conn) forget(key string) {
	c.mu.Lock()
	delete(c.pending, key)
	c.mu.Unlock()
}

func (c *Conn) exitError(method string) error {
	msg := "agent process exited"
	if tail := strings.TrimSpace(c.stderr.String()); tail != "" {
		msg += ": " + lastLine(tail)
	}
	return fmt.Errorf("%s: %s", method, msg)
}

// Notify sends a notification.
func (c *Conn) Notify(method string, params any) error {
	return c.write(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
}

// Reply answers an agent request.
func (c *Conn) Reply(id json.RawMessage, result any) error {
	return c.write(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

// ReplyError fails an agent request.
func (c *Conn) ReplyError(id json.RawMessage, code int, message string) error {
	return c.write(map[string]any{"jsonrpc": "2.0", "id": id, "error": Error{Code: code, Message: message}})
}

// Close ends stdin, which an ACP agent takes as the end of the session, and
// kills the process if it has not exited within grace.
func (c *Conn) Close(grace time.Duration) {
	_ = c.in.Close()
	select {
	case <-c.done:
	case <-time.After(grace):
		_ = c.cmd.Process.Kill()
		<-c.done
	}
}

// Err is why the process ended, once Done has closed.
func (c *Conn) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

// IsMethodNotFound reports whether err is the agent refusing an unknown method.
func IsMethodNotFound(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Code == CodeMethodNotFound
}

// tailBuffer keeps the last max bytes written, for error messages.
type tailBuffer struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if over := len(t.buf) - t.max; over > 0 {
		t.buf = append(t.buf[:0], t.buf[over:]...)
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}

func lastLine(s string) string {
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		return s[i+1:]
	}
	return s
}
