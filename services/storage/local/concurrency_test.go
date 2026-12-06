package store

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	core "github.com/aexhq/brain/services/brain/api"
)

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
