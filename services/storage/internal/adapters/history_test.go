package adapters_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aexhq/brain/services/storage/internal/adapters"
	"github.com/anishathalye/porcupine"
)

type objectCall struct {
	key, kind, value string
	condition        adapters.Condition
}

type objectReply struct{ value, version, code string }
type objectState struct{ value, version string }

// Each key is a register. Conditional mutations inspect the current version at
// their linearization point; deletion makes it absent, not a versioned tombstone.
func objectModel() porcupine.Model {
	return porcupine.Model{
		Partition: func(history []porcupine.Operation) [][]porcupine.Operation {
			keys := map[string][]porcupine.Operation{}
			for _, operation := range history {
				key := operation.Input.(objectCall).key
				keys[key] = append(keys[key], operation)
			}
			partitions := make([][]porcupine.Operation, 0, len(keys))
			for _, operations := range keys {
				partitions = append(partitions, operations)
			}
			return partitions
		},
		Init:  func() any { return objectState{} },
		Equal: func(a, b any) bool { return a.(objectState) == b.(objectState) },
		Step: func(state, input, output any) (bool, any) {
			s, in, out := state.(objectState), input.(objectCall), output.(objectReply)
			switch in.kind {
			case "get":
				want := objectReply{value: s.value, version: s.version}
				if s.version == "" {
					want.code = "missing"
				}
				return out == want, s
			case "put":
				conflict := in.condition.CreateOnly && s.version != "" ||
					in.condition.Version != "" && in.condition.Version != s.version
				if conflict {
					return out == (objectReply{code: "conflict"}), s
				}
				valid := out.code == "" && out.value == in.value &&
					out.version != "" && out.version != s.version
				return valid, objectState{value: in.value, version: out.version}
			case "delete":
				return out == (objectReply{}), objectState{}
			default:
				return false, s
			}
		},
	}
}

func TestObjectHistoryOracle(t *testing.T) {
	create := porcupine.Operation{
		Input: objectCall{kind: "put", value: "first", condition: adapters.Condition{CreateOnly: true}},
		Call:  1, Output: objectReply{value: "first", version: "v1"}, Return: 2,
	}
	update := porcupine.Operation{
		Input: objectCall{kind: "put", value: "next", condition: adapters.Condition{Version: "v1"}},
		Call:  3, Output: objectReply{value: "next", version: "v2"}, Return: 6,
	}
	cases := []struct {
		name string
		tail []porcupine.Operation
		want porcupine.CheckResult
	}{
		{"two_conditional_winners", []porcupine.Operation{
			update,
			{Input: objectCall{kind: "put", value: "other", condition: adapters.Condition{Version: "v1"}},
				Call: 4, Output: objectReply{value: "other", version: "v3"}, Return: 5},
		}, porcupine.Illegal},
		{"stale_read_after_update", []porcupine.Operation{
			update,
			{Input: objectCall{kind: "get"}, Call: 7, Output: objectReply{value: "first", version: "v1"}, Return: 8},
		}, porcupine.Illegal},
		{"read_after_delete", []porcupine.Operation{
			{Input: objectCall{kind: "delete"}, Call: 3, Output: objectReply{}, Return: 4},
			{Input: objectCall{kind: "get"}, Call: 5, Output: objectReply{value: "first", version: "v1"}, Return: 6},
		}, porcupine.Illegal},
		{"read_overlapping_update", []porcupine.Operation{
			update,
			{Input: objectCall{kind: "get"}, Call: 4, Output: objectReply{value: "first", version: "v1"}, Return: 5},
		}, porcupine.Ok},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			history := append([]porcupine.Operation{create}, tc.tail...)
			if got := porcupine.CheckOperationsTimeout(objectModel(), history, time.Second); got != tc.want {
				t.Fatalf("checker returned %s, want %s", got, tc.want)
			}
		})
	}
}

