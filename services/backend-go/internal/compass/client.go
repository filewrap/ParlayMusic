package compass

// UDS client to the ml-python service (data/parlay-ml.sock, the
// same length-prefixed JSON envelope as core<->backend,
// contracts/uds-protocol.md). The backend is the sole client/broker
// to ml-python (DESIGN-UNIFY §6): core-cpp never talks to ML
// directly, and ML holds no Telegram token.
//
// The connection is lazy and self-healing: the first Call dials,
// a dropped connection fails its in-flight calls honestly and the
// next Call redials. Events from ML (CompassDelivery) are handed
// to the registered handler on the read goroutine — the handler
// must not block it for long (the broker's handler only mints
// tokens, checks consent, and emits to core).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"parlay/backend-go/internal/uds"
)

// MLClient is the broker's seam to ml-python. Tests substitute a
// fake; production uses UDSClient.
type MLClient interface {
	Call(ctx context.Context, action string, payload any) (json.RawMessage, error)
	SetEventHandler(fn func(event string, data json.RawMessage))
}

// mlError is an error envelope from ml-python, carrying its code so
// the broker can map bad_request/not_found through to core instead
// of flattening everything to engine_unavailable.
type mlError struct {
	Code    string
	Message string
}

func (e *mlError) Error() string { return e.Code + ": " + e.Message }

type mlEnvelope struct {
	Type      string          `json:"type"`
	RequestID int64           `json:"request_id,omitempty"`
	Action    string          `json:"action,omitempty"`
	Payload   json.RawMessage `json:"payload,omitempty"`
	Event     string          `json:"event,omitempty"`
	Data      json.RawMessage `json:"data,omitempty"`
	OK        *bool           `json:"ok,omitempty"`
	Error     *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

type mlResult struct {
	data json.RawMessage
	err  error
}

// UDSClient is one multiplexed connection to ml-python.
type UDSClient struct {
	socketPath string

	mu      sync.Mutex
	conn    net.Conn
	pending map[int64]chan mlResult
	handler func(event string, data json.RawMessage)

	writeMu sync.Mutex
	nextID  atomic.Int64
}

// NewUDSClient builds a client for the ml socket at socketPath.
// Nothing is dialled until the first Call.
func NewUDSClient(socketPath string) *UDSClient {
	return &UDSClient{
		socketPath: socketPath,
		pending:    map[int64]chan mlResult{},
	}
}

// SocketPath returns the ml socket path this client dials.
func (c *UDSClient) SocketPath() string { return c.socketPath }

// SetEventHandler registers the ML event sink (CompassDelivery).
func (c *UDSClient) SetEventHandler(fn func(event string, data json.RawMessage)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.handler = fn
}

func (c *UDSClient) ensureConn() (net.Conn, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn != nil {
		return c.conn, nil
	}
	conn, err := net.DialTimeout("unix", c.socketPath, 5*time.Second)
	if err != nil {
		return nil, fmt.Errorf("ml-python unavailable at %s: %w", c.socketPath, err)
	}
	c.conn = conn
	go c.readLoop(conn)
	return conn, nil
}

func (c *UDSClient) readLoop(conn net.Conn) {
	for {
		raw, err := uds.ReadFrame(conn)
		if err != nil {
			c.dropConn(conn, err)
			return
		}
		var env mlEnvelope
		if err := json.Unmarshal(raw, &env); err != nil {
			log.Printf("compass: undecodable ml frame: %v", err)
			continue
		}
		switch env.Type {
		case "response":
			c.mu.Lock()
			ch, ok := c.pending[env.RequestID]
			if ok {
				delete(c.pending, env.RequestID)
			}
			c.mu.Unlock()
			if !ok {
				continue
			}
			if env.OK != nil && *env.OK {
				ch <- mlResult{data: env.Data}
			} else if env.Error != nil {
				ch <- mlResult{err: &mlError{Code: env.Error.Code, Message: env.Error.Message}}
			} else {
				ch <- mlResult{err: errors.New("ml-python response carried neither ok nor error")}
			}
		case "event":
			c.mu.Lock()
			handler := c.handler
			c.mu.Unlock()
			if handler != nil {
				handler(env.Event, env.Data)
			}
		}
	}
}

func (c *UDSClient) dropConn(conn net.Conn, cause error) {
	c.mu.Lock()
	if c.conn == conn {
		c.conn = nil
	}
	pending := c.pending
	c.pending = map[int64]chan mlResult{}
	c.mu.Unlock()
	_ = conn.Close()
	for _, ch := range pending {
		ch <- mlResult{err: fmt.Errorf("ml-python connection lost: %w", cause)}
	}
}

// Call sends one action to ml-python and waits for its response or
// ctx cancellation. A dial failure is an honest error naming the
// socket — Compass being down must never look like "no picks".
func (c *UDSClient) Call(ctx context.Context, action string, payload any) (json.RawMessage, error) {
	conn, err := c.ensureConn()
	if err != nil {
		return nil, err
	}
	rawPayload, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	id := c.nextID.Add(1)
	ch := make(chan mlResult, 1)
	c.mu.Lock()
	c.pending[id] = ch
	c.mu.Unlock()

	frame, err := json.Marshal(mlEnvelope{
		Type: "request", RequestID: id, Action: action, Payload: rawPayload,
	})
	if err == nil {
		c.writeMu.Lock()
		err = uds.WriteFrame(conn, frame)
		c.writeMu.Unlock()
	}
	if err != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		c.dropConn(conn, err)
		return nil, fmt.Errorf("ml-python write failed: %w", err)
	}
	select {
	case res := <-ch:
		return res.data, res.err
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, ctx.Err()
	}
}
