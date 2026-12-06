package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	core "github.com/aexhq/brain/services/brain/api"
	storage "github.com/aexhq/brain/services/storage/api"
	"github.com/aexhq/brain/services/tools/api"
	tools "github.com/aexhq/brain/services/tools/registry"
)

func TestRPCDoesNotWriteLateProgressAfterTerminalResponse(t *testing.T) {
	var late func(json.RawMessage)
	tool := core.Tool{Name: "lookup", Description: "Lookup", InputSchema: json.RawMessage(`{"type":"object"}`)}
	registry, err := tools.New([]tools.Binding{{
		Tool: tool, Tenants: []string{"fixture"},
		Handler: func(_ context.Context, _ tools.Request, progress func(json.RawMessage)) core.Result {
			progress(json.RawMessage(`{"stage":"before"}`))
			late = progress
			return core.Result{Content: []core.Content{{Type: "text", Text: "committed"}}}
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	s := core.Session{ID: core.ID(), Tenant: "fixture", Config: core.Config{Tools: []string{tool.Name}}}
	if err := registry.Bind(context.Background(), &s, core.ID()); err != nil {
		t.Fatal(err)
	}
	owner := core.ID()
	state := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(storage.Response{Record: &storage.Record{Session: s, Owner: owner, Epoch: 1}})
	}))
	defer state.Close()
	srv := &Server{Registry: registry, Token: "fixture-service-token", Storage: &storage.Client{URL: state.URL, Token: "fixture-storage-token"}}
	call := core.Call{ID: core.ID(), Name: tool.Name, Arguments: json.RawMessage(`{}`)}
	input := api.Request{
		Operation: "invoke", Tenant: s.Tenant, Session: s,
		Scope: core.ToolScope{Tenant: s.Tenant, Session: s.ID, Call: call.ID, Owner: owner, Epoch: 1},
		Call:  call,
	}
	body, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/rpc", bytes.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+srv.Token)
	response := httptest.NewRecorder()
	srv.rpc(response, request)
	before := response.Body.String()
	decoder := json.NewDecoder(bytes.NewReader(response.Body.Bytes()))
	var progress, terminal api.Frame
	if err := decoder.Decode(&progress); err != nil || len(progress.Progress) == 0 || progress.Done {
		t.Fatalf("ordinary progress changed: %+v, %v", progress, err)
	}
	if err := decoder.Decode(&terminal); err != nil || !terminal.Done || terminal.Result == nil || terminal.Result.IsError || terminal.Result.Content[0].Text != "committed" {
		t.Fatalf("terminal result changed: %+v, %v", terminal, err)
	}
	if late == nil {
		t.Fatal("fixture did not capture an in-flight progress callback")
	}
	late(json.RawMessage(`{"stage":"late"}`))
	if response.Body.String() != before {
		t.Fatal("an in-flight callback wrote to a response after its handler returned")
	}
}
