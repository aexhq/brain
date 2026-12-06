package session

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	core "github.com/aexhq/brain/services/brain/api"
	tools "github.com/aexhq/brain/services/tools/registry"
)

func creationExecutor(t *testing.T, bridge *tools.Bridge, tenant, id string) (core.CreateSession, tools.ExecutorCredential, *tools.Connection) {
	t.Helper()
	tool := core.Tool{Name: "lookup", Description: "Lookup", InputSchema: json.RawMessage(`{"type":"object"}`)}
	credential, err := bridge.Register(tenant, tools.ExecutorRegistration{Binding: "runtime", Tools: []core.Tool{tool}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	connection, err := bridge.Attach(credential.ID)
	if err != nil {
		t.Fatal(err)
	}
	return core.CreateSession{
		ID: id, Harness: "pi",
		Config: core.Config{Model: "test/model", Bindings: []core.ToolBinding{{
			Alias: "runtime", Executor: credential.ID, Runtime: []core.Tool{tool},
		}}},
	}, credential, connection
}

func TestRejectedDuplicateCreationPreservesExistingExecutor(t *testing.T) {
	e, _, grant := setup(t)
	bridge := tools.NewBridge(4)
	t.Cleanup(bridge.Close)
	e.opts.Tools.(*tools.Registry).Runtime = bridge
	input, credential, connection := creationExecutor(t, bridge, grant.Tenant, core.ID())
	ctx := context.Background()
	if _, err := e.Create(ctx, grant, input); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Create(ctx, grant, input); core.ErrorCode(err) != core.Conflict {
		t.Fatalf("duplicate creation: %v", err)
	}
	saved, err := e.Get(ctx, grant, input.ID)
	if err != nil || saved.Status != "idle" {
		t.Fatalf("original session: %v %v", saved, err)
	}
	if _, _, valid := bridge.Authenticate(credential.Token); !valid {
		t.Fatal("duplicate creation revoked the original executor")
	}
	select {
	case <-connection.Done:
		t.Fatal("duplicate creation disconnected the original executor")
	default:
	}
}

type blockedCreation struct {
	Repository
	executor string
	entered  chan struct{}
	release  chan struct{}
}

func (s *blockedCreation) Create(ctx context.Context, session core.Session) error {
	if session.Config.Bindings[0].Executor == s.executor {
		close(s.entered)
		select {
		case <-s.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return s.Repository.Create(ctx, session)
}

func TestLosingConcurrentCreationReleasesOnlyItsOwnExecutor(t *testing.T) {
	e, _, grant := setup(t)
	bridge := tools.NewBridge(4)
	t.Cleanup(bridge.Close)
	e.opts.Tools.(*tools.Registry).Runtime = bridge
	id := core.ID()
	loser, losingCredential, losingConnection := creationExecutor(t, bridge, grant.Tenant, id)
	winner, winningCredential, winningConnection := creationExecutor(t, bridge, grant.Tenant, id)
	gate := &blockedCreation{Repository: e.opts.Store, executor: losingCredential.ID, entered: make(chan struct{}), release: make(chan struct{})}
	e.opts.Store = gate
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rejected := make(chan error, 1)
	go func() {
		_, err := e.Create(ctx, grant, loser)
		rejected <- err
	}()
	select {
	case <-gate.entered:
	case <-ctx.Done():
		t.Fatal("losing creation did not reach persistence")
	}
	if _, err := e.Create(ctx, grant, winner); err != nil {
		t.Fatal(err)
	}
	close(gate.release)
	if err := <-rejected; err == nil {
		t.Fatal("duplicate session persisted")
	}
	if _, _, valid := bridge.Authenticate(winningCredential.Token); !valid {
		t.Fatal("losing creation revoked the winning executor")
	}
	select {
	case <-winningConnection.Done:
		t.Fatal("losing creation disconnected the winning executor")
	default:
	}
	if _, _, valid := bridge.Authenticate(losingCredential.Token); valid {
		t.Fatal("failed creation retained its own executor")
	}
	select {
	case <-losingConnection.Done:
	default:
		t.Fatal("failed creation left its own connection attached")
	}
	saved, err := e.Get(ctx, grant, id)
	if err != nil || saved.Config.Bindings[0].Executor != winningCredential.ID {
		t.Fatalf("winning session changed: %v %v", saved, err)
	}
}
