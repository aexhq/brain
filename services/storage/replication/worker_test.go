package replication

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	core "github.com/aexhq/brain/services/brain/api"
	"github.com/aexhq/brain/services/storage/archive"
)

func testWorker(t *testing.T, capacity int, opts Options) *Worker {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	if opts.Scan == nil {
		opts.Scan = func(context.Context, string, int) ([]core.Session, error) { return nil, nil }
	}
	opts.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	w := New(ctx, opts, capacity, time.Millisecond)
	t.Cleanup(func() {
		cancel()
		select {
		case <-w.Done:
		case <-time.After(5 * time.Second):
			t.Error("synchronization worker did not stop")
		}
	})
	return w
}

func eventually(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for !condition() {
		select {
		case <-deadline.C:
			t.Fatal("synchronization condition did not converge")
		case <-tick.C:
		}
	}
}

func TestDirtyDuringFlushRetainsTheNewGeneration(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	w := testWorker(t, 1, Options{Flush: func(ctx context.Context, id string) (core.SyncStatus, error) {
		if core.Tenant(ctx) != "tenant" || id != "session" {
			t.Errorf("incorrect flush scope: %q %q", core.Tenant(ctx), id)
		}
		if calls.Add(1) == 1 {
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
				return core.SyncStatus{}, ctx.Err()
			}
		}
		return core.SyncStatus{}, nil
	}})
	w.Dirty("tenant", "session")
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("first flush did not start")
	}
	var writers sync.WaitGroup
	for range 64 {
		writers.Go(func() { w.Dirty("tenant", "session") })
	}
	writers.Wait()
	if w.Admit() {
		t.Fatal("full pending queue admitted new work")
	}
	close(release)
	eventually(t, w.Admit)
	if got := calls.Load(); got != 2 {
		t.Fatalf("dirty generation was lost or redundantly flushed: %d calls", got)
	}
}

func TestOverflowReferencesStayBoundedAndDiskScanRecoversEverySession(t *testing.T) {
	const capacity, count = 4, 64
	sessions := make([]core.Session, count)
	for i := range sessions {
		sessions[i] = core.Session{
			Tenant: "tenant", ID: fmt.Sprintf("session-%02d", i), UpdatedAt: time.Now().UTC(),
			Checkpoint: &core.Checkpoint{ID: core.ID()},
		}
	}
	var mu sync.Mutex
	synced := make(map[string]bool)
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	w := testWorker(t, capacity, Options{
		Scan: func(_ context.Context, after string, limit int) ([]core.Session, error) {
			var page []core.Session
			for _, s := range sessions {
				if core.SessionKey(s.Tenant, s.ID) > after && len(page) < limit {
					page = append(page, s)
				}
			}
			return page, nil
		},
		State: func(_ context.Context, s core.Session) (*persistence.Manifest, int64, error) {
			mu.Lock()
			defer mu.Unlock()
			if synced[s.ID] {
				return &persistence.Manifest{Session: s}, 0, nil
			}
			return nil, 0, nil
		},
		Flush: func(ctx context.Context, id string) (core.SyncStatus, error) {
			once.Do(func() { close(entered) })
			select {
			case <-release:
			case <-ctx.Done():
				return core.SyncStatus{}, ctx.Err()
			}
			mu.Lock()
			synced[id] = true
			mu.Unlock()
			return core.SyncStatus{}, nil
		},
	})
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("backlog did not start flushing")
	}
	var writers sync.WaitGroup
	for _, s := range sessions {
		writers.Go(func() {
			w.Dirty(s.Tenant, s.ID)
			w.mu.Lock()
			defer w.mu.Unlock()
			if len(w.pending) > capacity {
				t.Errorf("pending references exceeded capacity: %d", len(w.pending))
			}
		})
	}
	writers.Wait()
	if w.Admit() {
		t.Fatal("overflow did not apply admission backpressure")
	}
	close(release)
	eventually(t, func() bool {
		mu.Lock()
		all := len(synced) == count
		mu.Unlock()
		if !all || !w.Admit() {
			return false
		}
		w.mu.Lock()
		defer w.mu.Unlock()
		return len(w.pending) == 0
	})
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.pending) != 0 || w.overflow {
		t.Fatal("recovered backlog retained admission pressure")
	}
}

