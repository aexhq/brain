package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	core "github.com/aexhq/brain/services/brain/api"
)

func TestNativeBrainCallbackFailureStopsTurnAndPreservesPeer(t *testing.T) {
	for _, name := range []string{"codex", "opencode"} {
		t.Run(name, func(t *testing.T) {
			var requests atomic.Int32
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				n := requests.Add(1)
				tool := n == 1 || n == 3
				writeNativeResponse(t, w, tool)
			}))
			defer provider.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			script, err := filepath.Abs("../../runtimes/" + name + "/src/main.mjs")
			if err != nil {
				t.Fatal(err)
			}
			factory := Codex([]string{"node", script})
			if name == "opencode" {
				factory = OpenCode([]string{"node", script})
			}
			pool, err := NewHostPool(PoolLimits{})
			if err != nil {
				t.Fatal(err)
			}
			defer pool.Close()
			factory.Pool = pool
			opts := func() Options {
				return Options{Lifetime: ctx, SessionID: core.ID(), Dir: t.TempDir(), Config: core.Config{Model: "openai/gpt-4.1-mini", ReasoningEffort: "off"}, Provider: Provider{APIKey: "native-fixture-key", API: "openai-responses", BaseURL: provider.URL + "/v1"}, Tools: []core.Tool{{Name: "echo", Description: "Echo", InputSchema: json.RawMessage(`{"type":"object"}`)}}, Event: func(string, json.RawMessage) error { return nil }, Call: func(context.Context, core.Call) (core.Result, error) {
					return core.Result{}, errors.New("local Brain failure")
				}}
			}
			a, err := factory.Open(ctx, opts())
			if err != nil {
				t.Fatal(err)
			}
			defer a.Close()
			peer, err := factory.Open(ctx, opts())
			if err != nil {
				t.Fatal(err)
			}
			defer peer.Close()
			if a.(*attachment).host != peer.(*attachment).host {
				t.Fatal("native peers did not share a host")
			}
			if err := a.Prompt(ctx, core.Text{Text: "invoke echo"}); err == nil || core.ErrorCode(err) != core.Internal {
				t.Fatalf("Brain callback failure was swallowed: %v", err)
			}
			if requests.Load() != 1 {
				t.Fatalf("Brain failure continued inference: %d requests", requests.Load())
			}
			if err := peer.Prompt(ctx, core.Text{Text: "healthy peer"}); err != nil {
				t.Fatalf("peer was stopped by another turn's callback: %v", err)
			}
			if requests.Load() != 2 {
				t.Fatal("healthy peer did not complete its own request")
			}
			external := opts()
			external.Call = func(context.Context, core.Call) (core.Result, error) {
				return core.ToolError("external service denied the action", false), nil
			}
			toolError, err := factory.Open(ctx, external)
			if err != nil {
				t.Fatal(err)
			}
			defer toolError.Close()
			if err := toolError.Prompt(ctx, core.Text{Text: "invoke a denied external tool"}); err != nil {
				t.Fatalf("external tool error stopped the native loop: %v", err)
			}
			if requests.Load() != 4 {
				t.Fatal("external tool error did not return to the model once")
			}
			unrecorded := opts()
			unrecorded.Event = func(string, json.RawMessage) error { return errors.New("model start could not be recorded") }
			noDispatch, err := factory.Open(ctx, unrecorded)
			if err != nil {
				t.Fatal(err)
			}
			defer noDispatch.Close()
			if err := noDispatch.Prompt(ctx, core.Text{Text: "do not dispatch without acknowledgement"}); err == nil || core.ErrorCode(err) != core.Internal {
				t.Fatalf("rejected observation did not stop the turn: %v", err)
			}
			if requests.Load() != 4 {
				t.Fatal("model dispatched before its start was acknowledged")
			}
			if err := peer.Prompt(ctx, core.Text{Text: "peer remains usable after observation failure"}); err != nil {
				t.Fatal(err)
			}
			if requests.Load() != 5 {
				t.Fatal("observation failure stopped a compatible peer")
			}
		})
	}
}

