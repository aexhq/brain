package store

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	core "github.com/aexhq/brain/services/brain/api"
)

func TestSubscriberAccountingProgressesDuringBlockedCommit(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var unblock sync.Once
	log := RemoteLog(0, 1<<20, nil, func(offset int64, _ core.Event) error {
		if offset != 0 {
			close(entered)
			<-release
		}
		return nil
	})
	var workers sync.WaitGroup
	t.Cleanup(func() {
		unblock.Do(func() { close(release) })
		workers.Wait()
		log.Close()
	})
	sub, _ := log.Subscribe(4, 4096)
	overloaded, _ := log.Subscribe(1, 1)
	appendText(t, log, "committed")
	delivered := <-sub.Events
	if core.ErrorCode(overloaded.Err()) != core.Overloaded {
		t.Fatal("fixture did not disconnect its byte-limited subscriber")
	}
	next, err := core.NewEvent("user.message", "", core.Text{Text: "pending commit"})
	if err != nil {
		t.Fatal(err)
	}
	appended := make(chan error, 1)
	workers.Go(func() {
		_, err := log.Append(next)
		appended <- err
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("append did not enter the controlled commit")
	}
	results := make(chan error, 3)
	workers.Go(func() {
		sub.Consumed(delivered)
		results <- nil
	})
	workers.Go(func() { results <- sub.Err() })
	workers.Go(func() {
		if core.ErrorCode(overloaded.Err()) != core.Overloaded {
			results <- errors.New("terminal subscriber error was lost")
			return
		}
		results <- nil
	})
	for range 3 {
		select {
		case err := <-results:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal("subscriber accounting waited for an unrelated durable commit")
		}
	}
	select {
	case event := <-sub.Events:
		t.Fatalf("published before commit completed: %s", event.ID)
	default:
	}
	unblock.Do(func() { close(release) })
	select {
	case err := <-appended:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("append did not finish after releasing its commit")
	}
	select {
	case event := <-sub.Events:
		if event.ID != next.ID || event.Cursor == "" {
			t.Fatal("committed event was lost or lacked its retained cursor")
		}
		sub.Consumed(event)
	default:
		t.Fatal("completed append was not published")
	}
}

func TestConcurrentSubscriberConsumptionRestoresByteBudget(t *testing.T) {
	log := RemoteLog(0, 1<<20, nil, nil)
	defer log.Close()
	event, err := core.NewEvent("user.message", "", core.Text{Text: "one event budget"})
	if err != nil {
		t.Fatal(err)
	}
	sub, _ := log.Subscribe(2, int64(len(event.Data)+256))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	consumed := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 256 {
			select {
			case delivered := <-sub.Events:
				sub.Consumed(delivered)
				consumed <- sub.Err()
			case <-sub.Done:
				consumed <- sub.Err()
				return
			case <-ctx.Done():
				return
			}
		}
	}()
	defer func() { cancel(); <-done }()
	for range 256 {
		log.Publish(event)
		select {
		case err := <-consumed:
			if err != nil {
				t.Fatalf("consumed event did not release its byte budget: %v", err)
			}
		case <-ctx.Done():
			t.Fatal("subscriber stopped consuming")
		}
	}
	log.Publish(event)
	held := <-sub.Events
	log.Publish(event)
	select {
	case <-sub.Done:
		if core.ErrorCode(sub.Err()) != core.Overloaded {
			t.Fatal(sub.Err())
		}
	default:
		t.Fatal("receiving without consuming incorrectly released the byte budget")
	}
	sub.Consumed(held)
}

func TestConcurrentSubscriberCloseRetainsOutcomeAndReleasesConsumedBytes(t *testing.T) {
	for _, closeLog := range []bool{false, true} {
		t.Run(fmt.Sprintf("log_close=%t", closeLog), func(t *testing.T) {
			log := RemoteLog(0, 1<<20, nil, nil)
			defer log.Close()
			event, err := core.NewEvent("user.message", "", core.Text{Text: "concurrent close"})
			if err != nil {
				t.Fatal(err)
			}
			sub, _ := log.Subscribe(32, 32*int64(len(event.Data)+256))
			log.Publish(event)
			held := <-sub.Events
			start := make(chan struct{})
			var workers sync.WaitGroup
			workers.Go(func() {
				<-start
				for range 256 {
					log.Publish(event)
				}
			})
			workers.Go(func() {
				<-start
				sub.Consumed(held)
				for {
					select {
					case delivered := <-sub.Events:
						sub.Consumed(delivered)
					case <-sub.Done:
						return
					}
				}
			})
			workers.Go(func() {
				<-start
				if closeLog {
					log.Close()
				} else {
					sub.Close()
				}
			})
			workers.Go(func() {
				<-start
				for range 256 {
					sub.Err()
				}
			})
			close(start)
			workers.Wait()
			select {
			case <-sub.Done:
			default:
				t.Fatal("close did not disconnect its subscriber")
			}
			terminal := sub.Err()
			for len(sub.Events) > 0 {
				sub.Consumed(<-sub.Events)
			}
			if sub.bytes != 0 {
				t.Fatalf("consumed events retained %d bytes after close", sub.bytes)
			}
			sub.Close()
			log.Close()
			if sub.Err() != terminal {
				t.Fatal("repeated close replaced the original terminal outcome")
			}
			log.Publish(event)
			if len(sub.Events) != 0 {
				t.Fatal("publication reached a removed subscriber")
			}
		})
	}
}

