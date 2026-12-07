package replication

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	core "github.com/aexhq/brain/services/brain/api"
)

func TestBlockedFlushDoesNotDelayNewIndependentWork(t *testing.T) {
	blocked, published := make(chan struct{}), make(chan struct{})
	w := testWorker(t, 2, Options{
		Flush: func(ctx context.Context, id string) (core.SyncStatus, error) {
			if id == "blocked" {
				close(blocked)
				<-ctx.Done()
				return core.SyncStatus{}, ctx.Err()
			}
			close(published)
			return core.SyncStatus{}, nil
		},
	})
	w.Dirty("tenant", "blocked")
	select {
	case <-blocked:
	case <-time.After(5 * time.Second):
		t.Fatal("blocked publication did not start")
	}
	w.Dirty("tenant", "independent")
	select {
	case <-published:
	case <-time.After(5 * time.Second):
		t.Fatal("new independent publication waited for the blocked session")
	}
	eventually(t, func() bool {
		pending, _ := w.Status(core.SessionKey("tenant", "independent"))
		return !pending
	})
	if pending, _ := w.Status(core.SessionKey("tenant", "blocked")); !pending {
		t.Fatal("blocked publication lost its pending reference")
	}
}

func TestHotDirtyGenerationYieldsToQueuedSession(t *testing.T) {
	w := &Worker{pending: make(map[string]*pendingSync), capacity: 2, wake: make(chan struct{}, 1)}
	w.Dirty("tenant", "a-hot")
	w.Dirty("tenant", "b-waiting")
	jobs, after := w.claim("", 1)
	if len(jobs) != 1 || jobs[0].id != "a-hot" {
		t.Fatal("fixture did not start its hot session")
	}
	w.Dirty("tenant", "a-hot")
	w.complete(completion{publication: jobs[0]})
	jobs, after = w.claim(after, 1)
	if len(jobs) != 1 || jobs[0].id != "b-waiting" {
		t.Fatal("new dirty generation bypassed the already queued session")
	}
	w.complete(completion{publication: jobs[0]})
	jobs, _ = w.claim(after, 1)
	if len(jobs) != 1 || jobs[0].id != "a-hot" {
		t.Fatal("round-robin dispatch lost the hot session's new generation")
	}
}

func TestDeferredPublicationPreservesFailureBudgetAndRecovers(t *testing.T) {
	var calls atomic.Int32
	var available atomic.Bool
	w := testWorker(t, 1, Options{Flush: func(context.Context, string) (core.SyncStatus, error) {
		if calls.Add(1) == 1 {
			return core.SyncStatus{}, errors.New("injected external failure")
		}
		if !available.Load() {
			return core.SyncStatus{}, fmt.Errorf("local capacity: %w", ErrDeferred)
		}
		return core.SyncStatus{}, nil
	}})
	key := core.SessionKey("tenant", "session")
	w.Dirty("tenant", "session")
	eventually(t, func() bool { return calls.Load() >= 8 })
	w.mu.Lock()
	pending := w.pending[key]
	retained := pending != nil && pending.attempts == 1 && !pending.stopped && pending.err != ""
	w.mu.Unlock()
	if !retained || w.Admit() {
		t.Fatal("local deferral lost dirty work or changed the external failure budget")
	}
	available.Store(true)
	eventually(t, w.Admit)
	if pending, _ := w.Status(key); pending {
		t.Fatal("recovered capacity did not acknowledge the retained publication")
	}
}

func TestConcurrentFlushBudgetAndCancellationRetainPendingWork(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	scan := make(chan struct{})
	started := make(chan string, 8)
	var active, peak, calls atomic.Int32
	w := New(ctx, Options{
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Scan: func(ctx context.Context, _ string, _ int) ([]core.Session, error) {
			select {
			case <-scan:
				return nil, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
		Flush: func(ctx context.Context, id string) (core.SyncStatus, error) {
			calls.Add(1)
			now := active.Add(1)
			defer active.Add(-1)
			for old := peak.Load(); now > old && !peak.CompareAndSwap(old, now); old = peak.Load() {
			}
			started <- id
			<-ctx.Done()
			return core.SyncStatus{}, ctx.Err()
		},
	}, 8, time.Millisecond)
	t.Cleanup(func() {
		cancel()
		select {
		case <-w.Done:
		case <-time.After(5 * time.Second):
			t.Error("worker returned without stopping its publications")
		}
	})
	ids := []string{"a", "b", "c", "d", "e", "f", "g", "h"}
	for _, id := range ids {
		w.Dirty("tenant", id)
	}
	close(scan)
	seen := map[string]bool{}
	for range 4 {
		select {
		case id := <-started:
			if seen[id] {
				t.Fatal("concurrent publication of the same session")
			}
			seen[id] = true
		case <-time.After(5 * time.Second):
			t.Fatal("independent publication slots were not used")
		}
	}
	cancel()
	select {
	case <-w.Done:
	case <-time.After(5 * time.Second):
		t.Fatal("cancellation did not join active publications")
	}
	if peak.Load() != 4 || active.Load() != 0 || calls.Load() != 4 {
		t.Fatalf("publication budget or shutdown changed: peak=%d active=%d calls=%d", peak.Load(), active.Load(), calls.Load())
	}
	for _, id := range ids {
		if pending, _ := w.Status(core.SessionKey("tenant", id)); !pending {
			t.Fatalf("cancellation lost pending session %q", id)
		}
	}
	if w.Admit() {
		t.Fatal("cancelled full backlog admitted more work")
	}
}
