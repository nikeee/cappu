package dap

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"testing"
	"time"
)

func frame(msg any) string {
	body, _ := json.Marshal(msg)
	return fmt.Sprintf("Content-Length: %d\r\n\r\n%s", len(body), body)
}

// readFrame reads one Content-Length-framed message off r.
func readFrame(r *bufio.Reader) (map[string]any, error) {
	length := -1
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			break
		}
		if n, v, ok := strings.Cut(line, ":"); ok && strings.EqualFold(strings.TrimSpace(n), "Content-Length") {
			length, _ = strconv.Atoi(strings.TrimSpace(v))
		}
	}
	buf := make([]byte, length)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	var m map[string]any
	return m, json.Unmarshal(buf, &m)
}

// pipePair wires a Conn so the test can write requests and read its output.
func pipePair(t *testing.T) (in io.Writer, out *bufio.Reader, conn *Conn) {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	conn = NewConn(inR, outW)
	go func() { _ = conn.Run() }()
	return inW, bufio.NewReader(outR), conn
}

func TestRequestDispatchedAndAnswered(t *testing.T) {
	in, out, conn := pipePair(t)
	conn.OnRequest("initialize", func(json.RawMessage) (any, error) {
		return Capabilities{SupportsConfigurationDoneRequest: true}, nil
	})
	go fmt.Fprint(in, frame(map[string]any{"seq": 7, "type": "request", "command": "initialize"}))

	resp, err := readFrame(out)
	if err != nil {
		t.Fatal(err)
	}
	if resp["type"] != "response" || resp["command"] != "initialize" || resp["request_seq"].(float64) != 7 || resp["success"] != true {
		t.Fatalf("resp %+v", resp)
	}
}

func TestUnknownRequest(t *testing.T) {
	in, out, _ := pipePair(t)
	go fmt.Fprint(in, frame(map[string]any{"seq": 1, "type": "request", "command": "nope"}))
	resp, err := readFrame(out)
	if err != nil {
		t.Fatal(err)
	}
	if resp["success"] != false || !strings.Contains(resp["message"].(string), "unsupported request 'nope'") {
		t.Fatalf("resp %+v", resp)
	}
}

func TestThrowingHandler(t *testing.T) {
	in, out, conn := pipePair(t)
	conn.OnRequest("launch", func(json.RawMessage) (any, error) {
		return nil, errors.New("no main class")
	})
	go fmt.Fprint(in, frame(map[string]any{"seq": 2, "type": "request", "command": "launch"}))
	resp, err := readFrame(out)
	if err != nil {
		t.Fatal(err)
	}
	if resp["success"] != false || resp["message"] != "no main class" {
		t.Fatalf("resp %+v", resp)
	}
}

func TestSendEventMonotonicSeq(t *testing.T) {
	_, out, conn := pipePair(t)
	// io.Pipe writes block until read, so emit from a goroutine.
	go func() {
		conn.SendEvent("initialized", nil)
		conn.SendEvent("stopped", StoppedEventBody{Reason: "pause", ThreadID: 1})
	}()
	a, err := readFrame(out)
	if err != nil {
		t.Fatal(err)
	}
	b, err := readFrame(out)
	if err != nil {
		t.Fatal(err)
	}
	if a["type"] != "event" || a["event"] != "initialized" {
		t.Fatalf("a %+v", a)
	}
	if b["seq"].(float64) <= a["seq"].(float64) {
		t.Fatalf("seq not increasing: %v then %v", a["seq"], b["seq"])
	}
}

func TestRequestSplitAcrossChunks(t *testing.T) {
	in, out, conn := pipePair(t)
	conn.OnRequest("ping", func(args json.RawMessage) (any, error) {
		var p struct {
			N int `json:"n"`
		}
		_ = json.Unmarshal(args, &p)
		return map[string]any{"n": p.N}, nil
	})
	whole := frame(map[string]any{"seq": 1, "type": "request", "command": "ping", "arguments": map[string]any{"n": 9}})
	split := len(whole) / 2
	go func() {
		fmt.Fprint(in, whole[:split]) // header + part of body
		time.Sleep(10 * time.Millisecond)
		fmt.Fprint(in, whole[split:]) // remainder completes the frame
	}()
	resp, err := readFrame(out)
	if err != nil {
		t.Fatal(err)
	}
	if resp["success"] != true || resp["body"].(map[string]any)["n"].(float64) != 9 {
		t.Fatalf("resp %+v", resp)
	}
}

func TestEventWithNoBodyOmitsBody(t *testing.T) {
	_, out, conn := pipePair(t)
	go conn.SendEvent("initialized", nil)
	m, err := readFrame(out)
	if err != nil {
		t.Fatal(err)
	}
	if m["event"] != "initialized" {
		t.Fatalf("event %+v", m)
	}
	if _, ok := m["body"]; ok {
		t.Fatalf("body should be omitted, got %+v", m)
	}
}

// An event a handler queues with AfterResponse follows the response to its
// request: `initialized` before the `initialize` response makes a client act
// before it knows the capabilities.
func TestAfterResponseRunsOnceTheResponseIsWritten(t *testing.T) {
	in, out, conn := pipePair(t)
	conn.OnRequest("initialize", func(json.RawMessage) (any, error) {
		conn.AfterResponse(func() { conn.SendEvent("initialized", nil) })
		return Capabilities{}, nil
	})
	for seq := 1; seq <= 3; seq++ {
		go fmt.Fprint(in, frame(map[string]any{"seq": seq, "type": "request", "command": "initialize"}))
		first, err := readFrame(out)
		if err != nil {
			t.Fatal(err)
		}
		second, err := readFrame(out)
		if err != nil {
			t.Fatal(err)
		}
		if first["type"] != "response" || second["event"] != "initialized" {
			t.Fatalf("request %d: got %v then %v", seq, first["type"], second["type"])
		}
	}
}

