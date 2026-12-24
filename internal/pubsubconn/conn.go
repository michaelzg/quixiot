// Package pubsubconn carries pubsub frames between a device and the server
// over TCP, for the h2 and h1 transports. The frames are the same wire.Frame
// values the QUIC transport sends.
//
// h2: one full-duplex HTTP/2 stream (POST /pubsub) on the device's single
// TCP connection, the one its polls and uploads use. Frames are length
// prefixed exactly as on the QUIC control stream (wire.WriteStreamFrame).
// RFC 8441 (WebSocket over HTTP/2) would be the standard way to do this, but
// Go 1.26's net/http only half supports it: its server accepts extended
// CONNECT when GODEBUG=http2xconnect=1 is set (golang/go#71128), and its
// client refuses to send the :protocol pseudo-header at all. A plain
// full-duplex stream gives the same thing on the wire for this comparison:
// pubsub bytes interleaved with polls and uploads on one TCP connection.
//
// h1: a WebSocket (RFC 6455) on a TCP connection of its own, opened with an
// HTTP/1.1 Upgrade by github.com/coder/websocket. Each frame is one binary
// message.
package pubsubconn

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"

	"github.com/coder/websocket"
	"github.com/quic-go/quic-go/quicvarint"

	"quixiot/internal/wire"
)

// Subprotocol names the pubsub protocol in Sec-WebSocket-Protocol and in the
// h2 stream's Content-Type.
const Subprotocol = "quixiot-pubsub-v1"

const contentType = "application/x-" + Subprotocol

// maxMessageBytes bounds one WebSocket message. Pubsub frames are a few
// hundred bytes; anything near this is a broken peer.
const maxMessageBytes = 1 << 20

// Conn carries pubsub frames in order in both directions.
type Conn interface {
	// ReadFrame returns the next frame. io.EOF means the peer closed cleanly.
	ReadFrame(ctx context.Context) (wire.Frame, error)
	// WriteFrame sends one frame. Concurrent writes are serialized.
	WriteFrame(ctx context.Context, f wire.Frame) error
	// WriteStreamFrame sends one frame that wire.AppendStreamFrame encoded.
	// It only reads framed, so one buffer can go to many Conns.
	WriteStreamFrame(ctx context.Context, framed []byte) error
	Close() error
}

// ---------------------------------------------------------------- HTTP/2

// DialH2 opens the pubsub stream as one request on client, which must be the
// device's HTTP/2 client so the stream shares the TCP connection its polls
// and uploads use. ctx bounds only the setup; the stream lives until Close.
func DialH2(ctx context.Context, rawURL string, client *http.Client, hdr http.Header) (Conn, error) {
	streamCtx, cancel := context.WithCancel(context.Background())
	stop := context.AfterFunc(ctx, cancel)
	pr, pw := io.Pipe()
	req, err := http.NewRequestWithContext(streamCtx, http.MethodPost, rawURL, pr)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("pubsubconn: build POST %s: %w", rawURL, err)
	}
	for k, v := range hdr {
		req.Header[k] = v
	}
	req.Header.Set("Content-Type", contentType)
	req.ContentLength = -1

	resp, err := client.Do(req)
	stopped := stop()
	if err != nil {
		cancel()
		_ = pw.Close()
		if !stopped && ctx.Err() != nil {
			err = errors.Join(ctx.Err(), err)
		}
		return nil, fmt.Errorf("pubsubconn: open h2 stream %s: %w", rawURL, err)
	}
	if resp.StatusCode != http.StatusOK || resp.ProtoMajor != 2 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<10))
		resp.Body.Close()
		cancel()
		_ = pw.Close()
		return nil, fmt.Errorf("pubsubconn: open h2 stream %s: %s over %s: %s", rawURL, resp.Status, resp.Proto, strings.TrimSpace(string(body)))
	}
	return &streamConn{
		r: bufio.NewReader(resp.Body),
		w: pw,
		closeFn: func() error {
			_ = pw.Close()
			err := resp.Body.Close()
			cancel()
			return err
		},
	}, nil
}

// IsH2Stream reports whether r opens an h2 pubsub stream.
func IsH2Stream(r *http.Request) bool {
	return r.ProtoMajor == 2 && r.Method == http.MethodPost && r.Header.Get("Content-Type") == contentType
}

// AcceptH2 answers an h2 pubsub stream. The handler must not return until it
// is done with the Conn: returning ends the stream.
func AcceptH2(w http.ResponseWriter, r *http.Request) (Conn, error) {
	if !IsH2Stream(r) {
		http.Error(w, "expected an HTTP/2 POST of "+contentType, http.StatusBadRequest)
		return nil, fmt.Errorf("pubsubconn: %s %s over %s is not an h2 pubsub stream", r.Method, r.URL.Path, r.Proto)
	}
	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(http.StatusOK)
	if err := rc.Flush(); err != nil {
		return nil, fmt.Errorf("pubsubconn: flush stream headers: %w", err)
	}
	return &streamConn{
		r:       bufio.NewReader(r.Body),
		w:       flushWriter{w, rc},
		closeFn: r.Body.Close,
	}, nil
}

