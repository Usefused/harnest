// Calls back into Harnest during a unit call: other tools, sandboxes, and
// custom stores, matched to replies by request id and sequence number.
package unit

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
)

// HostError reports a call back into Harnest that failed. Kind is one of
// not_found, denied, error, unavailable, or cancelled.
type HostError struct {
	Op      string
	Kind    string
	Message string
}

func (e *HostError) Error() string { return fmt.Sprintf("%s: %s", e.Op, e.Message) }

type hostCall struct {
	Seq  int64  `json:"seq"`
	Op   string `json:"op"`
	Args any    `json:"args"`
}

type hostReply struct {
	Seq   int64           `json:"seq"`
	OK    json.RawMessage `json:"ok"`
	Error *struct {
		Message string `json:"message"`
		Kind    string `json:"kind"`
	} `json:"error"`
}

type hostKey struct {
	id  string
	seq int64
}

// hostClient sends calls on the shared stdout writer and routes replies read
// from stdin back to the waiting goroutine.
type hostClient struct {
	writer  *lockedWriter
	seq     atomic.Int64
	mu      sync.Mutex
	waiting map[hostKey]chan hostReply
}

func newHostClient(writer *lockedWriter) *hostClient {
	return &hostClient{writer: writer, waiting: map[hostKey]chan hostReply{}}
}

// deliver hands one reply line to the call waiting for it.
func (h *hostClient) deliver(id string, raw json.RawMessage) {
	var reply hostReply
	if json.Unmarshal(raw, &reply) != nil {
		return
	}
	key := hostKey{id: id, seq: reply.Seq}
	h.mu.Lock()
	waiter, ok := h.waiting[key]
	delete(h.waiting, key)
	h.mu.Unlock()
	if ok {
		waiter <- reply
	}
}

// call sends one request and decodes the reply into out (which may be nil).
func (c *Ctx) call(op string, args any, out any) error {
	if c.host == nil {
		return &HostError{Op: op, Kind: "unavailable", Message: "this program is not connected to Harnest"}
	}
	// Time spent waiting on Harnest (often on a human) does not use up the deadline.
	c.deadline.pause()
	defer c.deadline.resume()
	h := c.host
	key := hostKey{id: c.requestID, seq: h.seq.Add(1)}
	waiter := make(chan hostReply, 1)
	h.mu.Lock()
	h.waiting[key] = waiter
	h.mu.Unlock()
	message := map[string]any{"v": protocolVersion, "id": c.requestID, "call": hostCall{Seq: key.seq, Op: op, Args: args}}
	if err := h.writer.writeJSON(message); err != nil {
		return err
	}
	select {
	case reply := <-waiter:
		if reply.Error != nil {
			return &HostError{Op: op, Kind: reply.Error.Kind, Message: reply.Error.Message}
		}
		if out == nil || len(reply.OK) == 0 {
			return nil
		}
		return json.Unmarshal(reply.OK, out)
	case <-c.Done():
		h.mu.Lock()
		delete(h.waiting, key)
		h.mu.Unlock()
		return &HostError{Op: op, Kind: "cancelled", Message: context.Cause(c).Error()}
	}
}

// CallTool calls any of the agent's tools (Python, Go, or JS) through Harnest,
// so its approvals still apply, and decodes the result into out.
func (c *Ctx) CallTool(name string, input any, out any) error {
	if input == nil {
		input = map[string]any{}
	}
	return c.call("tool.call", map[string]any{"name": name, "input": input}, out)
}

// Sandbox returns one of the agent's sandboxes by name.
func (c *Ctx) Sandbox(name string) Sandbox { return Sandbox{ctx: c, name: name} }

// Sandbox runs code in one of the agent's sandboxes.
type Sandbox struct {
	ctx  *Ctx
	name string
}

// SandboxFile is a file passed to or produced by a sandbox.
type SandboxFile struct {
	Name          string `json:"name"`
	ContentBase64 string `json:"content_base64"`
	MimeType      string `json:"mime_type,omitempty"`
}

// SandboxResult is what one sandbox run produced. Status is succeeded,
// failed, timed_out, output_limit_exceeded, or cancelled.
type SandboxResult struct {
	Status   string        `json:"status"`
	ExitCode *int          `json:"exit_code"`
	Stdout   string        `json:"stdout"`
	Stderr   string        `json:"stderr"`
	Files    []SandboxFile `json:"files"`
}

// Run executes code in the sandbox, optionally with input files.
func (s Sandbox) Run(code string, files ...SandboxFile) (SandboxResult, error) {
	var result SandboxResult
	if files == nil {
		files = []SandboxFile{}
	}
	err := s.ctx.call("sandbox.run", map[string]any{"name": s.name, "code": code, "files": files}, &result)
	return result, err
}

// Storage returns one of the agent's custom stores by name.
func (c *Ctx) Storage(name string) Store { return Store{ctx: c, name: name} }

// Store calls methods on a custom store, as Python's context.storage(name).
type Store struct {
	ctx  *Ctx
	name string
}

// Call runs method on the store with args as keyword arguments and decodes
// its JSON-serialised result into out.
func (s Store) Call(method string, args map[string]any, out any) error {
	if args == nil {
		args = map[string]any{}
	}
	return s.ctx.call("storage.call", map[string]any{"name": s.name, "method": method, "args": args}, out)
}
