package session

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aexhq/brain/runtimes/host"
	core "github.com/aexhq/brain/services/brain/api"
	"github.com/aexhq/brain/services/storage/local"
	"github.com/aexhq/brain/services/tools/registry"
)

type measuredFactory struct {
	opens   atomic.Int64
	delay   time.Duration
	started func(int)
}

func (f *measuredFactory) SupportsSteering() bool { return false }
func (f *measuredFactory) Open(_ context.Context, opts harness.Options) (harness.Runner, error) {
	f.opens.Add(1)
	return &measuredRunner{testRunner: testRunner{opts: opts}, factory: f}, nil
}

type measuredRunner struct {
	testRunner
	factory *measuredFactory
}

func (r *measuredRunner) Prompt(ctx context.Context, input core.Text) error {
	index, err := strconv.Atoi(input.Text)
	if err != nil {
		return err
	}
	if index >= 0 {
		r.factory.started(index)
	}
	if r.factory.delay > 0 {
		timer := time.NewTimer(r.factory.delay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	data, _ := json.Marshal(core.Text{Text: input.Text})
	return r.opts.Event("assistant.message", data)
}

// Each client has one session and one outstanding input. Completion is the
// correlated durable idle event, not HTTP acceptance. Start delay includes
// admission, queueing and runtime preparation; fake runtime opens are counted.
func BenchmarkSessionCompletion(b *testing.B) {
	for _, delay := range []time.Duration{0, 5 * time.Millisecond} {
		for _, clients := range []int{1, 8, 16} {
			b.Run(fmt.Sprintf("clients=%d/provider=%s", clients, delay), func(b *testing.B) {
				if runtime.GOMAXPROCS(0) > 2 || b.N > 5000 {
					b.Fatal("bounded fixture requires GOMAXPROCS<=2 and -benchtime=5000x or fewer iterations")
				}
				db, err := store.Open(b.TempDir(), nil)
				if err != nil {
					b.Fatal(err)
				}
				registry, err := tools.New(nil)
				if err != nil {
					db.Close()
					b.Fatal(err)
				}
				sent, began := make([]time.Time, b.N), make([]time.Time, b.N)
				acknowledgement := make([]float64, b.N)
				var admitted atomic.Int64
				factory := &measuredFactory{delay: delay, started: func(index int) { began[index] = time.Now() }}
				engine, err := New(Options{Store: db, Tools: registry,
					Factories: map[string]harness.Factory{"pi": factory},
					Provider: func(context.Context, core.Session, *core.ModelCredential) (harness.Provider, error) {
						return harness.Provider{}, nil
					},
					MaxActive: 2, MaxLoaded: 32, MaxQueue: 1, MaxInputBytes: 4096, MaxLogBytes: 16 << 20,
					Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
				})
				if err != nil {
					registry.Close()
					db.Close()
					b.Fatal(err)
				}
				b.Cleanup(func() {
					ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					if err := engine.Shutdown(ctx); err != nil {
						b.Error(err)
					}
					registry.Close()
					db.Close()
				})
				ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
				defer cancel()
				grant := core.Grant{Tenant: "fixture", Manage: true}
				sessions := make([]core.Session, clients)
				subscriptions := make([]*store.Subscription, clients)
				for client := range clients {
					s, err := engine.Create(ctx, grant, core.CreateSession{ID: core.ID(), Harness: "pi", Config: core.Config{Model: "fixture/fake"}})
					if err != nil {
						b.Fatal(err)
					}
					log, release, err := engine.Log(ctx, grant, s.ID)
					if err != nil {
						b.Fatal(err)
					}
					sub, _ := log.Subscribe(64, 64<<10)
					b.Cleanup(func() { sub.Close(); release() })
					sessions[client], subscriptions[client] = s, sub
				}
				roundtrip := func(client, index int) error {
					text := strconv.Itoa(index)
					event, err := engine.Submit(ctx, grant, sessions[client].ID, core.Input{Type: "user.message", Text: text, Key: text})
					if err != nil {
						return err
					}
					if index >= 0 {
						admitted.Add(1)
						acknowledgement[index] = float64(time.Since(sent[index]).Nanoseconds()) / 1000
					}
					sub := subscriptions[client]
					for {
						select {
						case update := <-sub.Events:
							sub.Consumed(update)
							if update.InputID != event.ID {
								continue
							}
							if update.Type == "session.error" {
								return fmt.Errorf("accepted turn failed: %s", update.Data)
							}
							if update.Type == "session.status" {
								var status core.Status
								if err := json.Unmarshal(update.Data, &status); err != nil {
									return err
								}
								if status.Status == "idle" {
									return nil
								}
							}
						case <-sub.Done:
							return fmt.Errorf("subscription ended before terminal evidence: %v", sub.Err())
						case <-ctx.Done():
							return ctx.Err()
						}
					}
				}
				for client := range clients {
					if err := roundtrip(client, -1); err != nil {
						b.Fatal(err)
					}
				}
				factory.opens.Store(0)
				latency, startDelay := make([]float64, b.N), make([]float64, b.N)
				var next, completed, rejected, failed atomic.Int64
				var firstFailure error
				var recordFailure sync.Once
				b.ReportAllocs()
				b.ResetTimer()
				var workers sync.WaitGroup
				for client := range clients {
					workers.Go(func() {
						for {
							index := int(next.Add(1) - 1)
							if index >= b.N {
								return
							}
							sent[index] = time.Now()
							err := roundtrip(client, index)
							latency[index] = float64(time.Since(sent[index]).Nanoseconds()) / 1000
							if err == nil {
								completed.Add(1)
								startDelay[index] = float64(began[index].Sub(sent[index]).Nanoseconds()) / 1000
							} else if core.ErrorCode(err) == core.Overloaded {
								rejected.Add(1)
							} else {
								failed.Add(1)
							}
							if err != nil {
								recordFailure.Do(func() {
									firstFailure = fmt.Errorf("client=%d input=%d: %w", client, index, err)
								})
							}
						}
					})
				}
				workers.Wait()
				b.StopTimer()
				for label, samples := range map[string][]float64{"admission": acknowledgement, "completion": latency, "start_delay": startDelay} {
					slices.Sort(samples)
					for name, quantile := range map[string]float64{"p50": .5, "p95": .95, "p99": .99} {
						b.ReportMetric(samples[int(math.Ceil(float64(b.N)*quantile))-1], label+"_"+name+"_us")
					}
				}
				b.ReportMetric(float64(b.N), "offered")
				b.ReportMetric(float64(admitted.Load()), "admitted")
				b.ReportMetric(float64(completed.Load()), "completed")
				b.ReportMetric(float64(rejected.Load()), "rejected")
				b.ReportMetric(float64(failed.Load()), "failed")
				b.ReportMetric(float64(factory.opens.Load()), "runtime_opens")
				if completed.Load() != int64(b.N) {
					b.Logf("offered=%d admitted=%d completed=%d rejected=%d failed=%d first_failure=%v",
						b.N, admitted.Load(), completed.Load(), rejected.Load(), failed.Load(), firstFailure)
					stack := make([]byte, 128<<10)
					n := runtime.Stack(stack, true)
					b.Fatalf("not every offered turn completed; do not treat rejection or failure as throughput\n%s", stack[:n])
				}
			})
		}
	}
}
