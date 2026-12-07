package brain

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"github.com/aexhq/brain/services/brain/internal/config"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDistributedBodyDeadlinePreservesUpgradedConnections(t *testing.T) {
	t.Setenv("TEST_SERVICE_TOKEN", strings.Repeat("x", 32))
	streamRelease := make(chan struct{})
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/executors/stream" {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, ": ready\n\n")
			if err := http.NewResponseController(w).Flush(); err != nil {
				t.Error(err)
				return
			}
			select {
			case <-streamRelease:
				_, _ = io.WriteString(w, "data: still-live\n\n")
			case <-r.Context().Done():
			}
			return
		}
		if r.Header.Get("Upgrade") != "fixture" {
			http.Error(w, "unexpected dependency request", http.StatusServiceUnavailable)
			return
		}
		conn, buffered, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		_, _ = buffered.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: fixture\r\n\r\n")
		if err := buffered.Flush(); err != nil {
			t.Error(err)
			return
		}
		_, _ = io.Copy(conn, buffered)
	}))
	defer backend.Close()
	cfg := DefaultConfig()
	cfg.Services = &config.Services{Storage: backend.URL, Tools: backend.URL, Sandbox: backend.URL, TokenEnv: "TEST_SERVICE_TOKEN", Owner: "brain", Epoch: 1}
	cfg.Harnesses = map[string]ProcessConfig{"pi": {}}
	server, err := New(context.Background(), Options{Config: cfg, Authenticate: func(*http.Request) (Grant, bool) {
		return Grant{Tenant: "test", Manage: true}, true
	}})
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- server.http.Serve(listener) }()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := server.Shutdown(ctx); err != nil {
			t.Error(err)
		}
		if err := <-served; !errors.Is(err, http.ErrServerClosed) {
			t.Error(err)
		}
	}()
	upgraded, err := net.DialTimeout("tcp", listener.Addr().String(), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer upgraded.Close()
	_ = upgraded.SetDeadline(time.Now().Add(40 * time.Second))
	_, err = fmt.Fprint(upgraded, "GET /executors/held HTTP/1.1\r\nHost: fixture\r\nConnection: Upgrade\r\nUpgrade: fixture\r\n\r\n")
	if err != nil {
		t.Fatal(err)
	}
	echo := bufio.NewReader(upgraded)
	response, err := http.ReadResponse(echo, &http.Request{Method: http.MethodGet})
	if err != nil || response.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("proxy upgrade failed: %v %v", response, err)
	}
	stream, err := (&http.Client{Timeout: 40 * time.Second}).Get("http://" + listener.Addr().String() + "/executors/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Body.Close()
	if stream.StatusCode != http.StatusOK {
		t.Fatalf("proxy stream failed: %d", stream.StatusCode)
	}
	stalled, err := net.DialTimeout("tcp", listener.Addr().String(), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer stalled.Close()
	_ = stalled.SetDeadline(time.Now().Add(35 * time.Second))
	_, err = fmt.Fprint(stalled, "POST /sessions HTTP/1.1\r\nHost: fixture\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n{")
	if err != nil {
		t.Fatal(err)
	}
	response, err = http.ReadResponse(bufio.NewReader(stalled), &http.Request{Method: http.MethodPost})
	if err != nil {
		t.Fatalf("incomplete body outlived the existing 30-second Brain read policy: %v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusBadRequest {
		t.Fatalf("unexpected incomplete-body status: %d", response.StatusCode)
	}
	_ = upgraded.SetDeadline(time.Now().Add(5 * time.Second))
	const message = "connection retained"
	if _, err := io.WriteString(upgraded, message); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len(message))
	if _, err := io.ReadFull(echo, got); err != nil || string(got) != message {
		t.Fatalf("body policy terminated a long-lived upgraded connection: %q %v", got, err)
	}
	close(streamRelease)
	data, err := io.ReadAll(io.LimitReader(stream.Body, 64))
	if err != nil || !strings.Contains(string(data), "data: still-live\n\n") {
		t.Fatalf("body policy terminated a long-lived event stream: %q %v", data, err)
	}
}

func TestDistributedStartupDoesNotOwnOrCleanLocalStorage(t *testing.T) {
	t.Setenv("TEST_SERVICE_TOKEN", strings.Repeat("x", 32))
	cfg := DefaultConfig()
	cfg.Services = &config.Services{Storage: "http://127.0.0.1:1", Tools: "http://127.0.0.1:2", Sandbox: "http://127.0.0.1:3", TokenEnv: "TEST_SERVICE_TOKEN", Owner: "brain", Epoch: 1}
	cfg.Harnesses = map[string]ProcessConfig{"pi": {}}
	dir := t.TempDir()
	working := filepath.Join(dir, "work")
	if err := os.Mkdir(working, 0700); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(working, "another-owner")
	if err := os.WriteFile(sentinel, []byte("retained"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, root := range []string{dir, dir, "", filepath.Join(dir, "absent")} {
		cfg.DataDir = root
		s, err := New(context.Background(), Options{Config: cfg, Authenticate: func(*http.Request) (Grant, bool) { return Grant{Tenant: "test", Manage: true}, true }})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Shutdown(context.Background())
	}
	data, err := os.ReadFile(sentinel)
	if err != nil || string(data) != "retained" {
		t.Fatalf("Brain changed another owner's files: %q %v", data, err)
	}
	for _, name := range []string{"owner.lock", "absent"} {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Fatalf("Brain created storage %s: %v", name, err)
		}
	}
}
