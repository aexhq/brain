package harness

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	core "github.com/aexhq/brain/services/brain/api"
)

type observedNativeWriter struct {
	io.WriteCloser
	entered chan struct{}
	once    sync.Once
}

func (w *observedNativeWriter) Write(data []byte) (int, error) {
	w.once.Do(func() { close(w.entered) })
	return w.WriteCloser.Write(data)
}

func writeProcess(t *testing.T, in io.WriteCloser) *process {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	p := &process{
		in: in, writeGate: make(chan struct{}, 1), pending: make(map[string]chan RunnerFrame),
		ctx: ctx, cancel: cancel, done: make(chan struct{}), stopped: make(chan struct{}),
	}
	t.Cleanup(func() {
		p.fail(errors.New("fixture cleanup"))
		select {
		case <-p.stopped:
		case <-time.After(time.Second):
			t.Error("owned transport cleanup did not finish")
		}
	})
	return p
}

func TestBlockedNativeWriteHonorsDeadlineWithoutWaitingForEnvironmentCleanup(t *testing.T) {
	reader, writer := io.Pipe()
	defer reader.Close()
	in := &observedNativeWriter{WriteCloser: writer, entered: make(chan struct{})}
	p := writeProcess(t, in)
	cleaning, release := make(chan struct{}), make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	t.Cleanup(finish)
	p.killTree = func() error { close(cleaning); <-release; return nil }
	a := &attachment{id: "blocked", host: p}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	returned := make(chan error, 1)
	go func() { _, err := a.request(ctx, "checkpoint", nil); returned <- err }()
	select {
	case <-in.entered:
	case <-time.After(time.Second):
		t.Fatal("request did not enter the owned pipe")
	}
	select {
	case err := <-returned:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("blocked write outcome: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("request ignored its deadline or waited for environment cleanup")
	}
	select {
	case <-cleaning:
	case <-time.After(time.Second):
		t.Fatal("transport failure did not start owned cleanup")
	}
	select {
	case <-p.stopped:
		t.Fatal("fixture cleanup must still be blocked")
	default:
	}
	p.mu.Lock()
	pending := len(p.pending)
	p.mu.Unlock()
	if pending != 0 {
		t.Fatal("cancelled request retained a pending response")
	}
	finish()
}

func TestNativeWriteHasABoundWithoutACallerDeadline(t *testing.T) {
	reader, writer := io.Pipe()
	defer reader.Close()
	p := writeProcess(t, writer)
	a := &attachment{id: "no-deadline", host: p}
	returned := make(chan error, 1)
	go func() { _, err := a.request(context.Background(), "checkpoint", nil); returned <- err }()
	select {
	case err := <-returned:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("unresponsive transport outcome: %v", err)
		}
	case <-time.After(7 * time.Second):
		t.Fatal("a caller without a deadline left a native write unbounded")
	}
}

