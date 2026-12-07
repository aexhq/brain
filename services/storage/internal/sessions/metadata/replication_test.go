package metadata

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	core "github.com/aexhq/brain/services/brain/api"
	"github.com/aexhq/brain/services/storage/api"
	"github.com/aexhq/brain/services/storage/internal/adapters"
	"github.com/aexhq/brain/services/storage/internal/adapters/memory"
	"github.com/aexhq/brain/services/storage/internal/tiering"
)

type blockedHeads struct {
	adapters.Adapter
	blockKey string
	all      bool
	started  chan string
	release  chan struct{}
	calls    atomic.Int32
	active   atomic.Int32
	peak     atomic.Int32
}

func (h *blockedHeads) Put(ctx context.Context, key string, data []byte, condition adapters.Condition) (adapters.Object, error) {
	h.calls.Add(1)
	now := h.active.Add(1)
	defer h.active.Add(-1)
	for old := h.peak.Load(); now > old && !h.peak.CompareAndSwap(old, now); old = h.peak.Load() {
	}
	h.started <- key
	if h.all || key == h.blockKey {
		select {
		case <-h.release:
		case <-ctx.Done():
			return adapters.Object{}, ctx.Err()
		}
	}
	return h.Adapter.Put(ctx, key, data, condition)
}

func replicationStore(t *testing.T, cached bool, remote adapters.Adapter) *Store {
	t.Helper()
	var disk adapters.Adapter = memory.New()
	if cached {
		cache, err := tiering.New(context.Background(), tiering.Options{
			Disk: disk, Index: filepath.Join(t.TempDir(), "metadata-index.sqlite"),
			MemoryBytes: 0, DiskBytes: 4 << 20,
			MemoryTTL: time.Hour, DiskTTL: time.Hour, Interval: time.Hour,
		})
		if err != nil {
			t.Fatal(err)
		}
		disk = cache
	}
	t.Cleanup(func() {
		if err := disk.Close(); err != nil {
			t.Error(err)
		}
	})
	return &Store{Disk: disk, Remote: remote}
}

func independentIdentities(t *testing.T, count int) []api.Identity {
	t.Helper()
	identities := make([]api.Identity, 0, count)
	shards := map[uint32]bool{}
	for n := 0; len(identities) < count && n < 4096; n++ {
		identity := api.Identity{Tenant: "tenant", Session: fmt.Sprintf("session-%04d", n), Owner: "owner", Epoch: 1}
		if shard := slot(key(identity)); !shards[shard] {
			shards[shard] = true
			identities = append(identities, identity)
		}
	}
	if len(identities) != count {
		t.Fatal("fixture could not find independent flush-lock shards")
	}
	return identities
}

func putInitial(t *testing.T, records *Store, ctx context.Context, identity api.Identity) api.Record {
	t.Helper()
	record, err := records.Put(ctx, identity, api.Record{
		Tenant: identity.Tenant, Session: core.Session{ID: identity.Session, Status: "idle"},
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	return record
}

func startReplication(t *testing.T, records *Store) (context.Context, context.CancelFunc, <-chan struct{}) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		records.Replicate(ctx, time.Millisecond, func(err error) {
			if ctx.Err() == nil {
				t.Errorf("replication failed: %v", err)
			}
		})
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("replication did not join its publications")
		}
	})
	return ctx, cancel, done
}

func publicationStarted(t *testing.T, started <-chan string) string {
	t.Helper()
	select {
	case key := <-started:
		return key
	case <-time.After(5 * time.Second):
		t.Fatal("independent publication waited for a blocked session")
		return ""
	}
}

func TestReplicationPublishesNewIndependentSessionDuringBlockedFlush(t *testing.T) {
	for _, cached := range []bool{false, true} {
		t.Run(fmt.Sprintf("cached_%t", cached), func(t *testing.T) {
			ids := independentIdentities(t, 2)
			heads := &blockedHeads{Adapter: memory.New(), blockKey: key(ids[0]), started: make(chan string, 8), release: make(chan struct{})}
			records := replicationStore(t, cached, heads)
			putInitial(t, records, context.Background(), ids[0])
			ctx, _, _ := startReplication(t, records)
			if publicationStarted(t, heads.started) != key(ids[0]) {
				t.Fatal("fixture did not block its first session")
			}
			putInitial(t, records, ctx, ids[1])
			if publicationStarted(t, heads.started) != key(ids[1]) {
				t.Fatal("independent session was not scheduled")
			}
			deadline := time.NewTimer(5 * time.Second)
			defer deadline.Stop()
			tick := time.NewTicker(time.Millisecond)
			defer tick.Stop()
			for {
				status, err := records.Status(ctx, ids[1])
				if err != nil {
					t.Fatal(err)
				}
				if !status.Pending {
					break
				}
				select {
				case <-tick.C:
				case <-deadline.C:
					t.Fatal("independent session did not finish publishing")
				}
			}
			if status, err := records.Status(ctx, ids[0]); err != nil || !status.Pending {
				t.Fatalf("blocked session was incorrectly marked synchronized: %+v %v", status, err)
			}
		})
	}
}

