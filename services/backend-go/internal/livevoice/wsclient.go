package livevoice

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Minimal RFC 6455 WebSocket client (the backend has no
// websocket dependency and this step adds none): HTTP upgrade
// with caller headers, masked client frames, fragmented-message
// reassembly, ping->pong, close handshake. Text messages only
// on the send side (Gemini Live speaks JSON text frames);
// inbound binary frames are delivered as messages too.
//
// The dial error never carries the request URL: the live-token
// leg authenticates with ?access_token=… and token values must
// never reach a log line. Callers get the HTTP status / close
// reason only.

const (
	wsOpContinuation = 0x0
	wsOpText         = 0x1
	wsOpBinary       = 0x2
	wsOpClose        = 0x8
	wsOpPing         = 0x9
	wsOpPong         = 0xA
)

// wsCloseError is a peer-initiated close with its code/reason.
type wsCloseError struct {
	Code   int
	Reason string
}

func (e *wsCloseError) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("websocket closed by peer: code %d: %s", e.Code, e.Reason)
	}
	return fmt.Sprintf("websocket closed by peer: code %d", e.Code)
}

// wsDialError is a failed upgrade; Status is the HTTP status
// when the server answered with one (0 on a transport failure).
type wsDialError struct {
	Status int
	Msg    string
}

func (e *wsDialError) Error() string {
	if e.Status != 0 {
		return fmt.Sprintf("websocket upgrade failed: HTTP %d %s", e.Status, e.Msg)
	}
	return "websocket dial failed: " + e.Msg
}

type wsConn struct {
	conn   net.Conn
	reader *bufio.Reader

	writeMu sync.Mutex
	closeMu sync.Once
	closed  chan struct{}
}

var wsGUID = []byte("258EAFA5-E914-47DA-95CA-C5AB0DC85B11")

// dialWebSocket opens a WebSocket to rawURL (ws:// or wss://)
// with extra headers. ctx bounds the dial + upgrade.
func dialWebSocket(ctx context.Context, rawURL string, headers http.Header) (*wsConn, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, &wsDialError{Msg: "invalid endpoint URL"}
	}
	host := u.Host
	if !strings.Contains(host, ":") {
		if u.Scheme == "wss" {
			host += ":443"
		} else {
			host += ":80"
		}
	}
	dialer := &net.Dialer{}
	var conn net.Conn
	if u.Scheme == "wss" {
		tlsDialer := &tls.Dialer{
			NetDialer: dialer,
			Config:    &tls.Config{ServerName: u.Hostname(), MinVersion: tls.VersionTLS12},
		}
		conn, err = tlsDialer.DialContext(ctx, "tcp", host)
	} else if u.Scheme == "ws" {
		conn, err = dialer.DialContext(ctx, "tcp", host)
	} else {
		return nil, &wsDialError{Msg: "unsupported scheme " + u.Scheme}
	}
	if err != nil {
		return nil, &wsDialError{Msg: err.Error()}
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	keyBytes := make([]byte, 16)
	if _, err := rand.Read(keyBytes); err != nil {
		conn.Close()
		return nil, &wsDialError{Msg: err.Error()}
	}
	key := base64.StdEncoding.EncodeToString(keyBytes)
	path := u.RequestURI()
	if path == "" {
		path = "/"
	}
	var req strings.Builder
	fmt.Fprintf(&req, "GET %s HTTP/1.1\r\n", path)
	fmt.Fprintf(&req, "Host: %s\r\n", u.Host)
	req.WriteString("Upgrade: websocket\r\n")
	req.WriteString("Connection: Upgrade\r\n")
	fmt.Fprintf(&req, "Sec-WebSocket-Key: %s\r\n", key)
	req.WriteString("Sec-WebSocket-Version: 13\r\n")
	for name, values := range headers {
		for _, v := range values {
			fmt.Fprintf(&req, "%s: %s\r\n", name, v)
		}
	}
	req.WriteString("\r\n")
	if _, err := io.WriteString(conn, req.String()); err != nil {
		conn.Close()
		return nil, &wsDialError{Msg: err.Error()}
	}
	reader := bufio.NewReader(conn)
	resp, err := http.ReadResponse(reader, &http.Request{Method: http.MethodGet})
	if err != nil {
		conn.Close()
		return nil, &wsDialError{Msg: err.Error()}
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		// Drain a bounded slice of the error body for the reason
		// (quota/auth text lives there); never the request URL.
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		conn.Close()
		msg := strings.TrimSpace(string(body))
		if msg == "" {
			msg = resp.Status
		}
		if len(msg) > 300 {
			msg = msg[:300]
		}
		return nil, &wsDialError{Status: resp.StatusCode, Msg: msg}
	}
	accept := resp.Header.Get("Sec-WebSocket-Accept")
	h := sha1.New()
	h.Write([]byte(key))
	h.Write(wsGUID)
	want := base64.StdEncoding.EncodeToString(h.Sum(nil))
	if accept != want {
		conn.Close()
		return nil, &wsDialError{Msg: "bad Sec-WebSocket-Accept"}
	}
	_ = conn.SetDeadline(time.Time{})
	return &wsConn{conn: conn, reader: reader, closed: make(chan struct{})}, nil
}

