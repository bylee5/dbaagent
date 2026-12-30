package notify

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
	"unicode/utf8"
)

// A small WebSocket client (RFC 6455) for Slack Socket Mode: text messages, ping and close, no
// extensions. It dials out only.

const (
	wsText, wsBinary, wsClose, wsPing, wsPong = 1, 2, 8, 9, 10

	wsMaxMessage = 1 << 20 // Slack's envelopes are a few KiB
	wsPingEvery  = 30 * time.Second
	wsIdle       = 75 * time.Second // nothing read for this long (two of our pings): the link is dead
)

var errWSClosed = errors.New("closed by the server")

type wsConn struct {
	c    net.Conn
	r    *bufio.Reader
	wmu  sync.Mutex
	done chan struct{}
	once sync.Once
}

// dialWS opens rawURL: wss, or ws to this machine (tests). proxy picks an HTTP proxy as
// http.ProxyFromEnvironment does. Errors never hold the URL: its query is a ticket.
func dialWS(ctx context.Context, rawURL string, tc *tls.Config, proxy func(*http.Request) (*url.URL, error)) (*wsConn, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Hostname() == "" {
		return nil, errors.New("socket URL is not valid")
	}
	secure := u.Scheme == "wss"
	if ip := net.ParseIP(u.Hostname()); !secure && (u.Scheme != "ws" || ip == nil || !ip.IsLoopback()) {
		return nil, errors.New("socket URL is not wss")
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	addr := u.Host
	if u.Port() == "" {
		addr = net.JoinHostPort(u.Hostname(), map[bool]string{true: "443", false: "80"}[secure])
	}
	c, err := dialVia(ctx, addr, secure, proxy)
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			c.Close()
		}
	}()
	if secure {
		cfg := &tls.Config{}
		if tc != nil {
			cfg = tc.Clone()
		}
		cfg.ServerName, cfg.NextProtos = u.Hostname(), []string{"http/1.1"}
		if cfg.MinVersion < tls.VersionTLS12 {
			cfg.MinVersion = tls.VersionTLS12
		}
		t := tls.Client(c, cfg)
		if err := t.HandshakeContext(ctx); err != nil {
			return nil, fmt.Errorf("TLS to %s: %w", addr, err)
		}
		c = t
	}
	if d, has := ctx.Deadline(); has {
		_ = c.SetDeadline(d)
	}
	nonce := make([]byte, 16)
	_, _ = rand.Read(nonce)
	key := base64.StdEncoding.EncodeToString(nonce)
	if _, err := fmt.Fprintf(c, "GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n\r\n",
		u.RequestURI(), u.Host, key); err != nil {
		return nil, err
	}
	r := bufio.NewReader(c)
	resp, err := http.ReadResponse(r, &http.Request{Method: http.MethodGet})
	if err != nil {
		return nil, fmt.Errorf("upgrade: %w", err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		return nil, fmt.Errorf("upgrade: %s answered %d", u.Hostname(), resp.StatusCode)
	}
	if !strings.EqualFold(resp.Header.Get("Upgrade"), "websocket") || resp.Header.Get("Sec-WebSocket-Accept") != wsAccept(key) {
		return nil, errors.New("upgrade: not a WebSocket answer")
	}
	_ = c.SetDeadline(time.Time{})
	ok = true
	return &wsConn{c: c, r: r, done: make(chan struct{})}, nil
}

func wsAccept(key string) string {
	h := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11")) // fixed by RFC 6455
	return base64.StdEncoding.EncodeToString(h[:])
}

// dialVia connects to addr, through the environment's HTTP proxy (CONNECT) when there is one.
func dialVia(ctx context.Context, addr string, secure bool, proxy func(*http.Request) (*url.URL, error)) (net.Conn, error) {
	scheme := map[bool]string{true: "https", false: "http"}[secure]
	var p *url.URL
	if proxy != nil {
		var err error
		if p, err = proxy(&http.Request{URL: &url.URL{Scheme: scheme, Host: addr}}); err != nil {
			return nil, errors.New("proxy setting is not valid")
		}
	}
	d := &net.Dialer{Timeout: 10 * time.Second}
	if p == nil {
		return d.DialContext(ctx, "tcp", addr)
	}
	if p.Scheme != "http" {
		return nil, fmt.Errorf("proxy scheme %q is not supported (http)", p.Scheme)
	}
	host := p.Host
	if p.Port() == "" {
		host = net.JoinHostPort(p.Hostname(), "80")
	}
	c, err := d.DialContext(ctx, "tcp", host)
	if err != nil {
		return nil, fmt.Errorf("proxy: %w", err)
	}
	if t, has := ctx.Deadline(); has {
		_ = c.SetDeadline(t)
	}
	auth := ""
	if p.User != nil {
		pw, _ := p.User.Password()
		auth = "Proxy-Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(p.User.Username()+":"+pw)) + "\r\n"
	}
	if _, err := fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n%s\r\n", addr, addr, auth); err != nil {
		c.Close()
		return nil, fmt.Errorf("proxy: %w", err)
	}
	// the far side stays silent until we speak, so nothing past the answer is buffered here
	resp, err := http.ReadResponse(bufio.NewReader(c), &http.Request{Method: http.MethodConnect})
	if err != nil {
		c.Close()
		return nil, fmt.Errorf("proxy: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		c.Close()
		return nil, fmt.Errorf("proxy answered %d", resp.StatusCode)
	}
	return c, nil
}