// A reverse request (runInTerminal) goes to the client as a request with its
// own seq; the client's response, matched by request_seq, is what SendRequest
// returns. A handler that has to wait for it answers its own request later.
func TestSendRequestAndRespondLater(t *testing.T) {
	in, out, conn := pipePair(t)
	conn.OnRequest("launch", func(json.RawMessage) (any, error) {
		respond := conn.RespondLater()
		go func() {
			body, err := conn.SendRequest("runInTerminal", map[string]any{"cwd": "/w"})
			if err != nil {
				respond(nil, err)
				return
			}
			var got struct {
				ProcessID int `json:"processId"`
			}
			_ = json.Unmarshal(body, &got)
			respond(map[string]any{"pid": got.ProcessID}, nil)
		}()
		return "dropped", nil
	})
	go fmt.Fprint(in, frame(map[string]any{"seq": 1, "type": "request", "command": "launch"}))
	reverse, err := readFrame(out)
	if err != nil {
		t.Fatal(err)
	}
	if reverse["type"] != "request" || reverse["command"] != "runInTerminal" ||
		reverse["arguments"].(map[string]any)["cwd"] != "/w" {
		t.Fatalf("reverse request: %v", reverse)
	}
	go fmt.Fprint(in, frame(map[string]any{
		"seq": 2, "type": "response", "request_seq": reverse["seq"], "success": true,
		"command": "runInTerminal", "body": map[string]any{"processId": 42},
	}))
	resp, err := readFrame(out)
	if err != nil {
		t.Fatal(err)
	}
	if resp["type"] != "response" || resp["command"] != "launch" || resp["request_seq"].(float64) != 1 ||
		resp["success"] != true || resp["body"].(map[string]any)["pid"].(float64) != 42 {
		t.Fatalf("launch response: %v", resp)
	}
}

// A client that refuses a reverse request fails it with its message.
func TestSendRequestRefused(t *testing.T) {
	in, out, conn := pipePair(t)
	result := make(chan error, 1)
	go func() {
		_, err := conn.SendRequest("runInTerminal", nil)
		result <- err
	}()
	reverse, err := readFrame(out)
	if err != nil {
		t.Fatal(err)
	}
	go fmt.Fprint(in, frame(map[string]any{
		"seq": 1, "type": "response", "request_seq": reverse["seq"], "success": false,
		"command": "runInTerminal", "message": "no terminal",
	}))
	select {
	case err := <-result:
		if err == nil || err.Error() != "no terminal" {
			t.Fatalf("err = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("SendRequest did not return")
	}
}

// A reverse request the client never answers ends with the stream, instead of
// leaving its sender waiting forever.
func TestSendRequestFailsWhenTheStreamCloses(t *testing.T) {
	in, out, conn := pipePair(t)
	result := make(chan error, 1)
	go func() {
		_, err := conn.SendRequest("runInTerminal", nil)
		result <- err
	}()
	if _, err := readFrame(out); err != nil {
		t.Fatal(err)
	}
	_ = in.(io.Closer).Close()
	select {
	case err := <-result:
		if err == nil {
			t.Fatal("no error")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("SendRequest did not return")
	}
	if _, err := conn.SendRequest("runInTerminal", nil); err == nil {
		t.Fatal("a request after the stream closed must fail")
	}
}

// The function RespondLater returns answers the request once: a second call
// writes nothing.
func TestRespondLaterAnswersOnce(t *testing.T) {
	in, out, conn := pipePair(t)
	conn.OnRequest("launch", func(json.RawMessage) (any, error) {
		respond := conn.RespondLater()
		go func() {
			respond("first", nil)
			respond("second", nil)
			conn.SendEvent("after", nil)
		}()
		return nil, nil
	})
	go fmt.Fprint(in, frame(map[string]any{"seq": 1, "type": "request", "command": "launch"}))
	first, err := readFrame(out)
	if err != nil {
		t.Fatal(err)
	}
	second, err := readFrame(out)
	if err != nil {
		t.Fatal(err)
	}
	if first["body"] != "first" || second["event"] != "after" {
		t.Fatalf("got %v then %v", first, second)
	}
}

// CancelRequests fails the reverse requests the client has not answered, for
// a session that ends while it waits for one. Later requests still work.
func TestCancelRequests(t *testing.T) {
	in, out, conn := pipePair(t)
	result := make(chan error, 1)
	go func() {
		_, err := conn.SendRequest("runInTerminal", nil)
		result <- err
	}()
	if _, err := readFrame(out); err != nil {
		t.Fatal(err)
	}
	conn.CancelRequests(errors.New("disconnected"))
	select {
	case err := <-result:
		if err == nil || err.Error() != "disconnected" {
			t.Fatalf("err = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("SendRequest did not return")
	}

	go func() {
		_, err := conn.SendRequest("runInTerminal", nil)
		result <- err
	}()
	reverse, err := readFrame(out)
	if err != nil {
		t.Fatal(err)
	}
	go fmt.Fprint(in, frame(map[string]any{
		"seq": 1, "type": "response", "request_seq": reverse["seq"], "success": true, "command": "runInTerminal",
	}))
	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("err = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("SendRequest did not return")
	}
}