// WriteText sends one text message.
func (c *wsConn) WriteText(payload []byte) error {
	return c.writeFrame(wsOpText, payload)
}

// WritePing sends a ping (keepalive).
func (c *wsConn) WritePing() error {
	return c.writeFrame(wsOpPing, nil)
}

func (c *wsConn) writeFrame(opcode byte, payload []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	select {
	case <-c.closed:
		return errors.New("websocket closed")
	default:
	}
	var header []byte
	header = append(header, 0x80|opcode)
	n := len(payload)
	switch {
	case n < 126:
		header = append(header, 0x80|byte(n))
	case n <= 0xFFFF:
		header = append(header, 0x80|126, byte(n>>8), byte(n))
	default:
		header = append(header, 0x80|127)
		var ext [8]byte
		binary.BigEndian.PutUint64(ext[:], uint64(n))
		header = append(header, ext[:]...)
	}
	var mask [4]byte
	if _, err := rand.Read(mask[:]); err != nil {
		return err
	}
	header = append(header, mask[:]...)
	masked := make([]byte, n)
	for i, b := range payload {
		masked[i] = b ^ mask[i%4]
	}
	if _, err := c.conn.Write(header); err != nil {
		return err
	}
	if n > 0 {
		if _, err := c.conn.Write(masked); err != nil {
			return err
		}
	}
	return nil
}

// ReadMessage returns the next complete data message, answering
// pings along the way. A peer close returns *wsCloseError.
func (c *wsConn) ReadMessage() ([]byte, error) {
	var message []byte
	for {
		opcode, payload, fin, err := c.readFrame()
		if err != nil {
			return nil, err
		}
		switch opcode {
		case wsOpPing:
			_ = c.writeFrame(wsOpPong, payload)
		case wsOpPong:
			// Keepalive answer; nothing to do.
		case wsOpClose:
			code := 1005
			reason := ""
			if len(payload) >= 2 {
				code = int(binary.BigEndian.Uint16(payload[:2]))
				reason = string(payload[2:])
			}
			// Echo the close, then report it.
			_ = c.writeFrame(wsOpClose, payload)
			c.shutdown()
			return nil, &wsCloseError{Code: code, Reason: reason}
		case wsOpText, wsOpBinary, wsOpContinuation:
			message = append(message, payload...)
			if fin {
				return message, nil
			}
		default:
			return nil, fmt.Errorf("websocket: unknown opcode %d", opcode)
		}
	}
}

func (c *wsConn) readFrame() (opcode byte, payload []byte, fin bool, err error) {
	var head [2]byte
	if _, err := io.ReadFull(c.reader, head[:]); err != nil {
		return 0, nil, false, err
	}
	fin = head[0]&0x80 != 0
	opcode = head[0] & 0x0F
	masked := head[1]&0x80 != 0
	length := uint64(head[1] & 0x7F)
	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(c.reader, ext[:]); err != nil {
			return 0, nil, false, err
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(c.reader, ext[:]); err != nil {
			return 0, nil, false, err
		}
		length = binary.BigEndian.Uint64(ext[:])
	}
	if length > 64<<20 {
		return 0, nil, false, fmt.Errorf("websocket: frame too large (%d bytes)", length)
	}
	var mask [4]byte
	if masked {
		if _, err := io.ReadFull(c.reader, mask[:]); err != nil {
			return 0, nil, false, err
		}
	}
	payload = make([]byte, length)
	if _, err := io.ReadFull(c.reader, payload); err != nil {
		return 0, nil, false, err
	}
	if masked {
		for i := range payload {
			payload[i] ^= mask[i%4]
		}
	}
	return opcode, payload, fin, nil
}

// SetReadDeadline bounds the next reads (setup wait).
func (c *wsConn) SetReadDeadline(t time.Time) {
	_ = c.conn.SetReadDeadline(t)
}

// Close sends a close frame and tears the connection down.
func (c *wsConn) Close() {
	_ = c.writeFrame(wsOpClose, nil)
	c.shutdown()
}

func (c *wsConn) shutdown() {
	c.closeMu.Do(func() {
		close(c.closed)
		_ = c.conn.Close()
	})
}
