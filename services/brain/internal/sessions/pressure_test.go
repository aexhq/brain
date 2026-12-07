package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	core "github.com/aexhq/brain/services/brain/api"
)

func TestBurstRejectionRetainsEveryAcceptedInputAndRecoversRejectedKeys(t *testing.T) {
	e, factory, grant := setup(t)
	s := create(t, e, grant)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	first, err := e.Submit(ctx, grant, s.ID, core.Input{Type: "user.message", Text: "block", Key: "active"})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-factory.started:
	case <-ctx.Done():
		t.Fatal("blocking turn did not start")
	}
	type outcome struct {
		input core.Input
		event core.Event
		err   error
	}
	results := make([]outcome, 64)
	start := make(chan struct{})
	var writers sync.WaitGroup
	for i := range results {
		writers.Go(func() {
			<-start
			input := core.Input{Type: "user.message", Text: "queued", Key: fmt.Sprintf("burst-%d", i)}
			event, err := e.Submit(ctx, grant, s.ID, input)
			results[i] = outcome{input, event, err}
		})
	}
	close(start)
	writers.Wait()
	accepted := map[string]bool{first.ID: true}
	var rejected []core.Input
	for _, result := range results {
		switch {
		case result.err == nil:
			accepted[result.event.ID] = true
		case core.ErrorCode(result.err) == core.Overloaded:
			rejected = append(rejected, result.input)
		default:
			t.Fatalf("unexpected burst outcome: %v", result.err)
		}
	}
	if len(accepted) != 2 || len(rejected) != 63 {
		t.Fatalf("queue bound not preserved: accepted=%d rejected=%d", len(accepted), len(rejected))
	}
	if err := e.Interrupt(ctx, grant, s.ID); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, e, grant, s.ID, "interrupted")
	log, release, err := e.Log(ctx, grant, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	events, err := log.Read("", 1000, -1)
	if err != nil {
		t.Fatal(err)
	}
	terminal := make(map[string]int)
	inputs := 0
	for _, event := range events {
		if event.Type == "user.message" {
			inputs++
			if !accepted[event.ID] {
				t.Fatal("a rejected input entered retained history")
			}
		}
		if event.Type == "session.error" {
			terminal[event.InputID]++
		}
	}
	if inputs != len(accepted) || len(terminal) != len(accepted) {
		t.Fatalf("missing accepted/terminal evidence: inputs=%d terminal=%v", inputs, terminal)
	}
	for id := range accepted {
		if terminal[id] != 1 {
			t.Fatalf("accepted input %s has %d terminal errors", id, terminal[id])
		}
	}
	if _, err := e.Resume(ctx, grant, s.ID); err != nil {
		t.Fatal(err)
	}
	retry := rejected[0]
	retry.Text = "recovered"
	if _, err := e.Submit(ctx, grant, s.ID, retry); err != nil {
		t.Fatalf("rejected key was consumed or pressure did not recover: %v", err)
	}
	waitStatus(t, e, grant, s.ID, "idle")
	if got := <-factory.started; got != "recovered" {
		t.Fatalf("cancelled queue was replayed: %q", got)
	}
}

func TestPinnedWorkingSetRejectsNewLoadsWithoutBlockingExistingSessionAndRecovers(t *testing.T) {
	e, _, grant := setup(t)
	e.opts.MaxLoaded = 2
	ctx := context.Background()
	first, second, third := create(t, e, grant), create(t, e, grant), create(t, e, grant)
	_, unpinFirst, err := e.Log(ctx, grant, first.ID)
	if err != nil {
		t.Fatal(err)
	}

	releaseFirst := sync.OnceFunc(unpinFirst)
	t.Cleanup(releaseFirst)
	_, releaseSecond, err := e.Log(ctx, grant, second.ID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(releaseSecond)
	input := core.Input{Type: "user.message", Text: "new", Key: "retry-after-unpin"}
	if _, err := e.Submit(ctx, grant, third.ID, input); core.ErrorCode(err) != core.Overloaded {
		t.Fatalf("pinned working-set limit was ignored: %v", err)
	}
	if _, err := e.Submit(ctx, grant, first.ID, core.Input{Type: "user.message", Text: "existing"}); err != nil {
		t.Fatalf("pressure blocked an already loaded session: %v", err)
	}
	waitStatus(t, e, grant, first.ID, "idle")
	// Idle is persisted before the worker clears its eviction blocker.
	retired := make(chan struct{})
	go func() {
		e.wg.Wait()
		close(retired)
	}()
	select {
	case <-retired:
	case <-time.After(5 * time.Second):
		t.Fatal("session worker did not retire after reporting idle")
	}
	releaseFirst()
	if _, err := e.Submit(ctx, grant, third.ID, input); err != nil {
		t.Fatalf("unpin did not restore admission: %v", err)
	}
	waitStatus(t, e, grant, third.ID, "idle")
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.entries) != 2 {
		t.Fatalf("loaded working set exceeded its limit: %d", len(e.entries))
	}
}