func TestCancelledNativeWriterAdmissionLeavesHostAndFrameOrderIntact(t *testing.T) {
	reader, writer := io.Pipe()
	defer reader.Close()
	in := &observedNativeWriter{WriteCloser: writer, entered: make(chan struct{})}
	p := writeProcess(t, in)
	first := make(chan error, 1)
	go func() { first <- p.write(context.Background(), RunnerFrame{Attachment: "peer", Method: "first"}) }()
	select {
	case <-in.entered:
	case <-time.After(time.Second):
		t.Fatal("first writer did not enter the pipe")
	}
	a := &attachment{id: "cancelled", host: p}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	returned := make(chan error, 1)
	go func() { _, err := a.request(ctx, "checkpoint", nil); returned <- err }()
	select {
	case err := <-returned:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("writer admission outcome: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("queued writer ignored cancellation")
	}
	select {
	case <-p.done:
		t.Fatal("cancellation before writing stopped a peer's transport")
	default:
	}
	p.mu.Lock()
	pending := len(p.pending)
	p.mu.Unlock()
	if pending != 0 {
		t.Fatal("undispatched request retained a pending response")
	}
	input := bufio.NewReader(reader)
	for _, method := range []string{"first", "recovered"} {
		if method == "recovered" {
			go func() { first <- p.write(context.Background(), RunnerFrame{Attachment: "peer", Method: method}) }()
		}
		line, err := input.ReadBytes('\n')
		if err != nil {
			t.Fatal(err)
		}
		var frame RunnerFrame
		if err := json.Unmarshal(line, &frame); err != nil || frame.Method != method {
			t.Fatalf("cancelled frame was written or framing/order changed: %q, %v", line, err)
		}
		if err := <-first; err != nil {
			t.Fatal(err)
		}
	}
}

type shortNativeWriter struct{ calls int }

func (w *shortNativeWriter) Write(data []byte) (int, error) {
	w.calls++
	return len(data) / 2, nil
}
func (*shortNativeWriter) Close() error { return nil }

func TestPartialNativeWriteFailsWithoutReplay(t *testing.T) {
	in := &shortNativeWriter{}
	p := writeProcess(t, in)
	a := &attachment{id: "partial", host: p}
	for range 2 {
		if _, err := a.request(context.Background(), "checkpoint", nil); !errors.Is(err, io.ErrShortWrite) {
			t.Fatalf("partial frame outcome: %v", err)
		}
	}
	if in.calls != 1 {
		t.Fatal("a possibly delivered frame was retried")
	}
}

func TestStalledNativeHostWriteDoesNotStopIndependentHostAndRecovers(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	pool, err := NewHostPool(PoolLimits{Hosts: 2, ActiveTurns: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	f := &ProcessFactory{Pool: pool, Command: []string{exe, "-test.run=^TestSharedHostHelper$", "brain-test-host"}, MaxShared: 1, MaxHosts: 2}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	bad, err := f.Open(ctx, Options{Lifetime: ctx, SessionID: "stalled", Config: core.Config{Model: "stop-reading"}})
	if err != nil {
		t.Fatal(err)
	}
	stalled := bad.(*attachment).host
	in := &observedNativeWriter{WriteCloser: stalled.in, entered: make(chan struct{})}
	stalled.in = in
	started := make(chan struct{}, 1)
	opts := Options{Lifetime: ctx, SessionID: "peer", Event: func(string, json.RawMessage) error { started <- struct{}{}; return nil }}
	peer, err := f.Open(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	finished := make(chan error, 1)
	go func() { finished <- peer.Prompt(ctx, core.Text{Text: "wait"}) }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	prompt, stop := context.WithCancel(ctx)
	defer stop()
	blocked := make(chan error, 1)
	go func() { blocked <- bad.Prompt(prompt, core.Text{Text: strings.Repeat("x", 1<<20)}) }()
	// Encoding under race instrumentation can consume a short deadline before writing.
	select {
	case <-in.entered:
		stop()
	case <-ctx.Done():
		t.Fatal("request did not enter the owned pipe: ", ctx.Err())
	}
	select {
	case err := <-blocked:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("stalled native pipe outcome: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("native pipe write ignored cancellation")
	}
	if err := bad.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-finished:
		t.Fatalf("unrelated host was stopped: %v", err)
	default:
	}
	if err := peer.Interrupt(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
	opts.SessionID = "recovered"
	recovered, err := f.Open(ctx, opts)
	if err != nil {
		t.Fatalf("failed host retained capacity: %v", err)
	}
	if err := recovered.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
		t.Fatal("recovery replayed an inference action")
	default:
	}
}

func TestFailedHostRetainsAdmissionUntilOwnedCleanupCompletes(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	pool, err := NewHostPool(PoolLimits{Hosts: 1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := pool.Close(); err != nil {
			t.Error(err)
		}
	})
	factory := func() *ProcessFactory {
		return &ProcessFactory{Pool: pool, Command: []string{exe, "-test.run=^TestSharedHostHelper$", "brain-test-host"}, MaxShared: 1, MaxHosts: 1}
	}
	f := factory()
	f.init.Do(f.initialize)
	reader, writer := io.Pipe()
	defer reader.Close()
	p := writeProcess(t, writer)
	p.owner, p.group = pool, f.group
	p.waited, p.readDone = make(chan struct{}), make(chan struct{})
	close(p.waited)
	close(p.readDone)
	f.group.hosts = append(f.group.hosts, p)
	cleaning, release := make(chan struct{}), make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	t.Cleanup(finish)
	p.killTree = func() error { close(cleaning); <-release; return nil }
	p.fail(errors.New("injected transport failure"))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	select {
	case <-cleaning:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	for _, candidate := range []*ProcessFactory{f, factory()} {
		if runner, err := candidate.Open(ctx, Options{Lifetime: ctx}); core.ErrorCode(err) != core.Overloaded {
			if runner != nil {
				runner.Close()
			}
			t.Fatalf("owned cleanup did not retain host capacity: %v", err)
		}
	}
	finish()
	select {
	case <-p.stopped:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	recovered, err := f.Open(ctx, Options{Lifetime: ctx})
	if err != nil {
		t.Fatalf("completed cleanup retained host capacity: %v", err)
	}
	if err := recovered.Close(); err != nil {
		t.Fatal(err)
	}
}

type failingNativeClose struct {
	io.WriteCloser
	err error
}

func (w *failingNativeClose) Close() error {
	return errors.Join(w.WriteCloser.Close(), w.err)
}

type retiringNativeWriter struct {
	writes, closes     atomic.Int32
	writeErr, closeErr error
}

func (w *retiringNativeWriter) Write([]byte) (int, error) {
	w.writes.Add(1)
	return 0, w.writeErr
}

func (w *retiringNativeWriter) Close() error {
	w.closes.Add(1)
	return w.closeErr
}

func TestAttachmentCloseAfterOwnerCancellationPreservesCleanup(t *testing.T) {
	for _, test := range []struct {
		name        string
		cancelOwner bool
		failCleanup bool
	}{
		{"cancelled", true, false},
		{"cancelled-cleanup-failure", true, true},
		{"live-detach-failure", false, false},
		{"live-detach-and-cleanup-failure", false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			detachErr := errors.New("detach transport failed")
			transportErr := errors.New("transport cleanup failed")
			treeErr := errors.New("owned process cleanup failed")
			in := &retiringNativeWriter{writeErr: detachErr}
			if test.failCleanup {
				in.closeErr = transportErr
			}
			f := &ProcessFactory{}
			f.init.Do(f.initialize)
			p := writeProcess(t, in)
			p.owner, p.group = f.Pool, f.group
			p.directory = t.TempDir()
			p.waited, p.readDone = make(chan struct{}), make(chan struct{})
			close(p.waited)
			close(p.readDone)
			var cleaned atomic.Int32
			p.killTree = func() error {
				cleaned.Add(1)
				if test.failCleanup {
					return treeErr
				}
				return nil
			}
			f.group.hosts = append(f.group.hosts, p)
			a := &attachment{id: "retiring", host: p, pool: f.Pool}
			p.attachments = map[string]*attachment{a.id: a}
			if test.cancelOwner {
				// Cancellation precedes the asynchronous process-exit notification.
				p.cancel()
			}
			select {
			case <-p.done:
				t.Fatal("fixture did not retain the owner-cancellation window")
			default:
			}
			err := a.Close()
			firstWrites := in.writes.Load()
			wantWrites := int32(1)
			if test.cancelOwner {
				wantWrites = 0
			}
			if in.writes.Load() != wantWrites {
				t.Errorf("detach writes=%d, want %d", in.writes.Load(), wantWrites)
			}
			if errors.Is(err, detachErr) != !test.cancelOwner ||
				errors.Is(err, transportErr) != test.failCleanup ||
				errors.Is(err, treeErr) != test.failCleanup {
				t.Errorf("close lost or manufactured a failure: %v", err)
			}
			if test.cancelOwner && !test.failCleanup && err != nil {
				t.Errorf("retiring a cancelled owner failed: %v", err)
			}
			if in.closes.Load() != 1 || cleaned.Load() != 1 || len(f.group.hosts) != 0 || len(p.attachments) != 0 {
				t.Fatal("close did not retire exactly its owned resources")
			}
			if _, statErr := os.Stat(p.directory); test.failCleanup {
				if statErr != nil {
					t.Fatalf("failed cleanup lost its retained directory: %v", statErr)
				}
			} else if !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("successful cleanup retained its directory: %v", statErr)
			}
			results := make(chan error, 16)
			for range cap(results) {
				go func() { results <- a.Close() }()
			}
			for range cap(results) {
				select {
				case repeated := <-results:
					if (repeated == nil) != (err == nil) || repeated != nil && repeated.Error() != err.Error() {
						t.Fatalf("repeated close changed its result: %v", repeated)
					}
				case <-time.After(time.Second):
					t.Fatal("repeated close did not finish")
				}
			}
			if in.writes.Load() != firstWrites || in.closes.Load() != 1 || cleaned.Load() != 1 {
				t.Fatal("repeated close repeated an owned operation")
			}
		})
	}
}

func TestHostPoolCloseReportsOwnedFailuresAndStillClosesPeers(t *testing.T) {
	f := &ProcessFactory{}
	f.init.Do(f.initialize)
	transportErr, treeErr := errors.New("transport cleanup failed"), errors.New("tree cleanup failed")
	var cleaned atomic.Int32
	var hosts []*process
	for index := range 2 {
		reader, writer := io.Pipe()
		t.Cleanup(func() { _ = reader.Close() })
		var input io.WriteCloser = writer
		if index == 0 {
			input = &failingNativeClose{WriteCloser: writer, err: transportErr}
		}
		p := writeProcess(t, input)
		p.owner, p.group = f.Pool, f.group
		p.directory = t.TempDir()
		p.waited, p.readDone = make(chan struct{}), make(chan struct{})
		close(p.waited)
		close(p.readDone)
		p.killTree = func() error {
			cleaned.Add(1)
			if index == 0 {
				return treeErr
			}
			return nil
		}
		f.group.hosts = append(f.group.hosts, p)
		hosts = append(hosts, p)
	}
	err := f.Pool.Close()
	if !errors.Is(err, transportErr) || !errors.Is(err, treeErr) {
		t.Fatalf("owned cleanup failures were lost: %v", err)
	}
	if cleaned.Load() != 2 || len(f.group.hosts) != 0 {
		t.Fatal("one failed cleanup prevented independent host retirement")
	}
	if _, err := os.Stat(hosts[0].directory); err != nil {
		t.Fatalf("unconfirmed owned cleanup removed its directory: %v", err)
	}
	if _, err := os.Stat(hosts[1].directory); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("successful peer cleanup retained its directory: %v", err)
	}
	if err := hosts[0].Close(); !errors.Is(err, transportErr) || !errors.Is(err, treeErr) {
		t.Fatalf("repeated close lost the cleanup result: %v", err)
	}
	results := make(chan error, 32)
	for range cap(results) {
		go func() { results <- f.Pool.Close() }()
	}
	for range cap(results) {
		select {
		case err := <-results:
			if !errors.Is(err, transportErr) || !errors.Is(err, treeErr) {
				t.Fatalf("concurrent pool close lost the cleanup result: %v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("concurrent pool close did not finish")
		}
	}
	if cleaned.Load() != 2 {
		t.Fatal("close repeated owned cleanup")
	}
}

type failingIsolatedConnection struct {
	net.Conn
	err    error
	closes atomic.Int32
}

func (*failingIsolatedConnection) Directory() string { return "" }
func (*failingIsolatedConnection) Export(context.Context, []core.NativeFile) error {
	return nil
}
func (c *failingIsolatedConnection) Close() error {
	c.closes.Add(1)
	return errors.Join(c.Conn.Close(), c.err)
}

func TestLastAttachmentRetainsIsolatedCleanupFailureAcrossConcurrentCloses(t *testing.T) {
	owned, peer := net.Pipe()
	defer peer.Close()
	cleanupErr := errors.New("environment deletion failed")
	connection := &failingIsolatedConnection{Conn: owned, err: cleanupErr}
	f := &ProcessFactory{Launch: func(context.Context, Options) (Connection, error) { return connection, nil }}
	f.init.Do(f.initialize)
	p, err := f.startIsolated(context.Background(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	f.group.hosts = append(f.group.hosts, p)
	a := &attachment{id: "last", host: p, pool: f.Pool}
	p.attachments[a.id] = a
	p.fail(errors.New("transport stopped"))
	results := make(chan error, 32)
	for range cap(results) {
		go func() { results <- a.Close() }()
	}
	for range cap(results) {
		select {
		case err := <-results:
			if !errors.Is(err, cleanupErr) {
				t.Fatalf("attachment close lost environment cleanup failure: %v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("attachment close did not finish")
		}
	}
	if connection.closes.Load() != 1 || len(f.group.hosts) != 0 {
		t.Fatal("isolated cleanup was repeated or retained a retired host")
	}
	if err := p.Close(); !errors.Is(err, cleanupErr) {
		t.Fatalf("process close lost environment cleanup failure: %v", err)
	}
}

func TestIsolatedOpenRetainsProtocolAndCleanupFailures(t *testing.T) {
	owned, peer := net.Pipe()
	defer peer.Close()
	cleanupErr := errors.New("environment deletion failed")
	connection := &failingIsolatedConnection{Conn: owned, err: cleanupErr}
	f := &ProcessFactory{Launch: func(context.Context, Options) (Connection, error) { return connection, nil }}
	replied := make(chan error, 1)
	go func() {
		if _, err := bufio.NewReader(peer).ReadBytes('\n'); err != nil {
			replied <- err
			return
		}
		_, err := io.WriteString(peer, "invalid runner frame\n")
		replied <- err
	}()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	runner, err := f.Open(ctx, Options{Lifetime: ctx})
	if runner != nil || !errors.Is(err, cleanupErr) || !strings.Contains(err.Error(), "invalid harness protocol") {
		t.Fatalf("failed open lost its primary or cleanup failure: %v", err)
	}
	if err := <-replied; err != nil {
		t.Fatal(err)
	}
	if connection.closes.Load() != 1 || len(f.group.hosts) != 0 {
		t.Fatal("failed admission repeated isolated cleanup or retained a host")
	}
}
