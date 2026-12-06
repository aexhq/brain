package session

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aexhq/brain/runtimes/host"
	core "github.com/aexhq/brain/services/brain/api"
	"github.com/aexhq/brain/services/storage/local"
	"github.com/aexhq/brain/services/tools/registry"
)

type testFactory struct {
	started chan string
	opens   atomic.Int32
}

func (f *testFactory) SupportsSteering() bool { return false }
func (f *testFactory) Open(ctx context.Context, o harness.Options) (harness.Runner, error) {
	f.opens.Add(1)
	return &testRunner{opts: o, started: f.started}, nil
}

type testRunner struct {
	opts    harness.Options
	started chan string
}

func (r *testRunner) Prompt(ctx context.Context, input core.Text) error {
	text := input.Text
	r.started <- text
	if text == "block" {
		<-ctx.Done()
		return ctx.Err()
	}
	data, _ := json.Marshal(core.Text{Text: text})
	return r.opts.Event("assistant.message", data)
}
func (r *testRunner) Steer(context.Context, core.Text) error { return errors.New("unsupported") }
func (r *testRunner) Interrupt(context.Context) error        { return nil }
func (r *testRunner) Checkpoint(context.Context) ([]core.NativeFile, error) {
	return []core.NativeFile{}, nil
}
func (r *testRunner) Close() error { return nil }

func setup(t *testing.T) (*Engine, *testFactory, core.Grant) {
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
	}, MaxActive: 1, MaxLoaded: 16, MaxQueue: 1, MaxInputBytes: 4096, MaxLogBytes: 16 << 20, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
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
	return e, f, core.Grant{Tenant: "a", Manage: true}
}
func create(t *testing.T, e *Engine, g core.Grant) core.Session {
	t.Helper()
	s, err := e.Create(context.Background(), g, core.CreateSession{ID: core.ID(), Harness: "pi", Config: core.Config{Model: "test/model"}})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestIdleRuntimeExpiresAndReopensButKeepsActiveTurns(t *testing.T) {
	e, factory, grant := setup(t)
	e.opts.IdleTTL = 30 * time.Millisecond
	e.wg.Add(1)
	go e.expireIdle()
	s := create(t, e, grant)
	ctx := context.Background()
	if _, err := e.Submit(ctx, grant, s.ID, core.Input{Type: "user.message", Text: "first"}); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, e, grant, s.ID, "idle")
	deadline := time.Now().Add(5 * time.Second)
	for len(e.resident) != 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if len(e.resident) != 0 {
		t.Fatal("idle environment retained its capacity slot")
	}
	if _, err := e.Submit(ctx, grant, s.ID, core.Input{Type: "user.message", Text: "block"}); err != nil {
		t.Fatal(err)
	}
	<-factory.started // first prompt
	<-factory.started // blocking prompt
	time.Sleep(90 * time.Millisecond)
	if len(e.resident) != 1 || factory.opens.Load() != 2 {
		t.Fatal("active runtime expired or was not reopened")
	}
	if err := e.Interrupt(ctx, grant, s.ID); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, e, grant, s.ID, "interrupted")
}