func TestFailedSessionDoesNotPreventIndependentPublication(t *testing.T) {
	good := make(chan struct{})
	var once sync.Once
	w := testWorker(t, 2, Options{Flush: func(_ context.Context, id string) (core.SyncStatus, error) {
		if id == "a-failing" {
			return core.SyncStatus{}, errors.New("injected replica outage")
		}
		once.Do(func() { close(good) })
		return core.SyncStatus{}, nil
	}})
	w.Dirty("tenant", "a-failing")
	w.Dirty("tenant", "b-independent")
	select {
	case <-good:
	case <-time.After(5 * time.Second):
		t.Fatal("independent publication was skipped after a failure")
	}
	eventually(t, func() bool {
		pending, message := w.Status(core.SessionKey("tenant", "a-failing"))
		return pending && message != ""
	})
	if pending, _ := w.Status(core.SessionKey("tenant", "b-independent")); pending {
		eventually(t, func() bool {
			pending, _ := w.Status(core.SessionKey("tenant", "b-independent"))
			return !pending
		})
	}
}

func TestExhaustedRetryRetainsBackpressureUntilExplicitRetry(t *testing.T) {
	var fail atomic.Bool
	fail.Store(true)
	var calls, scans atomic.Int32
	w := testWorker(t, 1, Options{
		Scan: func(context.Context, string, int) ([]core.Session, error) {
			scans.Add(1)
			return nil, nil
		},
		Flush: func(context.Context, string) (core.SyncStatus, error) {
			calls.Add(1)
			if fail.Load() {
				return core.SyncStatus{}, errors.New("injected outage")
			}
			return core.SyncStatus{}, nil
		},
	})
	key := core.SessionKey("tenant", "session")
	w.Dirty("tenant", "session")
	eventually(t, func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		return w.pending[key] != nil && w.pending[key].stopped
	})
	fail.Store(false)
	before := scans.Load()
	eventually(t, func() bool { return scans.Load() >= before+2 })
	if calls.Load() != 5 || w.Admit() {
		t.Fatalf("stopped retry was dropped or retried implicitly: calls=%d", calls.Load())
	}
	w.Retry(key)
	eventually(t, w.Admit)
	if calls.Load() != 6 {
		t.Fatalf("explicit retry did not publish the retained work: %d", calls.Load())
	}
}

func TestScanFailureAndRecoveryChangeAdmission(t *testing.T) {
	var fail atomic.Bool
	fail.Store(true)
	w := testWorker(t, 2, Options{Scan: func(context.Context, string, int) ([]core.Session, error) {
		if fail.Load() {
			return nil, errors.New("injected storage scan failure")
		}
		return nil, nil
	}})
	eventually(t, func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		return w.initialized && w.overflow
	})
	fail.Store(false)
	eventually(t, w.Admit)
}

func TestCancellationReleasesBlockedFlushWithoutDroppingPendingReference(t *testing.T) {
	entered := make(chan struct{})
	w := testWorker(t, 1, Options{Flush: func(ctx context.Context, _ string) (core.SyncStatus, error) {
		close(entered)
		<-ctx.Done()
		return core.SyncStatus{}, ctx.Err()
	}})
	w.Dirty("tenant", "session")
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("flush did not start")
	}
	// Cleanup cancels the worker context and checks Done. Until then the durable
	// work must remain represented, even while the replica is unresponsive.
	if pending, _ := w.Status(core.SessionKey("tenant", "session")); !pending || w.Admit() {
		t.Fatal("blocked publication lost its pending reference")
	}
}
