package browser

import (
	"context"
	"encoding/json"
	"fmt"
	"lever/internal/infrastructure/errcode"
	"sync"
	"time"
)

// CDP (Chrome DevTools Protocol) client over the loopback websocket.
// Only the domains the 8 browser tools need: Target, Page, Runtime,
// Input, Browser (download behaviour / close). Events are drained
// and dropped except download progress, which is recorded for the
// action log; nothing from the page (cookies included) is ever
// surfaced to the model beyond snapshot text.

type cdpResponse struct {
	Result json.RawMessage
	Err    *cdpError
}

type cdpError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type cdpClient struct {
	ws *wsConn
	// worker: Playwright runtime transport; when set, call()
	// routes through the Lifecycle Manager worker instead of
	// the raw CDP websocket (worker.go).
	worker *workerClient

	mu      sync.Mutex
	nextID  int
	pending map[int]chan cdpResponse
	closed  bool

	// onEvent receives (cdpSessionID, method, params); set at
	// construction, before readLoop starts, so no event is lost
	// and the field is never written concurrently.
	onEvent func(sessionID, method string, params json.RawMessage)
}

func (c *cdpClient) isClosed() bool {
	if c.worker != nil {
		return c.worker.isClosed()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

func newCDPClient(ws *wsConn, onEvent func(sessionID, method string, params json.RawMessage)) *cdpClient {
	c := &cdpClient{ws: ws, pending: map[int]chan cdpResponse{}, onEvent: onEvent}
	go c.readLoop()
	return c
}

func (c *cdpClient) readLoop() {
	for {
		msg, err := c.ws.readMessage()
		if err != nil {
			c.mu.Lock()
			c.closed = true
			for id, ch := range c.pending {
				ch <- cdpResponse{Err: &cdpError{Code: -1, Message: "CDP connection closed"}}
				delete(c.pending, id)
			}
			c.mu.Unlock()
			return
		}
		var envelope struct {
			ID        *int            `json:"id"`
			SessionID string          `json:"sessionId"`
			Method    string          `json:"method"`
			Params    json.RawMessage `json:"params"`
			Result    json.RawMessage `json:"result"`
			Error     *cdpError       `json:"error"`
		}
		if err := json.Unmarshal(msg, &envelope); err != nil {
			continue
		}
		if envelope.ID == nil {
			if c.onEvent != nil && envelope.Method != "" {
				c.onEvent(envelope.SessionID, envelope.Method, envelope.Params)
			}
			continue
		}
		c.mu.Lock()
		ch, ok := c.pending[*envelope.ID]
		if ok {
			delete(c.pending, *envelope.ID)
		}
		c.mu.Unlock()
		if ok {
			ch <- cdpResponse{Result: envelope.Result, Err: envelope.Error}
		}
	}
}

// call sends one CDP command. sessionID "" = browser-level target.
func (c *cdpClient) call(ctx context.Context, sessionID, method string, params any) (json.RawMessage, error) {
	if c.worker != nil {
		return c.worker.cdpCall(ctx, sessionID, method, params)
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, &Error{Code: errcode.BrowserCDPClosed, Message: "browser connection is closed; it will restart on next use", Retryable: true}
	}
	c.nextID++
	id := c.nextID
	ch := make(chan cdpResponse, 1)
	c.pending[id] = ch
	c.mu.Unlock()

	payload := map[string]any{"id": id, "method": method}
	if params != nil {
		payload["params"] = params
	}
	if sessionID != "" {
		payload["sessionId"] = sessionID
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	if err := c.ws.writeText(data); err != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, &Error{Code: errcode.BrowserCDPClosed, Message: "writing to browser failed", Retryable: true}
	}
	select {
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, &Error{Code: errcode.BrowserTimeout, Message: fmt.Sprintf("browser command %s timed out", method), Retryable: true}
	case resp := <-ch:
		if resp.Err != nil {
			if resp.Err.Code == -1 {
				// Local sentinel from readLoop: the socket died
				// with this call in flight (connection loss,
				// not a page error). Recovery governance keys
				// off this code.
				return nil, &Error{
					Code:      errcode.BrowserCDPClosed,
					Message:   fmt.Sprintf("%s: %s", method, resp.Err.Message),
					Retryable: true,
					CDPCode:   resp.Err.Code,
				}
			}
			return nil, &Error{
				Code:      errcode.BrowserCDPError,
				Message:   fmt.Sprintf("%s: %s", method, resp.Err.Message),
				Retryable: resp.Err.Code == -32001, // session gone: recoverable by reopening
				CDPCode:   resp.Err.Code,
			}
		}
		return resp.Result, nil
	}
}

func (c *cdpClient) close() {
	if c.worker != nil {
		// Ordered teardown is killProcessLocked's job (worker
		// shutdown -> supervisor); close() only unblocks calls.
		return
	}
	c.ws.close()
}

// evaluate runs JS in the page and returns the JSON value. The
// expression is always our own constant script with JSON-encoded
// arguments appended — model text never becomes code.
func (c *cdpClient) evaluate(ctx context.Context, sessionID, expression string, out any) error {
	raw, err := c.call(ctx, sessionID, "Runtime.evaluate", map[string]any{
		"expression":    expression,
		"returnByValue": true,
		"awaitPromise":  true,
	})
	if err != nil {
		return err
	}
	var res struct {
		Result struct {
			Value json.RawMessage `json:"value"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text string `json:"text"`
		} `json:"exceptionDetails"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return &Error{Code: errcode.BrowserCDPError, Message: "unparseable Runtime.evaluate result"}
	}
	if res.ExceptionDetails != nil {
		return &Error{Code: errcode.BrowserPageError, Message: "page script error: " + res.ExceptionDetails.Text}
	}
	if out == nil || len(res.Result.Value) == 0 {
		return nil
	}
	// Our scripts return a JSON string; accept either that or a raw value.
	var asString string
	if err := json.Unmarshal(res.Result.Value, &asString); err == nil {
		return json.Unmarshal([]byte(asString), out)
	}
	return json.Unmarshal(res.Result.Value, out)
}
