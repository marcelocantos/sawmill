// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package lspclient

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// jsonrpcRequest is a JSON-RPC 2.0 request.
type jsonrpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      *int64 `json:"id,omitempty"` // nil for notifications
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

// jsonrpcResponse is a JSON-RPC 2.0 response.
type jsonrpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      *int64          `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *jsonrpcError   `json:"error,omitempty"`
}

type jsonrpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *jsonrpcError) Error() string {
	return fmt.Sprintf("JSON-RPC error %d: %s", e.Code, e.Message)
}

// conn manages a JSON-RPC 2.0 connection over an io.ReadWriteCloser using
// LSP's Content-Length framing (HTTP-style headers).
type conn struct {
	rwc     io.ReadWriteCloser
	reader  *bufio.Reader
	writeMu sync.Mutex
	nextID  atomic.Int64

	pendingMu sync.Mutex
	pending   map[int64]chan *jsonrpcResponse

	// notifications receives server-initiated notifications.
	notifications chan *jsonrpcRequest

	done chan struct{}
}

func newConn(rwc io.ReadWriteCloser) *conn {
	c := &conn{
		rwc:           rwc,
		reader:        bufio.NewReader(rwc),
		pending:       make(map[int64]chan *jsonrpcResponse),
		notifications: make(chan *jsonrpcRequest, 64),
		done:          make(chan struct{}),
	}
	go c.readLoop()
	return c
}

// call sends a request and waits for a response with no deadline. Prefer
// callCtx: a server that never answers would hold the caller forever.
func (c *conn) call(method string, params, result any) error {
	return c.callCtx(context.Background(), method, params, result)
}

// callCtx sends a request and waits for its response, the connection's end,
// or ctx's end, whichever comes first.
func (c *conn) callCtx(ctx context.Context, method string, params, result any) error {
	id := c.nextID.Add(1)
	req := jsonrpcRequest{
		JSONRPC: "2.0",
		ID:      &id,
		Method:  method,
		Params:  params,
	}

	ch := make(chan *jsonrpcResponse, 1)
	c.pendingMu.Lock()
	c.pending[id] = ch
	c.pendingMu.Unlock()

	if err := c.write(req); err != nil {
		c.pendingMu.Lock()
		delete(c.pending, id)
		c.pendingMu.Unlock()
		return fmt.Errorf("writing %s request: %w", method, err)
	}

	select {
	case resp := <-ch:
		if resp.Error != nil {
			return resp.Error
		}
		if result != nil && len(resp.Result) > 0 {
			return json.Unmarshal(resp.Result, result)
		}
		return nil
	case <-c.done:
		return fmt.Errorf("connection closed while waiting for %s response", method)
	case <-ctx.Done():
		c.pendingMu.Lock()
		delete(c.pending, id)
		c.pendingMu.Unlock()
		return fmt.Errorf("waiting for %s response: %w", method, ctx.Err())
	}
}

// notify sends a notification (no response expected).
func (c *conn) notify(method string, params any) error {
	req := jsonrpcRequest{
		JSONRPC: "2.0",
		Method:  method,
		Params:  params,
	}
	return c.write(req)
}

// writeTimeout bounds one message write. A server that stops reading its
// stdin fills the pipe, and an unbounded write would hold the caller (and
// writeMu, and every later caller) forever.
const writeTimeout = 10 * time.Second

func (c *conn) write(msg any) error {
	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	header := fmt.Sprintf("Content-Length: %d\r\n\r\n", len(data))

	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	done := make(chan error, 1)
	go func() {
		if _, err := io.WriteString(c.rwc, header); err != nil {
			done <- err
			return
		}
		_, err := c.rwc.Write(data)
		done <- err
	}()
	select {
	case err := <-done:
		return err
	case <-time.After(writeTimeout):
		// Closing the connection unblocks the stuck write; the server is
		// treated as dead, and the pool starts a fresh one next time.
		_ = c.rwc.Close()
		<-done
		return fmt.Errorf("writing to language server: stalled for %s", writeTimeout)
	}
}

func (c *conn) readLoop() {
	defer close(c.done)

	for {
		length, err := c.readHeaders()
		if err != nil {
			return
		}

		body := make([]byte, length)
		if _, err := io.ReadFull(c.reader, body); err != nil {
			return
		}

		// A message with a method is a request or notification from the
		// server. Check that first: a server request carries an id too, and
		// mistaking it for a response would hand it to whichever of our
		// calls happens to share that id.
		var probe struct {
			Method string `json:"method"`
		}
		_ = json.Unmarshal(body, &probe)
		if probe.Method != "" {
			var req struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
			}
			if err := json.Unmarshal(body, &req); err != nil {
				continue
			}
			if len(req.ID) > 0 && string(req.ID) != "null" {
				// Servers block on some of their requests (gopls waits for
				// workspace/configuration), so every one gets an answer.
				go c.answerServerRequest(req.ID, req.Method, req.Params)
				continue
			}
			var params any
			_ = json.Unmarshal(req.Params, &params)
			select {
			case c.notifications <- &jsonrpcRequest{JSONRPC: "2.0", Method: req.Method, Params: params}:
			default:
				// Drop if notification buffer is full.
			}
			continue
		}

		var resp jsonrpcResponse
		if err := json.Unmarshal(body, &resp); err == nil && resp.ID != nil {
			c.pendingMu.Lock()
			ch, ok := c.pending[*resp.ID]
			if ok {
				delete(c.pending, *resp.ID)
			}
			c.pendingMu.Unlock()
			if ok {
				ch <- &resp
			}
		}
	}
}

// answerServerRequest replies to a server-initiated request. Sawmill offers
// no client features, so the answers are the neutral ones: default settings
// for each configuration item, and acceptance for registrations and
// progress tokens.
func (c *conn) answerServerRequest(id json.RawMessage, method string, params json.RawMessage) {
	var result any
	switch method {
	case "workspace/configuration":
		var p struct {
			Items []json.RawMessage `json:"items"`
		}
		_ = json.Unmarshal(params, &p)
		result = make([]any, len(p.Items))
	case "workspace/workspaceFolders":
		result = []any{}
	}
	_ = c.write(struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Result  any             `json:"result"`
	}{"2.0", id, result})
}

func (c *conn) readHeaders() (int, error) {
	var contentLength int
	for {
		line, err := c.reader.ReadString('\n')
		if err != nil {
			return 0, err
		}
		line = strings.TrimSpace(line)
		if line == "" {
			break
		}
		if strings.HasPrefix(line, "Content-Length:") {
			val := strings.TrimSpace(strings.TrimPrefix(line, "Content-Length:"))
			n, err := strconv.Atoi(val)
			if err != nil {
				return 0, fmt.Errorf("invalid Content-Length %q: %w", val, err)
			}
			contentLength = n
		}
	}
	if contentLength == 0 {
		return 0, fmt.Errorf("missing Content-Length header")
	}
	return contentLength, nil
}

func (c *conn) close() error {
	return c.rwc.Close()
}
