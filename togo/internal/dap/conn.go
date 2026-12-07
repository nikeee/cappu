// Package dap implements the Debug Adapter Protocol wire transport (a
// Content-Length-framed JSON envelope) and the message types cappu's adapter
// exchanges with a DAP client.
package dap

// The Debug Adapter Protocol wire transport: the same Content-Length-framed
// stream LSP uses (internal/lsp/conn.go), but with DAP's envelope (a monotonic
// seq, a type of request/response/event) instead of JSON-RPC. Hand-rolled to
// match the LSP side so the implementations stay byte-comparable. Port of
// src/services/dap/transport.ts.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/nikeee/cappu/internal/wire"
)

// Request is an incoming DAP request.
type Request struct {
	Seq       int             `json:"seq"`
	Type      string          `json:"type"`
	Command   string          `json:"command"`
	Arguments json.RawMessage `json:"arguments"`
}

// RequestHandler handles a request, returning a response body or an error
// (which becomes a success:false response carrying the error message).
type RequestHandler func(args json.RawMessage) (any, error)

// Conn is a DAP connection bound to one debug session.
type Conn struct {
	framer   *wire.Framer
	seqMu    sync.Mutex // guards seq; output-event pumps send events concurrently
	seq      int
	handlers map[string]RequestHandler
	// after is what the handler now running asked to run once its response is
	// written. Only Run's goroutine touches it.
	after []func()
}

func NewConn(r io.Reader, w io.Writer) *Conn {
	return &Conn{framer: wire.NewFramer(r, w), seq: 1, handlers: map[string]RequestHandler{}}
}

func (c *Conn) OnRequest(command string, h RequestHandler) { c.handlers[command] = h }

// nextSeq returns the next monotonic message seq, safe for concurrent senders.
func (c *Conn) nextSeq() int {
	c.seqMu.Lock()
	defer c.seqMu.Unlock()
	s := c.seq
	c.seq++
	return s
}

type response struct {
	Seq        int    `json:"seq"`
	Type       string `json:"type"`
	RequestSeq int    `json:"request_seq"`
	Success    bool   `json:"success"`
	Command    string `json:"command"`
	Message    string `json:"message,omitempty"`
	Body       any    `json:"body,omitempty"`
}

type event struct {
	Seq   int    `json:"seq"`
	Type  string `json:"type"`
	Event string `json:"event"`
	Body  any    `json:"body,omitempty"`
}

// SendEvent pushes a DAP event (stopped, output, terminated, ...) to the client.
func (c *Conn) SendEvent(name string, body any) {
	_ = c.write(event{Seq: c.nextSeq(), Type: "event", Event: name, Body: body})
}

// Run reads and dispatches requests until the stream closes.
func (c *Conn) Run() error {
	for {
		body, err := c.framer.Read()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		var req Request
		if err := json.Unmarshal(body, &req); err != nil {
			continue
		}
		if req.Type != "request" {
			continue
		}
		c.dispatch(req)
	}
}

// AfterResponse runs f once the response to the request being handled is
// written, for an event that must follow it. Only a handler may call it.
func (c *Conn) AfterResponse(f func()) { c.after = append(c.after, f) }

func (c *Conn) dispatch(req Request) {
	h, ok := c.handlers[req.Command]
	if !ok {
		c.respond(req, false, nil, fmt.Sprintf("unsupported request '%s'", req.Command))
		return
	}
	body, err := h(req.Arguments)
	after := c.after
	c.after = nil
	if err != nil {
		c.respond(req, false, nil, err.Error())
	} else {
		c.respond(req, true, body, "")
	}
	for _, f := range after {
		f()
	}
}

func (c *Conn) respond(req Request, success bool, body any, message string) {
	_ = c.write(response{
		Seq:        c.nextSeq(),
		Type:       "response",
		RequestSeq: req.Seq,
		Success:    success,
		Command:    req.Command,
		Message:    message,
		Body:       body,
	})
}

func (c *Conn) write(msg any) error {
	body, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	return c.framer.Write(body)
}
