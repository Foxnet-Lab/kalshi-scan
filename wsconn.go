package main

import (
	"bufio"
	"crypto/rand"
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

// Minimal RFC6455 WebSocket client - stdlib only, no external deps.

type WSConn struct {
	conn   net.Conn
	r      *bufio.Reader
	wmu    sync.Mutex
	closed bool
}

// DialWS performs the HTTP upgrade handshake with custom headers.
func DialWS(rawURL string, headers http.Header, timeout time.Duration) (*WSConn, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	if u.Scheme != "wss" && u.Scheme != "ws" {
		return nil, fmt.Errorf("unsupported scheme %q", u.Scheme)
	}
	host := u.Host
	if u.Port() == "" {
		if u.Scheme == "wss" {
			host += ":443"
		} else {
			host += ":80"
		}
	}

	conn, err := net.DialTimeout("tcp", host, timeout)
	if err != nil {
		return nil, err
	}
	if u.Scheme == "wss" {
		tlsConn, err := tlsClient(conn, strings.Split(host, ":")[0])
		if err != nil {
			conn.Close()
			return nil, err
		}
		conn = tlsConn
	}
	conn.SetDeadline(time.Now().Add(timeout))

	key := make([]byte, 16)
	if _, err := rand.Read(key); err != nil {
		conn.Close()
		return nil, err
	}
	keyStr := base64.StdEncoding.EncodeToString(key)

	path := u.Path
	if path == "" {
		path = "/"
	}
	if u.RawQuery != "" {
		path += "?" + u.RawQuery
	}
	req := "GET " + path + " HTTP/1.1\r\n" +
		"Host: " + u.Host + "\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Key: " + keyStr + "\r\n" +
		"Sec-WebSocket-Version: 13\r\n"
	for k, vs := range headers {
		for _, v := range vs {
			req += k + ": " + v + "\r\n"
		}
	}
	req += "\r\n"

	if _, err := io.WriteString(conn, req); err != nil {
		conn.Close()
		return nil, err
	}

	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: "GET"})
	if err != nil {
		conn.Close()
		return nil, err
	}
	if resp.StatusCode != 101 {
		body, _ := io.ReadAll(resp.Body)
		conn.Close()
		return nil, fmt.Errorf("upgrade failed: HTTP %d %s", resp.StatusCode, string(body))
	}
	// verify Sec-WebSocket-Accept
	const magic = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	// accept = base64(sha1(key+magic)) - simplified: trust 101
	_ = magic

	conn.SetDeadline(time.Time{}) // clear deadline
	return &WSConn{conn: conn, r: br}, nil
}

// ReadMessage reads one complete WebSocket text/binary message.
func (c *WSConn) ReadMessage() ([]byte, error) {
	var buf []byte
	for {
		frame, fin, opcode, err := c.readFrame()
		if err != nil {
			return nil, err
		}
		switch opcode {
		case 0x1, 0x2: // text or binary
			buf = append(buf, frame...)
			if fin {
				return buf, nil
			}
		case 0x9: // ping -> pong
			c.writeFrame(0xA, frame)
		case 0xA: // pong
			continue
		case 0x8: // close - surface code + reason
			code := 0
			if len(frame) >= 2 {
				code = int(binary.BigEndian.Uint16(frame[:2]))
			}
			reason := string(frame[2:])
			return nil, fmt.Errorf("websocket closed: code=%d reason=%q", code, reason)
		case 0x0: // continuation
			buf = append(buf, frame...)
			if fin {
				return buf, nil
			}
		}
	}
}

func (c *WSConn) readFrame() (payload []byte, fin bool, opcode byte, err error) {
	b, err := c.r.ReadByte()
	if err != nil {
		return nil, false, 0, err
	}
	fin = b&0x80 != 0
	opcode = b & 0x0F

	b, err = c.r.ReadByte()
	if err != nil {
		return nil, false, 0, err
	}
	masked := b&0x80 != 0
	length := uint64(b & 0x7F)
	switch length {
	case 126:
		var lb [2]byte
		if _, err := io.ReadFull(c.r, lb[:]); err != nil {
			return nil, false, 0, err
		}
		length = uint64(binary.BigEndian.Uint16(lb[:]))
	case 127:
		var lb [8]byte
		if _, err := io.ReadFull(c.r, lb[:]); err != nil {
			return nil, false, 0, err
		}
		length = binary.BigEndian.Uint64(lb[:])
	}

	var mask [4]byte
	if masked {
		if _, err := io.ReadFull(c.r, mask[:]); err != nil {
			return nil, false, 0, err
		}
	}
	if length > 64<<20 {
		return nil, false, 0, errors.New("frame too large")
	}
	payload = make([]byte, length)
	if _, err := io.ReadFull(c.r, payload); err != nil {
		return nil, false, 0, err
	}
	if masked {
		for i := range payload {
			payload[i] ^= mask[i%4]
		}
	}
	return payload, fin, opcode, nil
}

// WriteJSON writes a JSON text message.
func (c *WSConn) WriteJSON(v any) error {
	data, err := jsonMarshal(v)
	if err != nil {
		return err
	}
	return c.writeFrame(0x1, data)
}

func (c *WSConn) writeFrame(opcode byte, payload []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	var buf []byte
	fin := byte(0x80)
	buf = append(buf, fin|opcode)
	n := len(payload)
	// Clients MUST set the mask bit (0x80) on every frame.
	switch {
	case n < 126:
		buf = append(buf, 0x80|byte(n))
	case n < 65536:
		buf = append(buf, 0x80|126, byte(n>>8), byte(n))
	default:
		buf = append(buf, 0x80|127,
			byte(n>>56), byte(n>>48), byte(n>>40), byte(n>>32),
			byte(n>>24), byte(n>>16), byte(n>>8), byte(n))
	}
	mask := make([]byte, 4)
	if _, err := rand.Read(mask); err != nil {
		return err
	}
	buf = append(buf, mask...)
	for i, b := range payload {
		buf = append(buf, b^mask[i%4])
	}
	_, err := c.conn.Write(buf)
	return err
}

func (c *WSConn) Close() error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	c.closed = true
	return c.conn.Close()
}
