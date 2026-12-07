package session

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aexhq/brain/runtimes/host"
	core "github.com/aexhq/brain/services/brain/api"
	"github.com/aexhq/brain/services/storage/archive"
	"github.com/aexhq/brain/services/storage/local"
	"github.com/aexhq/brain/services/tools/registry"
)

func persistentEngine(t *testing.T, objects persistence.Objects) (*Engine, *testFactory) {
	t.Helper()
	db, err := store.Open(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	r, err := tools.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	f := &testFactory{started: make(chan string, 32)}
	e, err := New(Options{Store: db, Tools: r, Factories: map[string]harness.Factory{"pi": f}, Provider: func(context.Context, core.Session, *core.ModelCredential) (harness.Provider, error) {
		return harness.Provider{}, nil
	}, MaxActive: 1, MaxLoaded: 2, MaxQueue: 2, MaxInputBytes: 4096, MaxLogBytes: 16 << 20, Archive: &persistence.Archive{Objects: objects, MaxSessionBytes: 16 << 20}, SyncQueue: 2, SyncInterval: 20 * time.Millisecond, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := e.Shutdown(ctx); err != nil {
			t.Error(err)
		}
		r.Close()
		db.Close()
	})
	until(t, func() bool { return e.syncer.Admit() })
	return e, f
}
func until(t *testing.T, fn func() bool) {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for !fn() {
		select {
		case <-deadline.C:
			t.Fatal("condition did not become true")
		case <-tick.C:
		}
	}
}

func TestExternalRestoreIsPassiveAndScoped(t *testing.T) {
	objects := persistence.FileObjects{Root: t.TempDir()}
	e, _ := persistentEngine(t, objects)
	g := core.Grant{Tenant: "a", Manage: true}
	ctx := context.Background()
	s := create(t, e, g)
	if _, err := e.Submit(ctx, g, s.ID, core.Input{Type: "user.message", Text: "retained"}); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, e, g, s.ID, "idle")
	flushed, err := e.Flush(ctx, g, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if flushed.Checkpoint == "" || flushed.HistoryBytes == 0 || flushed.ResumeOffset == 0 {
		t.Fatalf("missing boundaries: %+v", flushed)
	}
	fresh, factory := persistentEngine(t, objects)
	if _, err := fresh.Get(ctx, core.Grant{Tenant: "b", Manage: true}, s.ID); core.ErrorCode(err) != core.NotFound {
		t.Fatalf("cross-tenant recovery: %v", err)
	}
	restored, err := fresh.Get(ctx, g, s.ID)
	if err != nil || restored.Status != "interrupted" {
		t.Fatalf("restore: %+v %v", restored, err)
	}
	if factory.opens.Load() != 0 {
		t.Fatal("restore activated harness")
	}
	if _, err := fresh.Resume(ctx, g, s.ID); err != nil {
		t.Fatal(err)
	}
	if factory.opens.Load() != 0 {
		t.Fatal("resume activated harness")
	}
	log, release, err := fresh.Log(ctx, g, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	events, err := log.Read("", 100, -1)
	if err != nil || len(events) < 3 {
		t.Fatalf("missing retained history: %v", err)
	}
	if _, err := fresh.Restore(ctx, g, s.ID, flushed.Checkpoint); core.ErrorCode(err) != core.Conflict {
		t.Fatalf("restored while a reader held the old log: %v", err)
	}
	release()
	until(t, func() bool {
		_, err := fresh.Restore(ctx, g, s.ID, flushed.Checkpoint)
		if err != nil && core.ErrorCode(err) != core.Conflict {
			t.Fatal(err)
		}
		return err == nil
	})
	if factory.opens.Load() != 0 {
		t.Fatal("explicit restore activated harness")
	}
}

type outageObjects struct {
	persistence.Objects
	down atomic.Bool
}

func (o *outageObjects) Put(ctx context.Context, key string, b []byte, immutable bool) error {
	if o.down.Load() {
		return errors.New("storage unavailable")
	}
	return o.Objects.Put(ctx, key, b, immutable)
}
func TestSynchronizationBackpressureAndRecovery(t *testing.T) {
	o := &outageObjects{Objects: persistence.FileObjects{Root: t.TempDir()}}
	o.down.Store(true)
	e, _ := persistentEngine(t, o)
	g := core.Grant{Tenant: "a", Manage: true}
	ctx := context.Background()
	one := create(t, e, g)
	_ = create(t, e, g)
	if _, err := e.Create(ctx, g, core.CreateSession{ID: core.ID(), Harness: "pi", Config: core.Config{Model: "test/model"}}); core.ErrorCode(err) != core.Overloaded {
		t.Fatalf("admitted during full backlog: %v", err)
	}
	if _, err := e.Flush(ctx, g, one.ID); err == nil {
		t.Fatal("outage flush succeeded")
	}
	o.down.Store(false)
	if _, err := e.Flush(ctx, g, one.ID); err != nil {
		t.Fatal(err)
	}
	until(t, e.syncer.Admit)
	if _, err := e.Create(ctx, g, core.CreateSession{ID: core.ID(), Harness: "pi", Config: core.Config{Model: "test/model"}}); err != nil {
		t.Fatal(err)
	}
}

type blockedArchiveObjects struct {
	persistence.Objects
	entered, release chan struct{}
	once             sync.Once
}

func (o *blockedArchiveObjects) Put(ctx context.Context, key string, b []byte, immutable bool) error {
	o.once.Do(func() { close(o.entered) })
	select {
	case <-o.release:
		return o.Objects.Put(ctx, key, b, immutable)
	case <-ctx.Done():
		return ctx.Err()
	}
}

type gatedReplicationRepository struct {
	Repository
	ready    chan struct{}
	sessions []core.Session
}

func (s *gatedReplicationRepository) Scan(ctx context.Context, after string, _ int) ([]core.Session, error) {
	select {
	case <-s.ready:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if after != "" {
		return nil, nil
	}
	return s.sessions, nil
}

func TestBackgroundPublicationRespectsLoadedWorkingSet(t *testing.T) {
	for _, pinned := range []int{0, 3} {
		t.Run(fmt.Sprintf("pinned_%d", pinned), func(t *testing.T) {
			testBackgroundPublicationWorkingSet(t, pinned)
		})
	}
}

func testBackgroundPublicationWorkingSet(t *testing.T, pinned int) {
	t.Helper()
	db, err := store.Open(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	registry, err := tools.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(registry.Close)
	objects := &blockedArchiveObjects{
		Objects: persistence.FileObjects{Root: t.TempDir()},
		entered: make(chan struct{}), release: make(chan struct{}),
	}
	sessions := make([]core.Session, 3)
	for n := range sessions {
		sessions[n] = core.Session{
			ID: fmt.Sprintf("pending-%d", n), Tenant: "tenant", Harness: "pi", Status: "idle",
			Config: core.Config{Model: "test/model"}, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
			Checkpoint: &core.Checkpoint{ID: core.ID()},
		}
		if err := db.Create(context.Background(), sessions[n]); err != nil {
			t.Fatal(err)
		}
	}
	repository := &gatedReplicationRepository{Repository: db, ready: make(chan struct{}), sessions: sessions}
	var messages bytes.Buffer
	e, err := New(Options{
		Store: repository, Tools: registry, Factories: map[string]harness.Factory{"pi": &testFactory{}},
		Provider: func(context.Context, core.Session, *core.ModelCredential) (harness.Provider, error) {
			return harness.Provider{}, nil
		},
		MaxActive: 1, MaxLoaded: pinned + 1, MaxQueue: 2, MaxInputBytes: 4096, MaxLogBytes: 16 << 20,
		Archive:   &persistence.Archive{Objects: objects, MaxSessionBytes: 16 << 20},
		SyncQueue: 4, SyncInterval: time.Millisecond, Logger: slog.New(slog.NewTextHandler(&messages, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	stop := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := e.Shutdown(ctx); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(stop)
	for n := range pinned {
		session := sessions[0]
		session.ID = fmt.Sprintf("pinned-%d", n)
		if err := db.Create(context.Background(), session); err != nil {
			t.Fatal(err)
		}
		entry, err := e.load(core.WithTenant(context.Background(), session.Tenant), session.ID)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { e.release(entry) })
	}
	close(repository.ready)
	select {
	case <-objects.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("publication did not load the first session")
	}
	e.mu.Lock()
	unloaded := ""
	for _, session := range sessions {
		if e.entries[core.SessionKey(session.Tenant, session.ID)] == nil {
			unloaded = session.ID
			break
		}
	}
	e.mu.Unlock()
	if unloaded == "" {
		t.Fatal("fixture did not retain an unloaded session")
	}
	grant := core.Grant{Tenant: "tenant", Manage: true}
	if _, err := e.Flush(context.Background(), grant, unloaded); core.ErrorCode(err) != core.Overloaded {
		t.Fatalf("foreground publication changed its capacity response: %v", err)
	}
	observation := time.NewTimer(100 * time.Millisecond)
	defer observation.Stop()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	failed := false
observe:
	for {
		for _, session := range sessions {
			if _, message := e.syncer.Status(core.SessionKey(session.Tenant, session.ID)); message != "" {
				failed = true
				break observe
			}
		}
		select {
		case <-tick.C:
		case <-observation.C:
			break observe
		}
	}
	close(objects.release)
	if failed {
		stop()
		t.Fatalf("publication competed with its own loaded working set: %s", messages.String())
	}
	until(t, func() bool {
		for _, session := range sessions {
			if pending, _ := e.syncer.Status(core.SessionKey(session.Tenant, session.ID)); pending {
				return false
			}
		}
		return true
	})
	stop()
	if messages.Len() != 0 {
		t.Fatalf("healthy background publication logged failures: %s", messages.String())
	}
}

func TestIdleCacheEvictionRetainsPinnedLog(t *testing.T) {
	e, _, g := setup(t)
	e.opts.MaxLoaded = 2
	ctx := context.Background()
	one := create(t, e, g)
	log, release, err := e.Log(ctx, g, one.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	for range 8 {
		s := create(t, e, g)
		if _, err := e.Get(ctx, g, s.ID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := log.Read("", 10, -1); err != nil {
		t.Fatalf("evicted pinned reader: %v", err)
	}
	e.mu.Lock()
	count := len(e.entries)
	e.mu.Unlock()
	if count != 2 {
		t.Fatalf("unbounded loaded entries: %d", count)
	}
}
