package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"golang.org/x/net/websocket"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

type Client struct {
	URL, Token string
	HTTP       *http.Client
}

func (c *Client) request(ctx context.Context, method, path string, body io.Reader) (*http.Response, error) {
	r, e := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.URL, "/")+path, body)
	if e != nil {
		return nil, e
	}
	r.Header.Set("Authorization", "Bearer "+c.Token)
	otel.GetTextMapPropagator().Inject(ctx, propagation.HeaderCarrier(r.Header))
	h := c.HTTP
	if h == nil {
		h = &http.Client{Timeout: 60 * time.Second}
	}
	response, e := h.Do(r)
	if e != nil {
		return nil, e
	}
	if response.StatusCode >= 300 {
		defer response.Body.Close()
		var v Failure
		_ = json.NewDecoder(io.LimitReader(response.Body, 4096)).Decode(&v)
		if v.Error == "" {
			v.Error = "sandbox request failed"
		}
		return nil, errors.New(v.Error)
	}
	return response, nil
}
func (c *Client) Create(ctx context.Context, input Create) (Environment, error) {
	var out Environment
	b, e := json.Marshal(input)
	if e != nil {
		return out, e
	}
	r, e := c.request(ctx, "POST", "/environments", bytes.NewReader(b))
	if e != nil {
		return out, e
	}
	defer r.Body.Close()
	e = json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&out)
	return out, e
}
func (c *Client) Remove(ctx context.Context, id string) error {
	r, e := c.request(ctx, "DELETE", "/environments/"+id, nil)
	if e == nil {
		r.Body.Close()
	}
	return e
}
func (c *Client) Import(ctx context.Context, id string, tar io.Reader) error {
	r, e := c.request(ctx, "PUT", "/environments/"+id+"/files", tar)
	if e == nil {
		r.Body.Close()
	}
	return e
}
func (c *Client) Export(ctx context.Context, id string, w io.Writer, limit int64) error {
	r, e := c.request(ctx, "GET", "/environments/"+id+"/files", nil)
	if e != nil {
		return e
	}
	defer r.Body.Close()
	n, e := io.Copy(w, io.LimitReader(r.Body, limit+1))
	if e == nil && n > limit {
		e = errors.New("sandbox export exceeds limit")
	}
	return e
}
func (c *Client) Process(ctx context.Context, id string, input Process) (result io.ReadWriteCloser, err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	u := strings.TrimRight(c.URL, "/")
	wsURL := strings.Replace(strings.Replace(u, "https://", "wss://", 1), "http://", "ws://", 1) + "/environments/" + id + "/process"
	cfg, e := websocket.NewConfig(wsURL, u)
	if e != nil {
		return nil, e
	}
	cfg.Header.Set("Authorization", "Bearer "+c.Token)
	otel.GetTextMapPropagator().Inject(ctx, propagation.HeaderCarrier(cfg.Header))
	cfg.Dialer = &net.Dialer{Timeout: 10 * time.Second}
	ws, e := cfg.DialContext(ctx)
	if e != nil {
		return nil, errors.Join(ctx.Err(), e)
	}
	ws.MaxPayloadBytes = 4 << 20
	s := &stream{Conn: ws}
	s.stop = context.AfterFunc(ctx, func() { _ = s.close() })
	defer func() {
		if result == nil {
			err = errors.Join(err, s.Close())
		}
	}()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if e = websocket.JSON.Send(ws, input); e != nil {
		return nil, errors.Join(ctx.Err(), e)
	}
	var response Failure
	if e = websocket.JSON.Receive(ws, &response); e != nil {
		return nil, errors.Join(ctx.Err(), e)
	}
	if response.Error != "" {
		return nil, errors.New(response.Error)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return s, nil
}

type stream struct {
	net.Conn
	stop func() bool
	once sync.Once
	err  error
}

func (s *stream) close() error {
	s.once.Do(func() {
		// WebSocket.Close writes a close frame under the writer lock. Expire
		// pending I/O first so an unresponsive peer cannot prevent teardown.
		deadlineErr := s.Conn.SetDeadline(time.Now())
		closeErr := s.Conn.Close()
		// The expired deadline can reject the optional close frame.
		if errors.Is(closeErr, os.ErrDeadlineExceeded) {
			closeErr = nil
		}
		s.err = errors.Join(deadlineErr, closeErr)
	})
	return s.err
}

func (s *stream) Close() error { s.stop(); return s.close() }