func TestAdapterConcurrentOperationHistories(t *testing.T) {
	for name, factory := range localFactories() {
		t.Run(name, func(t *testing.T) {
			store := factory(t)
			t.Cleanup(func() {
				if err := store.Close(); err != nil {
					t.Error(err)
				}
			})
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			var clock atomic.Int64
			record := func(client int, in objectCall) porcupine.Operation {
				call := clock.Add(1)
				var object adapters.Object
				var err error
				switch in.kind {
				case "get":
					object, err = store.Get(ctx, in.key)
				case "put":
					object, err = store.Put(ctx, in.key, []byte(in.value), in.condition)
				case "delete":
					err = store.Delete(ctx, in.key)
				}
				out := objectReply{value: string(object.Data), version: object.Version}
				if errors.Is(err, adapters.ErrNotFound) {
					out.code = "missing"
				} else if errors.Is(err, adapters.ErrConflict) {
					out.code = "conflict"
				} else if err != nil {
					out.code = "unexpected"
					t.Errorf("%s: %v", in.kind, err)
				}
				return porcupine.Operation{ClientId: client, Input: in, Call: call, Output: out, Return: clock.Add(1)}
			}
			for round := range 3 {
				const clients, keys = 32, 4
				history := make([]porcupine.Operation, clients*3+keys)
				start := make(chan struct{})
				var workers sync.WaitGroup
				for client := range clients {
					workers.Go(func() {
						<-start
						key := fmt.Sprintf("tenant/history-%d-%d", round, client%keys)
						history[client*3] = record(client, objectCall{key: key, kind: "get"})
						read := history[client*3].Output.(objectReply)
						write := objectCall{key: key, kind: "put", value: fmt.Sprint(client)}
						if read.code == "missing" {
							write.condition.CreateOnly = true
						} else {
							write.condition.Version = read.version
						}
						switch client % 7 {
						case 0:
							write.condition = adapters.Condition{}
						case 1:
							write.kind = "delete"
						case 2:
							write.condition = adapters.Condition{CreateOnly: true}
						}
						history[client*3+1] = record(client, write)
						history[client*3+2] = record(client, objectCall{key: key, kind: "get"})
					})
				}
				close(start)
				workers.Wait()
				for key := range keys {
					history[clients*3+key] = record(clients, objectCall{
						key: fmt.Sprintf("tenant/history-%d-%d", round, key), kind: "get",
					})
				}
				if got := porcupine.CheckOperationsTimeout(objectModel(), history, 2*time.Second); got != porcupine.Ok {
					t.Fatalf("round %d: non-linearizable or inconclusive history (%s): %+v", round, got, history)
				}
			}
		})
	}
}

func TestAdapterRejectsVersionAfterDeleteAndIdenticalRecreate(t *testing.T) {
	for name, factory := range localFactories() {
		t.Run(name, func(t *testing.T) {
			store := factory(t)
			t.Cleanup(func() {
				if err := store.Close(); err != nil {
					t.Error(err)
				}
			})
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			old, err := store.Put(ctx, "tenant/recreated", []byte("same"), adapters.Condition{CreateOnly: true})
			if err != nil {
				t.Fatal(err)
			}
			if err := store.Delete(ctx, old.Key); err != nil {
				t.Fatal(err)
			}
			current, err := store.Put(ctx, old.Key, old.Data, adapters.Condition{CreateOnly: true})
			if err != nil || current.Version == old.Version {
				t.Fatalf("recreated object reused its deleted version: %+v %v", current, err)
			}
			if _, err := store.Put(ctx, old.Key, []byte("stale"), adapters.Condition{Version: old.Version}); !errors.Is(err, adapters.ErrConflict) {
				t.Fatalf("stale version after recreation: %v", err)
			}
			got, err := store.Get(ctx, old.Key)
			if err != nil || got.Version != current.Version || string(got.Data) != "same" {
				t.Fatalf("stale write changed the recreated object: %+v %v", got, err)
			}
		})
	}
}
