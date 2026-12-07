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
	// current is the request whose handler is running, later whether that
	// handler took over answering it (RespondLater). Only Run's goroutine
	// touches them.
	current Request
	later   bool
	// pending are the reverse requests the client has not answered yet, by seq;
	// closed is set when Run ends. Both are guarded by seqMu.
	pending map[int]chan reverseResponse
	closed  bool
}

func NewConn(r io.Reader, w io.Writer) *Conn {
	return &Conn{
		framer:   wire.NewFramer(r, w),
		seq:      1,
		handlers: map[string]RequestHandler{},
		pending:  map[int]chan reverseResponse{},
	}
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

type reverseRequest struct {
	Seq       int    `json:"seq"`
	Type      string `json:"type"`
	Command   string `json:"command"`
	Arguments any    `json:"arguments,omitempty"`
}

// reverseResponse is the client's response to a reverse request.
type reverseResponse struct {
	RequestSeq int             `json:"request_seq"`
	Success    bool            `json:"success"`
	Message    string          `json:"message"`
	Body       json.RawMessage `json:"body"`
	// canceled is set instead of the rest when the request was given up on
	// (CancelRequests).
	canceled error
}

var errClosed = errors.New("the DAP connection is closed")

// SendRequest sends a reverse request (adapter to client: runInTerminal) and
// waits for the client's response, returning its body, or its message as the
// error when the client refused. Run reads that response, so a handler must
// not call this on Run's goroutine: it hands the request to RespondLater and
// calls it from another one. It fails when the stream closes first.
func (c *Conn) SendRequest(command string, args any) (json.RawMessage, error) {
	ch := make(chan reverseResponse, 1)
	c.seqMu.Lock()
	if c.closed {
		c.seqMu.Unlock()
		return nil, errClosed
	}
	seq := c.seq
	c.seq++
	c.pending[seq] = ch
	c.seqMu.Unlock()
	if err := c.write(reverseRequest{Seq: seq, Type: "request", Command: command, Arguments: args}); err != nil {
		c.seqMu.Lock()
		delete(c.pending, seq)
		c.seqMu.Unlock()
		return nil, err
	}
	resp, ok := <-ch
	if !ok {
		return nil, errClosed
	}
	if resp.canceled != nil {
		return nil, resp.canceled
	}
	if !resp.Success {
		if resp.Message == "" {
			return nil, fmt.Errorf("the client refused '%s'", command)
		}
		return nil, errors.New(resp.Message)
	}
	return resp.Body, nil
}

// resolve hands a response of the client to the reverse request it answers.
func (c *Conn) resolve(body []byte) {
	var resp reverseResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return
	}
	c.seqMu.Lock()
	ch, ok := c.pending[resp.RequestSeq]
	delete(c.pending, resp.RequestSeq)
	c.seqMu.Unlock()
	if ok {
		ch <- resp
	}
}

// CancelRequests fails the reverse requests the client has not answered yet
// with err, for a session that ends while one is waiting. An answer that
// still arrives is dropped.
func (c *Conn) CancelRequests(err error) {
	c.seqMu.Lock()
	defer c.seqMu.Unlock()
	for seq, ch := range c.pending {
		ch <- reverseResponse{canceled: err}
		delete(c.pending, seq)
	}
}

// close fails the reverse requests still waiting and every later one.
func (c *Conn) close() {
	c.seqMu.Lock()
	defer c.seqMu.Unlock()
	c.closed = true
	for seq, ch := range c.pending {
		close(ch)
		delete(c.pending, seq)
	}
}

// Run reads and dispatches requests until the stream closes.
func (c *Conn) Run() error {
	defer c.close()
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
		if req.Type == "response" {
			c.resolve(body)
			continue
		}
		if req.Type != "request" {
			continue
		}
		c.dispatch(req)
	}
}

// RespondLater takes over answering the request being handled: what its
// handler returns is dropped, and the returned function sends the response,
// from any goroutine, once: a further call does nothing. For a handler that
// has to wait for the client (SendRequest). Only a handler may call it.
func (c *Conn) RespondLater() func(body any, err error) {
	req := c.current
	c.later = true
	var once sync.Once
	return func(body any, err error) { once.Do(func() { c.answer(req, body, err) }) }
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
	c.current, c.later = req, false
	body, err := h(req.Arguments)
	after := c.after
	c.after = nil
	if !c.later {
		c.answer(req, body, err)
	}
	for _, f := range after {
		f()
	}
}

func (c *Conn) answer(req Request, body any, err error) {
	if err != nil {
		c.respond(req, false, nil, err.Error())
	} else {
		c.respond(req, true, body, "")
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