func TestEditingReadSessionDoesNotChangeSavedBindings(t *testing.T) {
	e, _, g := setup(t)
	e.opts.Tools.(*tools.Registry).Providers = map[string]tools.Provider{"data": {
		Parameters: json.RawMessage(`{"type":"object"}`), Authorize: func(context.Context, tools.BindingContext) error { return nil }, Bind: func(context.Context, tools.BindingContext) ([]tools.Binding, error) {
			return []tools.Binding{{Tool: core.Tool{Name: "read", Description: "Read", InputSchema: json.RawMessage(`{"type":"object"}`)}, Handler: func(context.Context, tools.Request, func(json.RawMessage)) core.Result { return core.Result{} }}}, nil
		},
	}}
	ctx := context.Background()
	s, err := e.Create(ctx, g, core.CreateSession{ID: core.ID(), Harness: "pi", Config: core.Config{Model: "test/model", Bindings: []core.ToolBinding{{Alias: "a", Provider: "data", Operations: []string{"read"}, Parameters: json.RawMessage(`{"resource":"one"}`)}}}})
	if err != nil {
		t.Fatal(err)
	}
	read, err := e.Get(ctx, g, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	read.Config.Bindings[0].Operations[0] = "changed"
	read.Config.Bindings[0].Parameters[0] = 'x'
	read.Descriptors[0].InputSchema[0] = 'x'
	again, err := e.Get(ctx, g, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if again.Config.Bindings[0].Operations[0] != "read" || !json.Valid(again.Config.Bindings[0].Parameters) || !json.Valid(again.Descriptors[0].InputSchema) {
		t.Fatal("read result mutated retained binding")
	}
}
func waitStatus(t *testing.T, e *Engine, g core.Grant, id, status string) {
	t.Helper()
	deadline := time.NewTimer(35 * time.Second) // Includes the 30-second native startup budget.
	defer deadline.Stop()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		got, err := e.Get(context.Background(), g, id)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status == status {
			return
		}
		select {
		case <-deadline.C:
			t.Fatalf("wanted %s, got %s", status, got.Status)
		case <-tick.C:
		}
	}
}

func TestQueueInterruptDedupAndRejectedRetry(t *testing.T) {
	e, f, g := setup(t)
	s := create(t, e, g)
	ctx := context.Background()
	first, err := e.Submit(ctx, g, s.ID, core.Input{Type: "user.message", Text: "block", Key: "first"})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-f.started:
	case <-time.After(5 * time.Second):
		t.Fatal("execution did not start")
	}
	retry, err := e.Submit(ctx, g, s.ID, core.Input{Type: "user.message", Text: "block", Key: "first"})
	if err != nil || retry.ID != first.ID {
		t.Fatalf("retry: %+v %v", retry, err)
	}
	if _, err := e.Submit(ctx, g, s.ID, core.Input{Type: "user.message", Text: "different", Key: "first"}); core.ErrorCode(err) != core.Conflict {
		t.Fatal(err)
	}
	if _, err := e.Submit(ctx, g, s.ID, core.Input{Type: "user.message", Text: "queued", Key: "second"}); err != nil {
		t.Fatal(err)
	}
	third := core.Input{Type: "user.message", Text: "third", Key: "third"}
	if _, err := e.Submit(ctx, g, s.ID, third); core.ErrorCode(err) != core.Overloaded {
		t.Fatalf("queue was not bounded: %v", err)
	}
	if err := e.Interrupt(ctx, g, s.ID); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, e, g, s.ID, "interrupted")
	if _, err := e.Resume(ctx, g, s.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Submit(ctx, g, s.ID, third); err != nil {
		t.Fatalf("rejected key was consumed: %v", err)
	}
	waitStatus(t, e, g, s.ID, "idle")
	if got := <-f.started; got != "third" {
		t.Fatalf("interrupted queue was replayed: %s", got)
	}
}

func TestScopeAndPassiveResume(t *testing.T) {
	e, f, g := setup(t)
	s := create(t, e, g)
	ctx := context.Background()
	if _, err := e.Get(ctx, core.Grant{Tenant: "other"}, s.ID); core.ErrorCode(err) != core.NotFound {
		t.Fatal(err)
	}
	other := create(t, e, g)
	scoped := core.Grant{Tenant: g.Tenant, Session: s.ID}
	if _, err := e.Get(ctx, scoped, other.ID); core.ErrorCode(err) != core.NotFound {
		t.Fatal(err)
	}
	list, err := e.List(ctx, scoped, "", 10)
	if err != nil || len(list) != 1 || list[0].ID != s.ID {
		t.Fatalf("scoped list: %+v %v", list, err)
	}
	if _, err := e.Resume(ctx, g, s.ID); err != nil {
		t.Fatal(err)
	}
	if f.opens.Load() != 0 {
		t.Fatal("inspection or resume activated harness")
	}
}

