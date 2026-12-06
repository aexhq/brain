package store

import (
	"fmt"
	"math"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	core "github.com/aexhq/brain/services/brain/api"
)

func BenchmarkDurableLogFanout(b *testing.B) {
	for _, subscribers := range []int{0, 16, 64} {
		b.Run(fmt.Sprintf("subscribers=%d", subscribers), func(b *testing.B) {
			benchmarkDurableLogFanout(b, subscribers, 0)
		})
	}
}

func BenchmarkPacedDurableLogFanout(b *testing.B) {
	for _, rate := range []int{50, 200} {
		for _, subscribers := range []int{16, 64} {
			b.Run(fmt.Sprintf("arrivals=%d/subscribers=%d", rate, subscribers), func(b *testing.B) {
				benchmarkDurableLogFanout(b, subscribers, rate)
			})
		}
	}
}

func benchmarkDurableLogFanout(b *testing.B, subscribers, rate int) {
	if runtime.GOMAXPROCS(0) > 2 || b.N > 5000 {
		b.Fatal("bounded fixture requires GOMAXPROCS<=2 and -benchtime=5000x or fewer iterations")
	}
	if rate > 0 && b.N > 1000 {
		b.Fatal("paced fixture requires -benchtime=1000x or fewer iterations")
	}
	log, err := OpenLog(filepath.Join(b.TempDir(), "events.jsonl"), 16<<20)
	if err != nil {
		b.Fatal(err)
	}
	defer log.Close()
	writesDone := make(chan struct{})
	var next, succeeded, failed atomic.Int64
	dropped := 0
	var consumers sync.WaitGroup
	var subscriptions []*Subscription
	deliveries := make([]int64, subscribers)
	for index := range subscribers {
		sub, _ := log.Subscribe(256, 256<<10)
		subscriptions = append(subscriptions, sub)
		consumers.Go(func() {
			defer sub.Close()
			done, expected := writesDone, int64(-1)
			for deliveries[index] != expected {
				select {
				case event := <-sub.Events:
					sub.Consumed(event)
					deliveries[index]++
				case <-sub.Done:
					return
				case <-done:
					expected = succeeded.Load()
					done = nil
				}
			}
		})
	}
	samples := make([]float64, b.N)
	dispatchDelay := make([]float64, b.N)
	for index := range samples {
		samples[index], dispatchDelay[index] = -1, -1
	}
	appendEvent := func(index int, offered time.Time) {
		dispatchDelay[index] = float64(time.Since(offered).Nanoseconds()) / 1000
		event, err := core.NewEvent("user.message", "", core.Text{Text: "bounded durable log fixture"})
		if err == nil {
			_, err = log.Append(event)
		}
		if err != nil {
			failed.Add(1)
		} else {
			samples[index] = float64(time.Since(offered).Nanoseconds()) / 1000
			succeeded.Add(1)
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	started := time.Now()
	var writers sync.WaitGroup
	if rate == 0 {
		for range 8 {
			writers.Go(func() {
				for {
					index := int(next.Add(1) - 1)
					if index >= b.N {
						return
					}
					appendEvent(index, time.Now())
				}
			})
		}
	} else {
		type arrival struct {
			index     int
			scheduled time.Time
		}
		// Eight writers and eight queued arrivals bound generator work.
		// Latency includes scheduling/queue delay; excess offers are counted.
		jobs := make(chan arrival, 8)
		for range 8 {
			writers.Go(func() {
				for job := range jobs {
					appendEvent(job.index, job.scheduled)
				}
			})
		}
		for index := range b.N {
			scheduled := started.Add(time.Duration(index) * time.Second / time.Duration(rate))
			time.Sleep(time.Until(scheduled))
			select {
			case jobs <- arrival{index, scheduled}:
			default:
				dropped++
			}
		}
		close(jobs)
	}
	writers.Wait()
	elapsed := time.Since(started)
	b.StopTimer()
	drain := time.Now()
	close(writesDone)
	consumers.Wait()
	b.ReportMetric(float64(time.Since(drain).Nanoseconds())/1000, "drain_us")
	disconnected := 0
	for _, sub := range subscriptions {
		if sub.Err() != nil {
			disconnected++
		}
	}
	for prefix, values := range map[string][]float64{"": samples, "dispatch_": dispatchDelay} {
		values = slices.DeleteFunc(values, func(value float64) bool { return value < 0 })
		slices.Sort(values)
		if len(values) > 0 {
			for name, quantile := range map[string]float64{"p50_us": .5, "p95_us": .95, "p99_us": .99} {
				b.ReportMetric(values[int(math.Ceil(float64(len(values))*quantile))-1], prefix+name)
			}
		}
	}
	b.ReportMetric(float64(b.N), "offered")
	b.ReportMetric(float64(b.N-dropped), "dispatched")
	b.ReportMetric(float64(dropped), "generator_dropped")
	b.ReportMetric(float64(succeeded.Load()), "completed")
	b.ReportMetric(float64(succeeded.Load())/elapsed.Seconds(), "completed_per_second")
	b.ReportMetric(float64(failed.Load()), "failed")
	b.ReportMetric(float64(disconnected), "subscriber_disconnects")
	var delivered int64
	for _, count := range deliveries {
		delivered += count
	}
	b.ReportMetric(float64(delivered), "subscriber_deliveries")
	b.ReportMetric(float64(int64(subscribers)*succeeded.Load()-delivered), "subscriber_undelivered")
	if failed.Load() != 0 || succeeded.Load()+failed.Load()+int64(dropped) != int64(b.N) {
		b.Fatalf("offered=%d completed=%d failed=%d generator_dropped=%d; failed or missing writes are not throughput", b.N, succeeded.Load(), failed.Load(), dropped)
	}
}