func TestOverloadedSubscriberCanRecoverRetainedHistoryAndResumeLiveDelivery(t *testing.T) {
	log, err := OpenLog(filepath.Join(t.TempDir(), "events.jsonl"), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	slow, _ := log.Subscribe(1, 1024)
	first := appendText(t, log, "first")
	delivered := <-slow.Events
	slow.Consumed(delivered)
	second := appendText(t, log, "queued")
	third := appendText(t, log, "overflow")
	select {
	case <-slow.Done:
		if core.ErrorCode(slow.Err()) != core.Overloaded {
			t.Fatal(slow.Err())
		}
	default:
		t.Fatal("fixture did not overload the original subscriber")
	}
	recovered, boundary := log.Subscribe(2, 2048)
	defer recovered.Close()
	fourth := appendText(t, log, "after reconnection")
	replay, err := log.Read(first.Cursor, 10, boundary)
	if err != nil || len(replay) != 2 || replay[0].ID != second.ID || replay[1].ID != third.ID {
		t.Fatalf("recovery lost or repeated retained records: %v, %v", replay, err)
	}
	select {
	case live := <-recovered.Events:
		if live.ID != fourth.ID || live.Cursor != fourth.Cursor {
			t.Fatal("recovered live delivery crossed the replay boundary incorrectly")
		}
		recovered.Consumed(live)
	default:
		t.Fatal("fresh subscriber did not receive subsequent live delivery")
	}
	if err := recovered.Err(); err != nil {
		t.Fatal(err)
	}
}

func TestConcurrentAppendAndReplayLiveHandoffHasNoGapsOrDuplicates(t *testing.T) {
	const count, readers = 128, 8
	log, err := OpenLog(filepath.Join(t.TempDir(), "events.jsonl"), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	start := make(chan struct{})
	failures := make(chan error, count+readers)
	observed := make([][]string, readers)
	var writers, subscribers sync.WaitGroup
	for worker := range 8 {
		writers.Go(func() {
			<-start
			for i := range count / 8 {
				event, err := core.NewEvent("user.message", "", core.Text{Text: fmt.Sprintf("%d:%d", worker, i)})
				if err == nil {
					_, err = log.Append(event)
				}
				if err != nil {
					failures <- err
					return
				}
			}

		})
	}
	for reader := range readers {
		subscribers.Go(func() {
			<-start
			sub, boundary := log.Subscribe(count+1, count*1024)
			defer sub.Close()
			replay, err := log.Read("", count, boundary)
			if err != nil {
				failures <- err
				return
			}
			for _, event := range replay {
				observed[reader] = append(observed[reader], event.ID)
			}
			for len(observed[reader]) < count {
				select {
				case event := <-sub.Events:
					observed[reader] = append(observed[reader], event.ID)
					sub.Consumed(event)
				case <-sub.Done:
					failures <- sub.Err()
					return
				case <-ctx.Done():
					failures <- ctx.Err()
					return
				}
			}
		})
	}
	close(start)
	writers.Wait()
	subscribers.Wait()
	close(failures)
	for err := range failures {
		t.Error(err)
	}
	history, err := log.Read("", count+1, -1)
	if err != nil || len(history) != count {
		t.Fatalf("retained history: count=%d error=%v", len(history), err)
	}
	ids := make([]string, len(history))
	unique := make(map[string]bool)
	for i, event := range history {
		ids[i] = event.ID
		unique[event.ID] = true
	}
	if len(unique) != count {
		t.Fatal("concurrent writers produced duplicate retained events")
	}
	for reader, sequence := range observed {
		if !slices.Equal(sequence, ids) {
			t.Fatalf("subscriber %d replay/live sequence differs from retained order", reader)
		}
	}
}