// keepAlive pings until the connection is closed, and closes it when ctx ends.
func (w *wsConn) keepAlive(ctx context.Context) {
	defer w.Close()
	t := time.NewTicker(wsPingEvery)
	defer t.Stop()
	for {
		select {
		case <-w.done:
			return
		case <-ctx.Done():
			return
		case <-t.C:
			if w.write(wsPing, nil) != nil {
				return
			}
		}
	}
}

// Close says goodbye and closes the connection.
func (w *wsConn) Close() {
	w.once.Do(func() {
		close(w.done)
		_ = w.write(wsClose, []byte{0x03, 0xE8}) // 1000, normal
		w.c.Close()
	})
}

// write sends one whole frame, masked as a client must.
func (w *wsConn) write(op byte, b []byte) error {
	f := make([]byte, 0, len(b)+14)
	f = append(f, 0x80|op)
	switch n := len(b); {
	case n < 126:
		f = append(f, 0x80|byte(n))
	case n < 1<<16:
		f = binary.BigEndian.AppendUint16(append(f, 0x80|126), uint16(n))
	default:
		f = binary.BigEndian.AppendUint64(append(f, 0x80|127), uint64(n))
	}
	var mask [4]byte
	_, _ = rand.Read(mask[:])
	f = append(f, mask[:]...)
	for i, x := range b {
		f = append(f, x^mask[i%4])
	}
	w.wmu.Lock()
	defer w.wmu.Unlock()
	_ = w.c.SetWriteDeadline(time.Now().Add(5 * time.Second))
	_, err := w.c.Write(f)
	return err
}

// WriteText sends one text message.
func (w *wsConn) WriteText(b []byte) error { return w.write(wsText, b) }

// ReadText returns the next text message, answering pings on the way.
func (w *wsConn) ReadText() ([]byte, error) {
	var msg []byte
	started := false
	for {
		_ = w.c.SetReadDeadline(time.Now().Add(wsIdle))
		var h [2]byte
		if _, err := io.ReadFull(w.r, h[:]); err != nil {
			return nil, err
		}
		fin, op, n := h[0]&0x80 != 0, h[0]&0x0F, uint64(h[1]&0x7F)
		if h[0]&0x70 != 0 || h[1]&0x80 != 0 {
			return nil, errors.New("bad frame: reserved bits or a masked server frame")
		}
		switch n {
		case 126:
			var x [2]byte
			if _, err := io.ReadFull(w.r, x[:]); err != nil {
				return nil, err
			}
			n = uint64(binary.BigEndian.Uint16(x[:]))
		case 127:
			var x [8]byte
			if _, err := io.ReadFull(w.r, x[:]); err != nil {
				return nil, err
			}
			n = binary.BigEndian.Uint64(x[:])
		}
		if op >= wsClose && (n > 125 || !fin) {
			return nil, errors.New("bad control frame")
		}
		if n > wsMaxMessage || uint64(len(msg))+n > wsMaxMessage {
			return nil, errors.New("message too large")
		}
		b := make([]byte, n)
		if _, err := io.ReadFull(w.r, b); err != nil {
			return nil, err
		}
		switch op {
		case wsPing:
			if err := w.write(wsPong, b); err != nil {
				return nil, err
			}
			continue
		case wsPong:
			continue
		case wsClose:
			return nil, errWSClosed
		case wsText:
			if started {
				return nil, errors.New("bad frame: a new message inside another")
			}
			started = true
		case 0:
			if !started {
				return nil, errors.New("bad frame: a continuation of nothing")
			}
		default:
			return nil, fmt.Errorf("unexpected frame type %d", op)
		}
		if msg = append(msg, b...); fin {
			if !utf8.Valid(msg) {
				return nil, errors.New("message is not UTF-8")
			}
			return msg, nil
		}
	}
}