func TestResidentReuseAndEviction(t *testing.T) {
	e, f, g := setup(t)
	ctx := context.Background()
	a := create(t, e, g)
	for range 2 {
		if _, err := e.Submit(ctx, g, a.ID, core.Input{Type: "user.message", Text: "hello"}); err != nil {
			t.Fatal(err)
		}
		waitStatus(t, e, g, a.ID, "idle")
	}
	if f.opens.Load() != 1 {
		t.Fatalf("runner restarted between turns: %d", f.opens.Load())
	}
	b := create(t, e, g)
	if _, err := e.Submit(ctx, g, b.ID, core.Input{Type: "user.message", Text: "other"}); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, e, g, b.ID, "idle")
	if len(e.resident) != 1 || f.opens.Load() != 2 {
		t.Fatalf("residency not bounded: resident=%d opened=%d", len(e.resident), f.opens.Load())
	}
	if _, err := e.Submit(ctx, g, a.ID, core.Input{Type: "user.message", Text: "restored"}); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, e, g, a.ID, "idle")
	if f.opens.Load() != 3 {
		t.Fatal("evicted runner was not reopened")
	}
}

type closingRunner struct {
	testRunner
	closing, finish chan struct{}
	err             error
}

func (r *closingRunner) Close() error {
	close(r.closing)
	<-r.finish
	return r.err
}

func TestRunnerCleanupFailureIsReportedWithoutLosingCapacity(t *testing.T) {
	for _, evict := range []bool{false, true} {
		name := "drop"
		if evict {
			name = "evict"
		}
		t.Run(name, func(t *testing.T) {
			failure := errors.New("owned runtime cleanup failed")
			finished := make(chan struct{})
			close(finished)
			runner := &closingRunner{
				closing: make(chan struct{}),
				finish:  finished,
				err:     failure,
			}
			a := &entry{ready: finished, runner: runner}
			var output bytes.Buffer
			e := &Engine{
				opts:     Options{Logger: slog.New(slog.NewJSONHandler(&output, nil))},
				resident: make(chan struct{}, 1),
				entries:  map[string]*entry{"idle": a},
			}
			e.resident <- struct{}{}
			expectedResident := 0
			if evict {
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				if err := e.acquireRunner(ctx); err != nil {
					t.Fatal(err)
				}
				expectedResident = 1
			} else {
				e.dropRunner(a)
			}
			e.dropRunner(a)
			if a.runner != nil || len(e.resident) != expectedResident {
				t.Fatalf("cleanup lost runner capacity: attached=%v resident=%d", a.runner != nil, len(e.resident))
			}
			var record struct {
				Level string `json:"level"`
				Error string `json:"error"`
			}
			if err := json.Unmarshal(output.Bytes(), &record); err != nil {
				t.Fatalf("cleanup failure was not reported once: %q: %v", output.String(), err)
			}
			if record.Level != "ERROR" || record.Error != failure.Error() {
				t.Fatalf("cleanup failure was not preserved: %s", output.String())
			}
		})
	}
}

type waitingContext struct {
	context.Context
	waiting chan struct{}
	once    sync.Once
}

func (c *waitingContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

func TestEvictedRunnerSlotCannotBeStolenByWaitingExecution(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	runner := &closingRunner{closing: make(chan struct{}), finish: make(chan struct{})}
	ready := make(chan struct{})
	close(ready)
	e := &Engine{resident: make(chan struct{}, 1), entries: map[string]*entry{"idle": {ready: ready, runner: runner}}}
	e.resident <- struct{}{}
	first := make(chan error, 1)
	go func() { first <- e.acquireRunner(ctx) }()
	select {
	case <-runner.closing:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	waiter := &waitingContext{Context: ctx, waiting: make(chan struct{})}
	second := make(chan error, 1)
	go func() { second <- e.acquireRunner(waiter) }()
	select {
	case <-waiter.waiting:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	close(runner.finish)
	select {
	case err := <-first:
		if err != nil {
			t.Fatal(err)
		}
	case err := <-second:
		t.Fatalf("waiting execution stole the evicted runner's slot: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	<-e.resident
	select {
	case err := <-second:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	<-e.resident
}

func TestShutdownAndAdmissionDoNotDeadlock(t *testing.T) {
	e, _, g := setup(t)
	s := create(t, e, g)
	ctx := context.Background()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 30 {
			_, _ = e.Submit(ctx, g, s.ID, core.Input{Type: "user.message", Text: "hello"})
		}
	}()
	drain, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := e.Shutdown(drain); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-drain.Done():
		t.Fatal("admission deadlocked against shutdown")
	}
}