func TestReplicationPublicationBudgetAndCancellation(t *testing.T) {
	for _, cached := range []bool{false, true} {
		t.Run(fmt.Sprintf("cached_%t", cached), func(t *testing.T) {
			heads := &blockedHeads{Adapter: memory.New(), all: true, started: make(chan string, 16), release: make(chan struct{})}
			records := replicationStore(t, cached, heads)
			ids := independentIdentities(t, 8)
			for _, identity := range ids {
				putInitial(t, records, context.Background(), identity)
			}
			_, cancel, done := startReplication(t, records)
			seen := map[string]bool{}
			for range 4 {
				key := publicationStarted(t, heads.started)
				if seen[key] {
					t.Fatal("duplicate concurrent publication")
				}
				seen[key] = true
			}
			cancel()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("replication returned before its publications stopped")
			}
			if heads.peak.Load() != 4 || heads.active.Load() != 0 || heads.calls.Load() != 4 {
				t.Fatalf("publication budget or shutdown changed: peak=%d active=%d calls=%d", heads.peak.Load(), heads.active.Load(), heads.calls.Load())
			}
			for _, identity := range ids {
				status, err := records.Status(context.Background(), identity)
				if err != nil || !status.Pending {
					t.Fatalf("cancellation lost unsynchronized state: %+v %v", status, err)
				}
			}
		})
	}
}

func TestReplicationDiscoversLaterPageWhileEarlierPublicationIsBlocked(t *testing.T) {
	ctx := context.Background()
	ids := independentIdentities(t, 2)
	heads := &blockedHeads{Adapter: memory.New(), started: make(chan string, 256), release: make(chan struct{})}
	records := replicationStore(t, false, heads)
	for n := range 128 {
		identity := api.Identity{Tenant: "tenant", Session: fmt.Sprintf("middle-%03d", n), Owner: "owner", Epoch: 1}
		putInitial(t, records, ctx, identity)
		if _, err := records.Flush(ctx, identity); err != nil {
			t.Fatal(err)
		}
	}
	// Choose the blocked key before the clean page and the live key after it.
	ids[0].Session = "a-blocked"
	for n := range 4096 {
		ids[1].Session = fmt.Sprintf("z-live-%04d", n)
		if slot(key(ids[0])) != slot(key(ids[1])) {
			break
		}
	}
	if slot(key(ids[0])) == slot(key(ids[1])) {
		t.Fatal("fixture did not find an independent tail session")
	}
	heads.blockKey = key(ids[0])
	heads.started = make(chan string, 8)
	putInitial(t, records, ctx, ids[0])
	putInitial(t, records, ctx, ids[1])
	startReplication(t, records)
	seen := map[string]bool{}
	for range 2 {
		seen[publicationStarted(t, heads.started)] = true
	}
	if !seen[key(ids[0])] || !seen[key(ids[1])] {
		t.Fatal("later metadata page was skipped behind an active publication")
	}
}

func TestReplicationRetainsRevisionChangedDuringPublication(t *testing.T) {
	identity := independentIdentities(t, 1)[0]
	heads := &blockedHeads{Adapter: memory.New(), blockKey: key(identity), started: make(chan string, 8), release: make(chan struct{})}
	records := replicationStore(t, true, heads)
	record := putInitial(t, records, context.Background(), identity)
	ctx, _, _ := startReplication(t, records)
	publicationStarted(t, heads.started)
	record.Session.Status = "closed"
	record, err := records.Put(ctx, identity, record, record.Revision)
	if err != nil {
		t.Fatal(err)
	}
	close(heads.release)
	publicationStarted(t, heads.started)
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		status, err := records.Status(ctx, identity)
		if err != nil {
			t.Fatal(err)
		}
		if !status.Pending {
			break
		}
		select {
		case <-tick.C:
		case <-deadline.C:
			t.Fatal("new revision was lost after the older publication completed")
		}
	}
	object, err := heads.Get(ctx, key(identity))
	if err != nil {
		t.Fatal(err)
	}
	var published api.Record
	if err := json.Unmarshal(object.Data, &published); err != nil {
		t.Fatal(err)
	}
	if published.Revision != record.Revision || published.Session.Status != "closed" || heads.calls.Load() != 2 {
		t.Fatalf("publication lost or replayed a revision: record=%+v calls=%d", published, heads.calls.Load())
	}
}
