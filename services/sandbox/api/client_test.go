package api

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/websocket"
)

func TestProcessCancelledBeforeStartDoesNotContactSandbox(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, "unexpected process request", http.StatusServiceUnavailable)
	}))
	defer server.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	stream, err := (&Client{URL: server.URL}).Process(ctx, "owned", Process{Command: []string{"fixture"}})
	if stream != nil {
		_ = stream.Close()
		t.Fatal("cancelled startup returned a process stream")
	}
	if !errors.Is(err, context.Canceled) || calls.Load() != 0 {
		t.Fatalf("cancelled startup reached the sandbox: calls=%d err=%v", calls.Load(), err)
	}
}

func TestProcessCancellationInterruptsHandshakeAndAcknowledgement(t *testing.T) {
	for _, phase := range []string{"upgrade", "acknowledgement"} {
		t.Run(phase, func(t *testing.T) {
			entered, release, completed := make(chan struct{}), make(chan struct{}), make(chan struct{})
			finish := sync.OnceFunc(func() { close(release) })
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if phase == "upgrade" {
					defer close(completed)
					close(entered)
					select {
					case <-release:
					case <-r.Context().Done():
					}
					http.Error(w, "upgrade stopped", http.StatusServiceUnavailable)
					return
				}
				websocket.Handler(func(ws *websocket.Conn) {
					defer ws.Close()
					defer close(completed)
					var input Process
					if err := websocket.JSON.Receive(ws, &input); err != nil {
						t.Error(err)
						return
					}
					close(entered)
					<-release
					_ = websocket.JSON.Send(ws, Failure{})
				}).ServeHTTP(w, r)
			}))
			defer server.Close()
			defer finish()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			returned := make(chan error, 1)
			go func() {
				stream, err := (&Client{URL: server.URL}).Process(ctx, "owned", Process{Command: []string{"fixture"}})
				if stream != nil {
					_ = stream.Close()
				}
				returned <- err
			}()
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				t.Fatal("startup never reached the controlled boundary")
			}
			cancel()
			select {
			case err := <-returned:
				if !errors.Is(err, context.Canceled) {
					t.Errorf("cancelled startup lost its context error: %v", err)
				}
			case <-time.After(time.Second):
				t.Error("cancelled startup remained blocked")
				finish()
				select {
				case <-returned:
				case <-time.After(3 * time.Second):
					t.Fatal("fixture could not release startup")
				}
			}
			finish()
			select {
			case <-completed:
			case <-time.After(3 * time.Second):
				t.Fatal("fixture handler did not retire")
			}
			if calls.Load() != 1 {
				t.Fatalf("startup replayed its process request: %d", calls.Load())
			}
		})
	}
}

