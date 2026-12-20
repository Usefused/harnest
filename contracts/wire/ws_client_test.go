// Minimal RFC 6455 WebSocket client built on Go stdlib so contracts adds no go.mod dependencies.
package wire

import (
	"bufio"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

// wsConn wraps a raw TCP connection speaking minimal RFC 6455 text frames.
type wsConn struct {
	conn net.Conn
	br   *bufio.Reader
}

// dialWS upgrades baseURL+path from http/https to a ws/wss WebSocket connection.
func dialWS(baseURL, path string) (*wsConn, error) {
	u, err := url.Parse(strings.TrimRight(baseURL, "/") + path)
	// Fail cleanly on malformed target URLs.
	if err != nil {
		return nil, err
	}
	host := u.Host
	// Ensure Dial has an explicit port for standard schemes.
	if !strings.Contains(host, ":") {
		host += ":80"
	}
	conn, err := net.DialTimeout("tcp", host, 5*time.Second)
	// Surface connection refusal before attempting the handshake.
	if err != nil {
		return nil, err
	}
	keyBytes := make([]byte, 16)
	_, _ = rand.Read(keyBytes)
	key := base64.StdEncoding.EncodeToString(keyBytes)
	req := fmt.Sprintf(
		"GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\nOrigin: %s\r\n\r\n",
		u.RequestURI(), u.Host, key, baseURL,
	)
	if _, err := conn.Write([]byte(req)); err != nil {
		_ = conn.Close()
		return nil, err
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	// Fail if the HTTP upgrade response cannot be parsed.
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	if err := validateWSHandshake(resp, key); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return &wsConn{conn: conn, br: br}, nil
}

// validateWSHandshake verifies HTTP 101 and the RFC 6455 Sec-WebSocket-Accept digest.
func validateWSHandshake(resp *http.Response, key string) error {
	// Require 101 Switching Protocols for a valid WebSocket upgrade.
	if resp.StatusCode != http.StatusSwitchingProtocols {
		return fmt.Errorf("websocket upgrade returned HTTP %d", resp.StatusCode)
	}
	sum := sha1.Sum([]byte(key + wsGUID))
	want := base64.StdEncoding.EncodeToString(sum[:])
	// Reject servers that omit or mismatch the handshake proof.
	if resp.Header.Get("Sec-WebSocket-Accept") != want {
		return errors.New("websocket handshake Sec-WebSocket-Accept mismatch")
	}
	return nil
}

// writeJSON sends a masked text frame containing the JSON-encoded value v.
func (c *wsConn) writeJSON(v any) error {
	payload, err := json.Marshal(v)
	// Abort if the outbound message cannot be encoded.
	if err != nil {
		return err
	}
	return c.writeFrame(0x1, payload)
}

// writeFrame sends a single masked RFC 6455 frame with the given opcode.
func (c *wsConn) writeFrame(opcode byte, payload []byte) error {
	var header []byte
	header = append(header, 0x80|opcode)
	n := len(payload)
	// Encode payload length according to RFC 6455 size tiers with the mask bit set.
	switch {
	case n < 126:
		header = append(header, 0x80|byte(n))
	case n <= 65535:
		header = append(header, 0x80|126, byte(n>>8), byte(n))
	default:
		var ext [8]byte
		binary.BigEndian.PutUint64(ext[:], uint64(n))
		header = append(header, 0x80|127)
		header = append(header, ext[:]...)
	}
	var mask [4]byte
	_, _ = rand.Read(mask[:])
	header = append(header, mask[:]...)
	masked := make([]byte, n)
	for i := range payload {
		masked[i] = payload[i] ^ mask[i%4]
	}
	if _, err := c.conn.Write(header); err != nil {
		return err
	}
	_, err := c.conn.Write(masked)
	return err
}

// readJSON reads the next text frame (answering pings) and decodes it as a JSON map.
func (c *wsConn) readJSON(timeout time.Duration) (map[string]any, error) {
	_ = c.conn.SetReadDeadline(time.Now().Add(timeout))
	for {
		opcode, payload, err := c.readFrame()
		// Propagate EOF, timeout, or framing errors to callers.
		if err != nil {
			return nil, err
		}
		// Respond to ping frames transparently and keep waiting for data.
		if opcode == 0x9 {
			_ = c.writeFrame(0xA, payload)
			continue
		}
		// Treat close frames as clean EOF.
		if opcode == 0x8 {
			return nil, io.EOF
		}
		// Ignore non-text control/binary frames while reading JSON messages.
		if opcode != 0x1 {
			continue
		}
		var out map[string]any
		if err := json.Unmarshal(payload, &out); err != nil {
			return nil, err
		}
		return out, nil
	}
}

// readFrame reads one unmasked RFC 6455 frame from the server.
func (c *wsConn) readFrame() (byte, []byte, error) {
	var hdr [2]byte
	if _, err := io.ReadFull(c.br, hdr[:]); err != nil {
		return 0, nil, err
	}
	opcode := hdr[0] & 0x0F
	length, err := c.readLength(hdr[1] & 0x7F)
	// Return early if extended length bytes failed to read.
	if err != nil {
		return 0, nil, err
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(c.br, payload); err != nil {
		return 0, nil, err
	}
	return opcode, payload, nil
}

// readLength decodes the 7-bit, 16-bit, or 64-bit RFC 6455 payload length.
func (c *wsConn) readLength(code byte) (uint64, error) {
	switch code {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(c.br, ext[:]); err != nil {
			return 0, err
		}
		return uint64(binary.BigEndian.Uint16(ext[:])), nil
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(c.br, ext[:]); err != nil {
			return 0, err
		}
		return binary.BigEndian.Uint64(ext[:]), nil
	default:
		return uint64(code), nil
	}
}

// close sends a close frame best-effort and closes the underlying TCP socket.
func (c *wsConn) close() {
	_ = c.writeFrame(0x8, nil)
	_ = c.conn.Close()
}
