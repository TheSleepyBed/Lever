package browser

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"lever/internal/infrastructure/errcode"
	"net"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Minimal RFC 6455 WebSocket client, just enough for CDP on
// loopback: text messages, fragmentation, ping/pong, close. The
// dependency budget forbids gorilla/websocket, and CDP messages are
// plain JSON text, so a small auditable client beats a vendored one.
// It refuses non-loopback endpoints: CDP must never leave this host.

const wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
const maxWSMessage = 32 << 20 // screenshots arrive base64 in JSON

type wsConn struct {
	conn      net.Conn
	br        *bufio.Reader
	wmu       sync.Mutex
	closeOnce sync.Once
}

func dialWS(ctx context.Context, rawURL string) (*wsConn, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "ws" || u.Host == "" {
		return nil, &Error{Code: errcode.BrowserCDPBadEndpoint, Message: "CDP endpoint must be ws://127.0.0.1:port/..."}
	}
	host := u.Hostname()
	ip := net.ParseIP(host)
	if host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return nil, &Error{Code: errcode.BrowserCDPNotLoopback, Message: fmt.Sprintf("refusing CDP endpoint on non-loopback host %q", host)}
	}
	d := net.Dialer{Timeout: 5 * time.Second}
	conn, err := d.DialContext(ctx, "tcp", u.Host)
	if err != nil {
		return nil, &Error{Code: errcode.BrowserCDPUnreachable, Message: "cannot connect to browser CDP port", Retryable: true}
	}
	keyBytes := make([]byte, 16)
	if _, err := rand.Read(keyBytes); err != nil {
		conn.Close()
		return nil, err
	}
	key := base64.StdEncoding.EncodeToString(keyBytes)
	path := u.RequestURI()
	if path == "" {
		path = "/"
	}
	// Chromium requires Host to be an IP/localhost (DNS-rebinding
	// guard on its side too); u.Host already is.
	req := fmt.Sprintf("GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n\r\n",
		path, u.Host, key)
	if deadline, ok := ctx.Deadline(); ok {
		conn.SetDeadline(deadline)
	} else {
		conn.SetDeadline(time.Now().Add(10 * time.Second))
	}
	if _, err := io.WriteString(conn, req); err != nil {
		conn.Close()
		return nil, err
	}
	br := bufio.NewReader(conn)
	status, err := br.ReadString('\n')
	if err != nil {
		conn.Close()
		return nil, err
	}
	if !strings.Contains(status, "101") {
		conn.Close()
		return nil, &Error{Code: errcode.BrowserCDPHandshake, Message: "CDP websocket upgrade refused: " + strings.TrimSpace(status)}
	}
	expect := wsAccept(key)
	accepted := false
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			conn.Close()
			return nil, err
		}
		if line == "\r\n" || line == "\n" {
			break
		}
		if k, v, ok := strings.Cut(line, ":"); ok &&
			strings.EqualFold(strings.TrimSpace(k), "Sec-WebSocket-Accept") &&
			strings.TrimSpace(v) == expect {
			accepted = true
		}
	}
	if !accepted {
		conn.Close()
		return nil, &Error{Code: errcode.BrowserCDPHandshake, Message: "CDP websocket accept key mismatch"}
	}
	conn.SetDeadline(time.Time{})
	return &wsConn{conn: conn, br: br}, nil
}

func wsAccept(key string) string {
	h := sha1.Sum([]byte(key + wsGUID))
	return base64.StdEncoding.EncodeToString(h[:])
}

// writeText sends one masked text frame.
func (c *wsConn) writeText(payload []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	return c.writeFrameLocked(0x1, payload)
}

func (c *wsConn) writeFrameLocked(opcode byte, payload []byte) error {
	var header []byte
	header = append(header, 0x80|opcode)
	maskBit := byte(0x80)
	switch n := len(payload); {
	case n < 126:
		header = append(header, maskBit|byte(n))
	case n <= 0xFFFF:
		header = append(header, maskBit|126, byte(n>>8), byte(n))
	default:
		header = append(header, maskBit|127)
		var b [8]byte
		binary.BigEndian.PutUint64(b[:], uint64(n))
		header = append(header, b[:]...)
	}
	var mask [4]byte
	if _, err := rand.Read(mask[:]); err != nil {
		return err
	}
	header = append(header, mask[:]...)
	masked := make([]byte, len(payload))
	for i, b := range payload {
		masked[i] = b ^ mask[i%4]
	}
	if _, err := c.conn.Write(header); err != nil {
		return err
	}
	_, err := c.conn.Write(masked)
	return err
}

var errWSClosed = errors.New("websocket closed")

// readMessage returns the next complete text/binary message,
// answering pings and assembling fragments.
func (c *wsConn) readMessage() ([]byte, error) {
	var assembled []byte
	for {
		opcode, payload, fin, err := c.readFrame()
		if err != nil {
			return nil, err
		}
		switch opcode {
		case 0x9: // ping -> pong
			c.wmu.Lock()
			_ = c.writeFrameLocked(0xA, payload)
			c.wmu.Unlock()
		case 0xA: // pong, ignore
		case 0x8: // close
			return nil, errWSClosed
		case 0x1, 0x2: // text/binary start
			assembled = append(assembled[:0], payload...)
			if fin {
				return assembled, nil
			}
		case 0x0: // continuation
			assembled = append(assembled, payload...)
			if len(assembled) > maxWSMessage {
				return nil, fmt.Errorf("websocket message exceeds %d bytes", maxWSMessage)
			}
			if fin {
				return assembled, nil
			}
		default:
			return nil, fmt.Errorf("unsupported websocket opcode %d", opcode)
		}
	}
}

func (c *wsConn) readFrame() (opcode byte, payload []byte, fin bool, err error) {
	var h [2]byte
	if _, err := io.ReadFull(c.br, h[:]); err != nil {
		return 0, nil, false, err
	}
	fin = h[0]&0x80 != 0
	opcode = h[0] & 0x0F
	masked := h[1]&0x80 != 0
	length := uint64(h[1] & 0x7F)
	switch length {
	case 126:
		var b [2]byte
		if _, err := io.ReadFull(c.br, b[:]); err != nil {
			return 0, nil, false, err
		}
		length = uint64(binary.BigEndian.Uint16(b[:]))
	case 127:
		var b [8]byte
		if _, err := io.ReadFull(c.br, b[:]); err != nil {
			return 0, nil, false, err
		}
		length = binary.BigEndian.Uint64(b[:])
	}
	if length > maxWSMessage {
		return 0, nil, false, fmt.Errorf("websocket frame too large: %d", length)
	}
	var mask [4]byte
	if masked {
		if _, err := io.ReadFull(c.br, mask[:]); err != nil {
			return 0, nil, false, err
		}
	}
	payload = make([]byte, length)
	if _, err := io.ReadFull(c.br, payload); err != nil {
		return 0, nil, false, err
	}
	if masked {
		for i := range payload {
			payload[i] ^= mask[i%4]
		}
	}
	return opcode, payload, fin, nil
}

func (c *wsConn) close() {
	c.closeOnce.Do(func() {
		c.wmu.Lock()
		_ = c.writeFrameLocked(0x8, nil)
		c.wmu.Unlock()
		c.conn.Close()
	})
}