func TestProcessLifetimeCancellationAndConcurrentCloseShareOneResult(t *testing.T) {
	closed := make(chan struct{})
	var calls atomic.Int32
	server := httptest.NewServer(websocket.Handler(func(ws *websocket.Conn) {
		defer ws.Close()
		defer close(closed)
		calls.Add(1)
		var input Process
		if err := websocket.JSON.Receive(ws, &input); err != nil {
			t.Error(err)
			return
		}
		if err := websocket.JSON.Send(ws, Failure{}); err != nil {
			t.Error(err)
			return
		}
		_, _ = io.Copy(io.Discard, ws)
	}))
	defer server.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream, err := (&Client{URL: server.URL}).Process(ctx, "owned", Process{Command: []string{"fixture"}})
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		t.Fatal("process lifetime cancellation did not close its transport")
	}
	results := make(chan error, 32)
	for range cap(results) {
		go func() { results <- stream.Close() }()
	}
	for range cap(results) {
		select {
		case err := <-results:
			if err != nil {
				t.Errorf("normal cancellation became a repeated-close failure: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("concurrent close did not finish")
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("process lifetime replayed startup: %d", calls.Load())
	}
}

func TestProcessRejectedAcknowledgementClosesTransportAndAllowsRecovery(t *testing.T) {
	for _, malformed := range []bool{false, true} {
		t.Run(map[bool]string{false: "rejected", true: "malformed"}[malformed], func(t *testing.T) {
			closed := []chan struct{}{make(chan struct{}), make(chan struct{})}
			var calls atomic.Int32
			server := httptest.NewServer(websocket.Handler(func(ws *websocket.Conn) {
				defer ws.Close()
				index := int(calls.Add(1)) - 1
				if index >= len(closed) {
					t.Error("startup was retried")
					return
				}
				defer close(closed[index])
				var input Process
				if err := websocket.JSON.Receive(ws, &input); err != nil {
					t.Error(err)
					return
				}
				var err error
				if index == 0 && malformed {
					err = websocket.Message.Send(ws, "{invalid")
				} else {
					response := Failure{}
					if index == 0 {
						response.Error = "process could not start"
					}
					err = websocket.JSON.Send(ws, response)
				}
				if err != nil {
					t.Error(err)
					return
				}
				_, _ = io.Copy(io.Discard, ws)
			}))
			defer server.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			client := &Client{URL: server.URL}
			failed, err := client.Process(ctx, "owned", Process{Command: []string{"fixture"}})
			if failed != nil || err == nil {
				if failed != nil {
					_ = failed.Close()
				}
				t.Fatalf("invalid acknowledgement succeeded: %v", err)
			}
			select {
			case <-closed[0]:
			case <-ctx.Done():
				t.Fatal("failed startup left its transport open")
			}
			healthy, err := client.Process(ctx, "peer", Process{Command: []string{"fixture"}})
			if err != nil {
				t.Fatal(err)
			}
			if err := healthy.Close(); err != nil {
				t.Fatal(err)
			}
			select {
			case <-closed[1]:
			case <-ctx.Done():
				t.Fatal("healthy process transport did not close")
			}
			if calls.Load() != 2 {
				t.Fatalf("startup replayed a command: %d", calls.Load())
			}
		})
	}
}

type stalledProcessConn struct {
	net.Conn
	writing chan struct{}
	writeMu sync.Mutex
	closes  atomic.Int32
	err     error
}

func (c *stalledProcessConn) Write(data []byte) (int, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	close(c.writing)
	return c.Conn.Write(data)
}

func (c *stalledProcessConn) Close() error {
	// Like WebSocket.Close, teardown waits for the current writer.
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	c.closes.Add(1)
	return errors.Join(c.Conn.Close(), c.err)
}

func TestStreamCloseUnblocksIOAndRetainsFailureForEveryCaller(t *testing.T) {
	conn, peer := net.Pipe()
	defer peer.Close()
	defer conn.Close()
	cleanupErr := errors.New("owned process transport cleanup failed")
	transport := &stalledProcessConn{Conn: conn, writing: make(chan struct{}), err: cleanupErr}
	stream := &stream{Conn: transport, stop: func() bool { return true }}
	read, written := make(chan error, 1), make(chan error, 1)
	go func() { _, err := stream.Read(make([]byte, 1)); read <- err }()
	go func() { _, err := stream.Write([]byte("blocked")); written <- err }()
	select {
	case <-transport.writing:
	case <-time.After(3 * time.Second):
		t.Fatal("fixture writer never entered the transport")
	}
	closed := make(chan error, 32)
	for range cap(closed) {
		go func() { closed <- stream.Close() }()
	}
	for range cap(closed) {
		select {
		case err := <-closed:
			if !errors.Is(err, cleanupErr) {
				t.Errorf("close lost the original cleanup failure: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("close waited for the unresponsive peer")
		}
	}
	for _, result := range []chan error{read, written} {
		select {
		case err := <-result:
			if err == nil {
				t.Fatal("closed process transport unexpectedly transferred data")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("process I/O did not stop with its transport")
		}
	}
	if transport.closes.Load() != 1 {
		t.Fatalf("owned transport closed more than once: %d", transport.closes.Load())
	}
}
