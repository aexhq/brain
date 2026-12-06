package pi

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aexhq/brain/runtimes/host"
	core "github.com/aexhq/brain/services/brain/api"
	"github.com/aexhq/brain/services/sandbox/api"
)

type failedStreamClose struct {
	io.ReadWriteCloser
	err    error
	closes atomic.Int32
}

func (s *failedStreamClose) Close() error {
	s.closes.Add(1)
	return errors.Join(s.ReadWriteCloser.Close(), s.err)
}

func TestConnectionCloseInterruptsIOAndRetainsBothCleanupFailures(t *testing.T) {
	cleaning, release := make(chan struct{}), make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	var removes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete || r.URL.Path != "/environments/owned" {
			t.Errorf("unexpected cleanup request: %s %s", r.Method, r.URL.Path)
		}
		removes.Add(1)
		close(cleaning)
		<-release
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"error":"environment cleanup failed"}`)
	}))
	t.Cleanup(server.Close)
	t.Cleanup(finish)
	owned, peer := net.Pipe()
	defer peer.Close()
	transportErr := errors.New("process stream cleanup failed")
	stream := &failedStreamClose{ReadWriteCloser: owned, err: transportErr}
	c := &connection{ReadWriteCloser: stream, client: &api.Client{URL: server.URL}, id: "owned"}
	read, write := make(chan error, 1), make(chan error, 1)
	go func() { _, err := peer.Read(make([]byte, 1)); read <- err }()
	go func() { _, err := peer.Write([]byte{1}); write <- err }()
	closed := make(chan error, 1)
	go func() { closed <- c.Close() }()
	select {
	case <-cleaning:
	case <-time.After(time.Second):
		t.Fatal("environment cleanup did not start")
	}
	for _, pending := range []chan error{read, write} {
		select {
		case err := <-pending:
			if err == nil {
				t.Fatal("closed process stream unexpectedly transferred data")
			}
		case <-time.After(time.Second):
			t.Fatal("process I/O waited for environment cleanup")
		}
	}
	select {
	case <-closed:
		t.Fatal("close did not wait for its owned cleanup result")
	default:
	}
	finish()
	select {
	case err := <-closed:
		if !errors.Is(err, transportErr) || !strings.Contains(err.Error(), "environment cleanup failed") {
			t.Fatalf("close lost a transport or environment failure: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("close did not finish")
	}
	if err := c.Close(); !errors.Is(err, transportErr) || !strings.Contains(err.Error(), "environment cleanup failed") {
		t.Fatalf("repeated close lost the cleanup result: %v", err)
	}
	if stream.closes.Load() != 1 || removes.Load() != 1 {
		t.Fatal("close repeated owned cleanup")
	}
}

type failedNativeImport struct{ err error }

func (s failedNativeImport) ReadNative(context.Context, string, io.Writer) error { return s.err }
func (failedNativeImport) CaptureNative(context.Context, string, []core.NativeFile, io.Reader) error {
	return nil
}

func TestFailedLaunchReportsCleanupFailureAndLeavesEnvironmentRetryable(t *testing.T) {
	var creates, removes atomic.Int32
	var recovered, present atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/environments":
			creates.Add(1)
			present.Store(true)
			_, _ = io.WriteString(w, `{"id":"owned"}`)
		case r.Method == http.MethodPut && r.URL.Path == "/environments/owned/files":
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"error":"import failed"}`)
		case r.Method == http.MethodDelete && r.URL.Path == "/environments/owned":
			removes.Add(1)
			if !recovered.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = io.WriteString(w, `{"error":"environment cleanup failed"}`)
				return
			}
			present.Store(false)
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected launch request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	client := &api.Client{URL: server.URL}
	primary := errors.New("native state unavailable")
	f := Factory(client, failedNativeImport{err: primary}, 1024)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	connection, err := f.Launch(ctx, harness.Options{SessionID: "session"})
	if connection != nil || !errors.Is(err, primary) || !strings.Contains(err.Error(), "environment cleanup failed") {
		t.Fatalf("launch rollback lost its primary or cleanup failure: %v", err)
	}
	if creates.Load() != 1 || removes.Load() != 1 || !present.Load() {
		t.Fatal("failed launch repeated acquisition or erased failed environment cleanup")
	}
	recovered.Store(true)
	if err := client.Remove(ctx, "owned"); err != nil {
		t.Fatal(err)
	}
	if present.Load() || removes.Load() != 2 || creates.Load() != 1 {
		t.Fatal("environment cleanup recovery repeated acquisition or left the resource present")
	}
}
