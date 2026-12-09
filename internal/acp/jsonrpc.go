// Package acp carries the Agent Client Protocol (newline-delimited JSON-RPC
// 2.0) between an editor and a server-side agent (dev-docs/spec.md §8.3):
// the allowlists and rewrites each side applies, and the translation from
// ACP to codex's app-server protocol.
package acp

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
)

// MaxMessageBytes bounds one JSON-RPC message on either side.
const MaxMessageBytes = 16 << 20

// JSON-RPC error codes used here.
const (
	CodeInvalidRequest = -32600
	CodeMethodNotFound = -32601
	CodeInvalidParams  = -32602
	CodeInternal       = -32603
)

// Msg is one JSON-RPC message. Request: ID and Method. Notification: Method
// only. Response: ID with Result or Error.
type Msg struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

// RPCError is a JSON-RPC error object.
type RPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *RPCError) Error() string { return fmt.Sprintf("jsonrpc %d: %s", e.Code, e.Message) }

// Parse decodes one message and checks it is a request, a notification or a
// response.
func Parse(raw []byte) (*Msg, error) {
	if len(raw) > MaxMessageBytes {
		return nil, fmt.Errorf("message of %d bytes exceeds %d", len(raw), MaxMessageBytes)
	}
	var m Msg
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	if m.JSONRPC != "2.0" {
		return nil, fmt.Errorf("not JSON-RPC 2.0")
	}
	if len(m.ID) > 0 && !validID(m.ID) {
		return nil, fmt.Errorf("id must be a string or a number")
	}
	if m.Method == "" && len(m.ID) == 0 {
		return nil, fmt.Errorf("message has neither method nor id")
	}
	return &m, nil
}

func validID(id json.RawMessage) bool {
	t := bytes.TrimSpace(id)
	if len(t) == 0 {
		return false
	}
	switch t[0] {
	case '"':
		var s string
		return json.Unmarshal(t, &s) == nil
	case '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		var n json.Number
		return json.Unmarshal(t, &n) == nil
	}
	return false
}

// IsRequest reports a method call that expects a response.
func (m *Msg) IsRequest() bool { return m.Method != "" && len(m.ID) > 0 }

// IsNotification reports a method call without an id.
func (m *Msg) IsNotification() bool { return m.Method != "" && len(m.ID) == 0 }

// IsResponse reports a result or an error for an earlier request.
func (m *Msg) IsResponse() bool { return m.Method == "" && len(m.ID) > 0 }

// IDKey is the id as a map key ("s:..." or "n:...").
func IDKey(id json.RawMessage) string {
	t := bytes.TrimSpace(id)
	if len(t) > 0 && t[0] == '"' {
		var s string
		_ = json.Unmarshal(t, &s)
		return "s:" + s
	}
	return "n:" + string(t)
}

// Encode marshals v as one line (no trailing newline).
func Encode(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		b, _ = json.Marshal(ErrorResponse(nil, CodeInternal, "encode: "+err.Error()))
	}
	return b
}

// ErrorResponse builds the error reply to a request.
func ErrorResponse(id json.RawMessage, code int, msg string) *Msg {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	return &Msg{JSONRPC: "2.0", ID: id, Error: &RPCError{Code: code, Message: msg}}
}

// Response builds a result reply to a request.
func Response(id json.RawMessage, result any) *Msg {
	b, err := json.Marshal(result)
	if err != nil {
		return ErrorResponse(id, CodeInternal, err.Error())
	}
	return &Msg{JSONRPC: "2.0", ID: id, Result: b}
}

// Request builds a request with id.
func Request(id json.RawMessage, method string, params any) *Msg {
	b, _ := json.Marshal(params)
	return &Msg{JSONRPC: "2.0", ID: id, Method: method, Params: b}
}

// Notification builds a notification.
func Notification(method string, params any) *Msg {
	b, _ := json.Marshal(params)
	return &Msg{JSONRPC: "2.0", Method: method, Params: b}
}

// object decodes params as a JSON object, keeping unknown fields as raw.
func object(raw json.RawMessage) (map[string]json.RawMessage, error) {
	obj := map[string]json.RawMessage{}
	if len(bytes.TrimSpace(raw)) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		return obj, nil
	}
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, fmt.Errorf("params must be an object")
	}
	if obj == nil {
		obj = map[string]json.RawMessage{}
	}
	return obj, nil
}

func setJSON(obj map[string]json.RawMessage, key string, v any) {
	b, _ := json.Marshal(v)
	obj[key] = b
}

// ReadLine reads one newline-terminated message of at most max bytes,
// without the line ending. At the end of the stream it returns what is left
// with io.EOF.
func ReadLine(r *bufio.Reader, max int) ([]byte, error) {
	var buf []byte
	for {
		chunk, err := r.ReadSlice('\n')
		buf = append(buf, chunk...)
		if len(buf) > max {
			return nil, fmt.Errorf("line exceeds %d bytes", max)
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		return bytes.TrimRight(buf, "\r\n"), err
	}
}