func writeNativeResponse(t *testing.T, w http.ResponseWriter, tool bool) {
	t.Helper()
	w.Header().Set("Content-Type", "text/event-stream")
	sequence := 0
	send := func(kind string, data map[string]any) {
		data["type"], data["sequence_number"] = kind, sequence
		sequence++
		b, err := json.Marshal(data)
		if err != nil {
			t.Error(err)
			return
		}
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind, b)
	}
	response := map[string]any{"id": "resp_fixture", "object": "response", "created_at": 1, "status": "in_progress", "model": "gpt-4.1-mini", "output": []any{}, "usage": nil}
	send("response.created", map[string]any{"response": response})
	var item map[string]any
	if tool {
		item = map[string]any{"id": "fc_fixture", "type": "function_call", "call_id": "call_fixture", "name": "echo", "arguments": "", "status": "in_progress"}
		send("response.output_item.added", map[string]any{"output_index": 0, "item": item})
		send("response.function_call_arguments.delta", map[string]any{"output_index": 0, "item_id": item["id"], "delta": "{}"})
		send("response.function_call_arguments.done", map[string]any{"output_index": 0, "item_id": item["id"], "arguments": "{}"})
		item["arguments"] = "{}"
	} else {
		item = map[string]any{"id": "msg_fixture", "type": "message", "role": "assistant", "status": "in_progress", "content": []any{}}
		send("response.output_item.added", map[string]any{"output_index": 0, "item": item})
		part := map[string]any{"type": "output_text", "text": "", "annotations": []any{}}
		send("response.content_part.added", map[string]any{"output_index": 0, "item_id": item["id"], "content_index": 0, "part": part})
		send("response.output_text.delta", map[string]any{"output_index": 0, "item_id": item["id"], "content_index": 0, "delta": "healthy peer"})
		part["text"] = "healthy peer"
		item["content"] = []any{part}
		send("response.output_text.done", map[string]any{"output_index": 0, "item_id": item["id"], "content_index": 0, "text": "healthy peer"})
		send("response.content_part.done", map[string]any{"output_index": 0, "item_id": item["id"], "content_index": 0, "part": part})
	}
	item["status"] = "completed"
	send("response.output_item.done", map[string]any{"output_index": 0, "item": item})
	response["status"], response["output"] = "completed", []any{item}
	send("response.completed", map[string]any{"response": response})
}

func TestNativeCheckpointReopensWhilePeerKeepsSharedHostAlive(t *testing.T) {
	for _, name := range []string{"codex", "opencode"} {
		t.Run(name, func(t *testing.T) {
			var requests atomic.Int32
			credentials := map[string]string{"/v1/responses": "Bearer native-reopen-fixture"}
			peerStarted := make(chan chan struct{}, 1)
			for round := 0; round < 3; round++ {
				credentials[fmt.Sprintf("/round-%d/v1/responses", round)] = fmt.Sprintf("Bearer native-reopen-%d", round)
			}
			provider := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(io.LimitReader(r.Body, (1<<20)+1))
				if err != nil || len(body) > 1<<20 {
					t.Error("invalid bounded provider request")
					http.Error(w, "invalid fixture request", http.StatusBadRequest)
					return
				}
				expected, ok := credentials[r.URL.Path]
				if !ok || r.Header.Get("Authorization") != expected {
					t.Error("native request used another attachment's provider context")
					http.Error(w, "invalid fixture context", http.StatusForbidden)
					return
				}
				if requests.Add(1) > 6 {
					t.Error("unexpected native inference replay")
					http.Error(w, "fixture request limit", http.StatusTooManyRequests)
					return
				}
				if bytes.Contains(body, []byte("peer remains available")) {
					release := make(chan struct{})
					select {
					case peerStarted <- release:
					case <-r.Context().Done():
						return
					}
					select {
					case <-release:
					case <-r.Context().Done():
						return
					}
				}
				writeNativeResponse(t, w, false)
			}))
			provider.Config.ReadHeaderTimeout = time.Second
			provider.Config.ReadTimeout = 2 * time.Second
			provider.Config.WriteTimeout = 10 * time.Second
			provider.Config.MaxHeaderBytes = 8 << 10
			provider.Start()
			defer provider.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			script, err := filepath.Abs(filepath.Join("..", name, "src", "main.mjs"))
			if err != nil {
				t.Fatal(err)
			}
			pool, err := NewHostPool(PoolLimits{Hosts: 1, Starting: 1, ActiveTurns: 2})
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := pool.Close(); err != nil {
					t.Error(err)
				}
			}()
			factory := Codex([]string{"node", script})
			if name == "opencode" {
				factory = OpenCode([]string{"node", script})
			}
			factory.Pool = pool
			factory.MaxHosts, factory.MaxShared, factory.MaxActiveTurns = 1, 2, 2
			options := func() Options {
				return Options{
					Lifetime: ctx, SessionID: core.ID(), Dir: t.TempDir(),
					Config:   core.Config{Model: "openai/gpt-4.1-mini", ReasoningEffort: "off"},
					Provider: Provider{APIKey: "native-reopen-fixture", API: "openai-responses", BaseURL: provider.URL + "/v1"},
					Tools:    []core.Tool{}, Event: func(string, json.RawMessage) error { return nil },
				}
			}
			peer, err := factory.Open(ctx, options())
			if err != nil {
				t.Fatal(err)
			}
			hostDirectory := peer.(*attachment).host.directory
			baseline, err := os.ReadDir(hostDirectory)
			if err != nil {
				t.Fatal(err)
			}
			bad := options()
			checkpoint := "adapter.jsonl"
			if name == "opencode" {
				checkpoint = "session.jsonl"
			}
			if err := os.WriteFile(filepath.Join(bad.Dir, checkpoint), []byte("{"), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := factory.Open(ctx, bad); err == nil {
				t.Fatal("invalid checkpoint unexpectedly opened")
			}
			opts := options()
			for round := 0; round < 3; round++ {
				if name == "opencode" {
					opts.Provider.APIKey = fmt.Sprintf("native-reopen-%d", round)
					opts.Provider.BaseURL = fmt.Sprintf("%s/round-%d/v1", provider.URL, round)
				}
				var retired atomic.Bool
				opts.Event = func(string, json.RawMessage) error {
					if retired.Load() {
						return errors.New("callback belongs to a retired attachment")
					}
					return nil
				}
				subject, err := factory.Open(ctx, opts)
				if err != nil {
					t.Fatal(err)
				}
				if subject.(*attachment).host != peer.(*attachment).host {
					t.Fatal("restore did not reuse the existing shared process")
				}
				if err := subject.Prompt(ctx, core.Text{Text: "continue the saved session"}); err != nil {
					t.Fatalf("round %d: %v", round, err)
				}
				files, err := subject.Checkpoint(ctx)
				if err != nil || len(files) == 0 {
					t.Fatalf("round %d checkpoint: files=%d err=%v", round, len(files), err)
				}
				peerDone := make(chan error, 1)
				go func() { peerDone <- peer.Prompt(ctx, core.Text{Text: "peer remains available"}) }()
				var releasePeer chan struct{}
				select {
				case releasePeer = <-peerStarted:
				case err := <-peerDone:
					t.Fatalf("peer returned before the detach interleaving: %v", err)
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				if err := subject.Close(); err != nil {
					t.Fatalf("round %d close: %v", round, err)
				}
				retired.Store(true)
				if name == "opencode" {
					entries, err := os.ReadDir(hostDirectory)
					if err != nil || len(entries) != len(baseline) {
						t.Fatalf("retired native state was retained: entries=%v err=%v", entries, err)
					}
					for i, entry := range entries {
						if entry.Name() != baseline[i].Name() {
							t.Fatal("retired native directory remained in the shared process")
						}
					}
				}
				select {
				case err := <-peerDone:
					t.Fatalf("detaching a settled attachment ended its active peer: %v", err)
				default:
				}
				close(releasePeer)
				select {
				case err := <-peerDone:
					if err != nil {
						t.Fatalf("round %d peer: %v", round, err)
					}
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
			if err := peer.Close(); err != nil {
				t.Fatal(err)
			}
			if requests.Load() != 6 {
				t.Fatalf("native outcomes do not reconcile: %d requests", requests.Load())
			}
		})
	}
}