func TestWaitingAcquirersRecheckIdleResidentsWithoutReleasedTokens(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ready, finish := make(chan struct{}), make(chan struct{})
	close(ready)
	close(finish)
	e := &Engine{resident: make(chan struct{}, 2), entries: make(map[string]*entry)}
	var runners []*closingRunner
	for i := range 2 {
		runner := &closingRunner{closing: make(chan struct{}), finish: finish}
		runners = append(runners, runner)
		e.entries[fmt.Sprint(i)] = &entry{ready: ready, runner: runner, executing: true}
		e.resident <- struct{}{}
	}
	results := make(chan error, 2)
	for range 2 {
		waiter := &waitingContext{Context: ctx, waiting: make(chan struct{})}
		go func() { results <- e.acquireRunner(waiter) }()
		select {
		case <-waiter.waiting:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	for _, a := range e.entries {
		a.mu.Lock()
		a.executing = false
		a.mu.Unlock()
	}
	e.notifyRunnerAvailability()
	for range 2 {
		select {
		case err := <-results:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal("idle residents did not wake every waiting acquirer")
		}
	}
	if len(e.resident) != 2 {
		t.Fatal("eviction must transfer, not release or duplicate, resident tokens")
	}
	for _, runner := range runners {
		select {
		case <-runner.closing:
		default:
			t.Fatal("an idle runner was not acquired")
		}
	}
}

func TestCancelledRunnerWaitDoesNotEvictOrConsumeCapacity(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ready := make(chan struct{})
	close(ready)
	runner := &testRunner{}
	a := &entry{ready: ready, runner: runner, executing: true}
	e := &Engine{resident: make(chan struct{}, 1), entries: map[string]*entry{"busy": a}}
	e.resident <- struct{}{}
	waiter := &waitingContext{Context: ctx, waiting: make(chan struct{})}
	result := make(chan error, 1)
	go func() { result <- e.acquireRunner(waiter) }()
	select {
	case <-waiter.waiting:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	cancel()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled acquisition: %v", err)
	}
	if len(e.resident) != 1 || a.runner != runner {
		t.Fatal("cancelled waiter changed another owner's residency")
	}
	<-e.resident
	if err := e.acquireRunner(ctx); !errors.Is(err, context.Canceled) || len(e.resident) != 0 {
		t.Fatalf("already cancelled acquisition consumed free capacity: %v", err)
	}
}

func TestFiniteConcurrentTurnsCompleteAndReleaseResidentRunnersOnShutdown(t *testing.T) {
	e, _, grant := setup(t)
	e.opts.MaxActive = 2
	e.active, e.resident = make(chan struct{}, 2), make(chan struct{}, 2)
	e.opts.Factories["pi"] = &measuredFactory{started: func(int) {}}
	// This is a finite-progress check, not a shared CI filesystem-throughput target.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var admitted, completed atomic.Int32
	results := make(chan error, 8)
	start := make(chan struct{})
	for client := range 8 {
		s := create(t, e, grant)
		log, release, err := e.Log(ctx, grant, s.ID)
		if err != nil {
			t.Fatal(err)
		}
		sub, _ := log.Subscribe(64, 64<<10)
		t.Cleanup(func() { sub.Close(); release() })
		go func() {
			err := func() error {
				select {
				case <-start:
				case <-ctx.Done():
					return ctx.Err()
				}
				for turn := range 16 {
					key := fmt.Sprint(client*16 + turn)
					event, err := e.Submit(ctx, grant, s.ID, core.Input{Type: "user.message", Text: key, Key: key})
					if err != nil {
						return fmt.Errorf("client %d admission: %w", client, err)
					}
					admitted.Add(1)
				waiting:
					for {
						select {
						case update := <-sub.Events:
							sub.Consumed(update)
							if update.InputID != event.ID {
								continue
							}
							if update.Type == "session.error" {
								return fmt.Errorf("accepted turn %s failed: %s", event.ID, update.Data)
							}
							if update.Type == "session.status" {
								var status core.Status
								if err := json.Unmarshal(update.Data, &status); err != nil {
									return err
								}
								if status.Status == "idle" {
									completed.Add(1)
									break waiting
								}
							}
						case <-sub.Done:
							return fmt.Errorf("completion observer disconnected: %v", sub.Err())
						case <-ctx.Done():
							return fmt.Errorf("accepted turn %s did not finish: %w", event.ID, ctx.Err())
						}
					}
				}
				return nil
			}()
			results <- err
		}()
	}
	close(start)
	for range 8 {
		select {
		case err := <-results:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatalf("finite admitted workload did not drain (%d admitted, %d completed): %v", admitted.Load(), completed.Load(), ctx.Err())
		}
	}
	if err := e.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if len(e.active) != 0 || len(e.resident) != 0 {
		t.Fatal("shutdown retained active or resident capacity")
	}
}
