package server_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	core "github.com/aexhq/brain/services/brain/api"
	"github.com/aexhq/brain/services/storage/api"
	"github.com/aexhq/brain/services/storage/internal/adapters"
	"github.com/aexhq/brain/services/storage/internal/adapters/memory"
)

func TestConcurrentOwnershipClaimsAndLatePublisher(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	objects, heads := memory.New(), memory.New()
	_, records := service(t, objects, heads)
	old := api.Identity{Tenant: "tenant", Session: "handoff", Owner: "old", Epoch: 1}
	initial, err := records.Put(ctx, old, api.Record{
		Tenant: old.Tenant, Session: core.Session{ID: old.Session, Status: "idle"},
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := records.Flush(ctx, old); err != nil {
		t.Fatal(err)
	}
	_, stale := service(t, objects, heads)
	if _, err := stale.Get(ctx, old); err != nil {
		t.Fatal(err)
	}
	const contenders = 32
	claims := make([]api.Record, contenders)
	failures := make([]error, contenders)
	start := make(chan struct{})
	var workers sync.WaitGroup
	for contender := range contenders {
		workers.Go(func() {
			<-start
			next := old
			next.Owner, next.Epoch = fmt.Sprintf("owner-%d", contender), 2
			claims[contender], failures[contender] = records.Claim(ctx, next)
		})
	}
	close(start)
	workers.Wait()
	var winner api.Record
	winners := 0
	for contender, err := range failures {
		if err == nil {
			winner = claims[contender]
			winners++
		} else if core.ErrorCode(err) != core.Conflict {
			t.Fatal(err)
		}
	}
	if winners != 1 || winner.Epoch != 2 || winner.Revision != initial.Revision+1 {
		t.Fatalf("claims admitted %d winners: %+v", winners, winner)
	}
	if _, err := records.Put(ctx, old, initial, initial.Revision); core.ErrorCode(err) != core.Conflict {
		t.Fatalf("old owner was not fenced on its Storage partition: %v", err)
	}
	next := old
	next.Owner, next.Epoch = winner.Owner, winner.Epoch
	winner.Session.Status = "closed"
	winner.Deleted = true
	winner, err = records.Put(ctx, next, winner, winner.Revision)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := records.Flush(ctx, next); err != nil {
		t.Fatal(err)
	}
	// Placement must stop the old partition. Its stale local cache is not a
	// fleet lease; a delayed publication must still lose the external CAS.
	if _, err := stale.Put(ctx, old, initial, initial.Revision); err != nil {
		t.Fatal(err)
	}
	if _, err := stale.Flush(ctx, old); !errors.Is(err, adapters.ErrConflict) {
		t.Fatalf("late publisher replaced the new owner's tombstone: %v", err)
	}
	_, recovered := service(t, objects, heads)
	got, err := recovered.Get(ctx, next)
	if err != nil || got.Owner != winner.Owner || got.Epoch != winner.Epoch ||
		got.Revision != winner.Revision || !got.Deleted {
		t.Fatalf("cold recovery lost the winning tombstone: %+v %v", got, err)
	}
	next.Epoch++
	if _, err := recovered.Claim(ctx, next); core.ErrorCode(err) != core.Conflict {
		t.Fatalf("claim resurrected a deleted session: %v", err)
	}
}

func TestReplicationRecoversLostAcknowledgementAfterLocalAdvance(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	heads := &lostAcknowledgement{Adapter: memory.New(), lose: true}
	objects := memory.New()
	_, records := service(t, objects, heads)
	identity := api.Identity{Tenant: "tenant", Session: "advance", Owner: "owner", Epoch: 1}
	record, err := records.Put(ctx, identity, api.Record{
		Tenant: identity.Tenant, Session: core.Session{ID: identity.Session, Status: "idle"},
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := records.Flush(ctx, identity); err == nil {
		t.Fatal("fixture did not lose the committed acknowledgement")
	}
	record.Session.Status = "closed"
	record, err = records.Put(ctx, identity, record, record.Revision)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := records.Flush(ctx, identity); err != nil {
		t.Fatalf("same-owner recovery could not advance its committed history: %v", err)
	}
	_, recovered := service(t, objects, heads)
	got, err := recovered.Get(ctx, identity)
	if err != nil || got.Revision != record.Revision || got.Session.Status != "closed" {
		t.Fatalf("cold recovery lost the later revision: %+v %v", got, err)
	}
}
