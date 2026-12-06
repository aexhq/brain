package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	core "github.com/aexhq/brain/services/brain/api"
	"github.com/aexhq/brain/services/tools/api"
	tools "github.com/aexhq/brain/services/tools/registry"
)

func TestBindingRPCRollbackIsScopedToItsCreationAttempt(t *testing.T) {
	registry, err := tools.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	bridge := tools.NewBridge(4)
	defer bridge.Close()
	registry.Runtime = bridge
	srv := &Server{Registry: registry, Token: "test-service-token"}
	endpoint := httptest.NewServer(http.HandlerFunc(srv.rpc))
	defer endpoint.Close()
	client := &api.Client{URL: endpoint.URL, Token: srv.Token}
	ctx := context.Background()
	tool := core.Tool{Name: "lookup", Description: "Lookup", InputSchema: json.RawMessage(`{"type":"object"}`)}
	credential, err := bridge.Register("one", tools.ExecutorRegistration{Binding: "runtime", Tools: []core.Tool{tool}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	connection, err := bridge.Attach(credential.ID)
	if err != nil {
		t.Fatal(err)
	}
	session := core.Session{ID: core.ID(), Tenant: "one", Config: core.Config{Bindings: []core.ToolBinding{{
		Alias: "runtime", Executor: credential.ID, Runtime: []core.Tool{tool},
	}}}}
	if err := client.Bind(ctx, &session, ""); core.ErrorCode(err) != core.Invalid {
		t.Fatalf("unscoped admission accepted: %v", err)
	}
	admission := core.ID()
	if err := client.Bind(ctx, &session, admission); err != nil {
		t.Fatal(err)
	}
	other := core.ID()
	if err := client.Bind(ctx, &session, other); core.ErrorCode(err) != core.Conflict {
		t.Fatalf("another creation reused the executor: %v", err)
	}
	client.Rollback("one", session.ID, other)
	client.Rollback("other", session.ID, admission)
	client.Rollback("one", core.ID(), admission)
	if _, _, valid := bridge.Authenticate(credential.Token); !valid {
		t.Fatal("unrelated rollback revoked the executor")
	}
	client.Rollback("one", session.ID, admission)
	if _, _, valid := bridge.Authenticate(credential.Token); valid {
		t.Fatal("own rollback did not revoke the executor")
	}
	select {
	case <-connection.Done:
	default:
		t.Fatal("own rollback did not disconnect the executor")
	}
}