func TestNativeOwnedHostFailureWithConcurrentSessions(t *testing.T) {
	for _, name := range []string{"codex", "opencode"} {
		t.Run(name, func(t *testing.T) { testNativeOwnedHostFailure(t, name) })
	}
}

func testNativeOwnedHostFailure(t *testing.T, name string) {
	started := make(chan struct{}, 4)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		started <- struct{}{}
		<-r.Context().Done()
	}))
	defer provider.Close()
	script, err := filepath.Abs("../../runtimes/" + name + "/src/main.mjs")
	if err != nil {
		t.Fatal(err)
	}
	pool, err := NewHostPool(PoolLimits{})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	f := Codex([]string{"node", script})
	if name == "opencode" {
		f = OpenCode([]string{"node", script})
	}
	f.Pool = pool
	f.MaxShared = 2
	f.MaxActiveTurns = 2
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	opts := func() Options {
		return Options{Lifetime: ctx, SessionID: core.ID(), Dir: t.TempDir(), Config: core.Config{Model: "openai/gpt-4.1-mini", ReasoningEffort: "off"}, Provider: Provider{APIKey: "native-fixture-key", API: "openai-responses", BaseURL: provider.URL + "/v1"}, Tools: []core.Tool{}, Event: func(string, json.RawMessage) error { return nil }}
	}
	a, err := f.Open(ctx, opts())
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := f.Open(ctx, opts())
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if a.(*attachment).host != b.(*attachment).host {
		t.Fatal("compatible native threads did not share their host")
	}
	done := make(chan error, 2)
	go func() { done <- a.Prompt(ctx, core.Text{Text: "hold"}) }()
	go func() { done <- b.Prompt(ctx, core.Text{Text: "hold"}) }()
	for range 2 {
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	if err := a.(*attachment).host.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		select {
		case err := <-done:
			if err == nil {
				t.Fatal("native host loss returned success")
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	select {
	case <-a.(*attachment).host.stopped:
	case <-ctx.Done():
		t.Fatal("native host cleanup did not finish")
	}
	recovered, err := f.Open(ctx, opts())
	if err != nil {
		t.Fatal(err)
	}
	defer recovered.Close()
	select {
	case <-started:
		t.Fatal("reopening native host continued inference")
	default:
	}
}
