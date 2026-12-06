package tools

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	core "github.com/aexhq/brain/services/brain/api"
)

type progressExecutor struct {
	bridge     *Bridge
	credential ExecutorCredential
	connection *Connection
	handler    Handler
	scope      core.ToolScope
}

func newProgressExecutor(t *testing.T, b *Bridge) progressExecutor {
	t.Helper()
	tool := core.Tool{Name: "lookup", Description: "Lookup", InputSchema: json.RawMessage(`{"type":"object"}`)}
	credential, err := b.Register("fixture", ExecutorRegistration{Binding: "runtime", Tools: []core.Tool{tool}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	c, err := b.Attach(credential.ID)
	if err != nil {
		t.Fatal(err)
	}
	binding := core.ToolBinding{Alias: "runtime", Executor: credential.ID, Runtime: []core.Tool{tool}}
	s := core.Session{ID: core.ID(), Tenant: "fixture", Config: core.Config{Bindings: []core.ToolBinding{binding}}}
	bindings, err := b.Resolve(s, binding, core.ID())
	if err != nil {
		t.Fatal(err)
	}
	return progressExecutor{b, credential, c, bindings[0].Handler, core.ToolScope{Tenant: s.Tenant, Session: s.ID}}
}

func receiveBridge[T any](t *testing.T, ctx context.Context, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-ctx.Done():
		t.Fatal("bridge operation blocked: ", ctx.Err())
		var zero T
		return zero
	}
}

func (e progressExecutor) start(t *testing.T, ctx context.Context, id string, progress func(json.RawMessage)) <-chan core.Result {
	t.Helper()
	result := make(chan core.Result, 1)
	scope := e.scope
	scope.Call = id
	go func() {
		result <- e.handler(ctx, Request{ToolScope: scope, Arguments: json.RawMessage(`{}`)}, progress)
	}()
	if command := receiveBridge(t, ctx, e.connection.Commands); command.Type != "call" || command.CallID != id {
		t.Fatalf("unexpected executor command: %+v", command)
	}
	return result
}

func (e progressExecutor) reply(t *testing.T, ctx context.Context, reply Reply) error {
	t.Helper()
	returned := make(chan error, 1)
	reply.Connection = e.connection.ID
	go func() { returned <- e.bridge.Reply(e.credential.ID, reply) }()
	return receiveBridge(t, ctx, returned)
}

func TestBlockedProgressDoesNotBlockIndependentResultsOrFirstTerminalCommit(t *testing.T) {
	b := NewBridge(2)
	t.Cleanup(b.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	slow, peer := newProgressExecutor(t, b), newProgressExecutor(t, b)
	entered, release := make(chan struct{}), make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	t.Cleanup(finish)
	result := slow.start(t, ctx, "slow", func(json.RawMessage) { close(entered); <-release })
	progress := make(chan error, 1)
	go func() {
		progress <- b.Reply(slow.credential.ID, Reply{Connection: slow.connection.ID, CallID: "slow", Progress: json.RawMessage(`{}`)})
	}()
	receiveBridge(t, ctx, entered)
	if err := slow.reply(t, ctx, Reply{CallID: "slow", Progress: json.RawMessage(`{}`)}); core.ErrorCode(err) != core.Overloaded {
		t.Fatalf("concurrent progress was not explicitly bounded: %v", err)
	}
	peerResult := peer.start(t, ctx, "independent", nil)
	terminal := &core.Result{Content: []core.Content{{Type: "text", Text: "committed"}}}
	if err := peer.reply(t, ctx, Reply{CallID: "independent", Result: terminal}); err != nil {
		t.Fatal(err)
	}
	if got := receiveBridge(t, ctx, peerResult); got.IsError {
		t.Fatalf("independent result failed: %+v", got)
	}
	if err := slow.reply(t, ctx, Reply{CallID: "slow", Result: terminal}); err != nil {
		t.Fatal(err)
	}
	if got := receiveBridge(t, ctx, result); got.IsError || got.Content[0].Text != "committed" {
		t.Fatalf("terminal result was changed: %+v", got)
	}
	if err := slow.reply(t, ctx, Reply{CallID: "slow", Result: &core.Result{IsError: true}}); core.ErrorCode(err) != core.Conflict {
		t.Fatalf("duplicate terminal result accepted: %v", err)
	}
	if err := slow.reply(t, ctx, Reply{CallID: "slow", Progress: json.RawMessage(`{}`)}); core.ErrorCode(err) != core.Conflict {
		t.Fatalf("new progress accepted after completion: %v", err)
	}
	finish()
	if err := receiveBridge(t, ctx, progress); err != nil {
		t.Fatalf("previously admitted progress changed terminal ownership: %v", err)
	}
}

func TestProgressBudgetSurvivesRevocationAndRecoversAfterCallbackReturns(t *testing.T) {
	b := NewBridge(1)
	t.Cleanup(b.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	old := newProgressExecutor(t, b)
	entered, release := make(chan struct{}), make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	t.Cleanup(finish)
	result := old.start(t, ctx, "old", func(json.RawMessage) { close(entered); <-release })
	progress := make(chan error, 1)
	go func() {
		progress <- b.Reply(old.credential.ID, Reply{Connection: old.connection.ID, CallID: "old", Progress: json.RawMessage(`{}`)})
	}()
	receiveBridge(t, ctx, entered)
	unregistered := make(chan struct{})
	go func() { b.Unregister(old.credential.ID); close(unregistered) }()
	receiveBridge(t, ctx, unregistered)
	if got := receiveBridge(t, ctx, result); !got.IsError || !got.UnknownOutcome {
		t.Fatalf("revoked dispatched call did not retain uncertainty: %+v", got)
	}
	current := newProgressExecutor(t, b)
	updates := 0
	result = current.start(t, ctx, "current", func(json.RawMessage) { updates++ })
	if err := current.reply(t, ctx, Reply{CallID: "current", Progress: json.RawMessage(`{}`)}); core.ErrorCode(err) != core.Overloaded {
		t.Fatalf("revocation freed a still-running callback's capacity: %v", err)
	}
	if updates != 0 {
		t.Fatal("overloaded progress was executed")
	}
	if err := current.reply(t, ctx, Reply{CallID: "current", Result: &core.Result{}}); err != nil {
		t.Fatal(err)
	}
	if got := receiveBridge(t, ctx, result); got.IsError {
		t.Fatal(got)
	}
	finish()
	if err := receiveBridge(t, ctx, progress); err != nil {
		t.Fatal(err)
	}
	result = current.start(t, ctx, "recovered", func(json.RawMessage) { updates++ })
	if err := current.reply(t, ctx, Reply{CallID: "recovered", Progress: json.RawMessage(`{}`)}); err != nil || updates != 1 {
		t.Fatalf("progress capacity did not recover: updates=%d error=%v", updates, err)
	}
	if err := old.reply(t, ctx, Reply{CallID: "old", Result: &core.Result{}}); core.ErrorCode(err) != core.Conflict {
		t.Fatalf("stale executor result accepted: %v", err)
	}
	if err := current.reply(t, ctx, Reply{CallID: "recovered", Result: &core.Result{}}); err != nil {
		t.Fatal(err)
	}
	if got := receiveBridge(t, ctx, result); got.IsError {
		t.Fatal(got)
	}
}

func TestProgressResultCancellationAndRevocationRaces(t *testing.T) {
	for _, mode := range []string{"detach", "unregister", "close"} {
		t.Run(mode, func(t *testing.T) {
			ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
			defer stop()
			for range 16 {
				b := NewBridge(1)
				t.Cleanup(b.Close)
				e := newProgressExecutor(t, b)
				callCtx, cancel := context.WithCancel(ctx)
				entered, release := make(chan struct{}), make(chan struct{})
				finish := sync.OnceFunc(func() { close(release) })
				t.Cleanup(finish)
				result := e.start(t, callCtx, "racing", func(json.RawMessage) { close(entered); <-release })
				progress := make(chan error, 1)
				go func() {
					progress <- b.Reply(e.credential.ID, Reply{Connection: e.connection.ID, CallID: "racing", Progress: json.RawMessage(`{}`)})
				}()
				receiveBridge(t, ctx, entered)
				for len(e.connection.Commands) < cap(e.connection.Commands) {
					e.connection.Commands <- Command{Type: "ping"}
				}
				start, ended := make(chan struct{}), make(chan error, 3)
				go func() {
					<-start
					ended <- b.Reply(e.credential.ID, Reply{Connection: e.connection.ID, CallID: "racing", Result: &core.Result{}})
				}()
				go func() { <-start; cancel(); ended <- nil }()
				go func() {
					<-start
					switch mode {
					case "detach":
						b.Detach(e.credential.ID, e.connection)
					case "unregister":
						b.Unregister(e.credential.ID)
					case "close":
						b.Close()
					}
					ended <- nil
				}()
				close(start)
				for range 3 {
					if err := receiveBridge(t, ctx, ended); err != nil && core.ErrorCode(err) != core.Conflict {
						t.Fatalf("unexpected raced reply: %v", err)
					}
				}
				if got := receiveBridge(t, ctx, result); got.IsError && !got.UnknownOutcome {
					t.Fatalf("dispatched action lost its uncertain outcome: %+v", got)
				}
				finish()
				if err := receiveBridge(t, ctx, progress); err != nil {
					t.Fatal(err)
				}
				if err := e.reply(t, ctx, Reply{CallID: "racing", Result: &core.Result{}}); core.ErrorCode(err) != core.Conflict {
					t.Fatalf("revoked terminal ownership was revived: %v", err)
				}
				b.Close()
			}
		})
	}
}