type flushWriter struct {
	w  io.Writer
	rc *http.ResponseController
}

func (f flushWriter) Write(p []byte) (int, error) {
	n, err := f.w.Write(p)
	if err != nil {
		return n, err
	}
	return n, f.rc.Flush()
}

type streamConn struct {
	r       *bufio.Reader
	w       io.Writer
	closeFn func() error

	readMu    sync.Mutex
	writeMu   sync.Mutex
	closeOnce sync.Once
	closeErr  error
}

func (c *streamConn) ReadFrame(ctx context.Context) (wire.Frame, error) {
	c.readMu.Lock()
	defer c.readMu.Unlock()
	// The stream has no read deadline, so ctx ends a read by closing it.
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	defer stop()
	f, err := wire.ReadStreamFrame(c.r)
	if err != nil && ctx.Err() != nil {
		return wire.Frame{}, ctx.Err()
	}
	return f, err
}

func (c *streamConn) WriteFrame(ctx context.Context, f wire.Frame) error {
	framed, err := wire.AppendStreamFrame(nil, f)
	if err != nil {
		return err
	}
	return c.WriteStreamFrame(ctx, framed)
}

func (c *streamConn) WriteStreamFrame(ctx context.Context, framed []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// One Write per frame, so a frame goes out whole and frames never interleave.
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_, err := c.w.Write(framed)
	return err
}

func (c *streamConn) Close() error {
	c.closeOnce.Do(func() { c.closeErr = c.closeFn() })
	return c.closeErr
}

// ---------------------------------------------------------------- HTTP/1.1

// DialH1 opens a WebSocket with an HTTP/1.1 Upgrade through client, which
// should be the pubsub connection's own HTTP/1.1-only client.
func DialH1(ctx context.Context, rawURL string, client *http.Client, hdr http.Header) (Conn, error) {
	c, resp, err := websocket.Dial(ctx, rawURL, &websocket.DialOptions{
		HTTPClient:   client,
		HTTPHeader:   hdr,
		Subprotocols: []string{Subprotocol},
	})
	if err != nil {
		if resp != nil {
			return nil, fmt.Errorf("pubsubconn: websocket %s: %s: %w", rawURL, resp.Status, err)
		}
		return nil, fmt.Errorf("pubsubconn: websocket %s: %w", rawURL, err)
	}
	c.SetReadLimit(maxMessageBytes)
	return wsConn{c}, nil
}

// IsUpgrade reports whether r asks for an HTTP/1.1 WebSocket upgrade.
func IsUpgrade(r *http.Request) bool {
	return r.ProtoMajor == 1 && headerHasToken(r.Header, "Connection", "upgrade") &&
		headerHasToken(r.Header, "Upgrade", "websocket")
}

// AcceptH1 completes an HTTP/1.1 WebSocket upgrade.
func AcceptH1(w http.ResponseWriter, r *http.Request) (Conn, error) {
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{Subprotocol}})
	if err != nil {
		return nil, err
	}
	c.SetReadLimit(maxMessageBytes)
	return wsConn{c}, nil
}

type wsConn struct{ c *websocket.Conn }

func (c wsConn) ReadFrame(ctx context.Context) (wire.Frame, error) {
	for {
		typ, data, err := c.c.Read(ctx)
		if err != nil {
			if s := websocket.CloseStatus(err); s == websocket.StatusNormalClosure || s == websocket.StatusGoingAway {
				return wire.Frame{}, io.EOF
			}
			return wire.Frame{}, err
		}
		if typ == websocket.MessageBinary {
			return wire.Decode(data)
		}
	}
}

func (c wsConn) WriteFrame(ctx context.Context, f wire.Frame) error {
	data, err := wire.Encode(f)
	if err != nil {
		return err
	}
	return c.c.Write(ctx, websocket.MessageBinary, data)
}

// WriteStreamFrame leaves the length prefix out: a WebSocket message carries
// its own length.
func (c wsConn) WriteStreamFrame(ctx context.Context, framed []byte) error {
	_, n, err := quicvarint.Parse(framed)
	if err != nil {
		return fmt.Errorf("pubsubconn: parse frame length: %w", err)
	}
	return c.c.Write(ctx, websocket.MessageBinary, framed[n:])
}

func (c wsConn) Close() error { return c.c.Close(websocket.StatusNormalClosure, "") }

func headerHasToken(h http.Header, key, token string) bool {
	for _, v := range h.Values(key) {
		for _, t := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(t), token) {
				return true
			}
		}
	}
	return false
}
