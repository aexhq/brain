package replication

import (
	"context"
	"errors"
	"sync"
	"time"

	core "github.com/aexhq/brain/services/brain/api"
	"github.com/aexhq/brain/services/storage/archive"
	"go.opentelemetry.io/otel/metric"
	"log/slog"
)

// ErrDeferred retains queued work without consuming a failed-publication attempt.
var ErrDeferred = errors.New("publication deferred")

type pendingSync struct {
	tenant   string
	id       string
	change   uint64
	attempts int
	due      time.Time
	err      string
	stopped  bool
	running  bool
}
type publication struct {
	key, tenant, id string
	change          uint64
}
type completion struct {
	publication
	err error
}
type Options struct {
	Scan          func(context.Context, string, int) ([]core.Session, error)
	State         func(context.Context, core.Session) (*persistence.Manifest, int64, error)
	Flush         func(context.Context, string) (core.SyncStatus, error)
	MaxConcurrent int
	Logger        *slog.Logger
	Pending       metric.Int64Gauge
	Duration      metric.Float64Histogram
	Failures      metric.Int64Counter
}
type Worker struct {
	ctx         context.Context
	opts        Options
	mu          sync.Mutex
	pending     map[string]*pendingSync
	capacity    int
	interval    time.Duration
	overflow    bool
	initialized bool
	wake        chan struct{}
	Done        chan struct{}
}

func New(ctx context.Context, opts Options, capacity int, interval time.Duration) *Worker {
	s := &Worker{ctx: ctx, opts: opts, pending: make(map[string]*pendingSync), capacity: capacity, interval: interval, wake: make(chan struct{}, 1), Done: make(chan struct{})}
	go s.run()
	return s
}
func (s *Worker) Admit() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.initialized && !s.overflow && len(s.pending) < s.capacity
}
func (s *Worker) Dirty(tenant, externalID string) {
	id := core.SessionKey(tenant, externalID)
	s.mu.Lock()
	defer s.mu.Unlock()
	if p := s.pending[id]; p != nil {
		p.change++
		s.notify()
		return
	}
	if len(s.pending) >= s.capacity {
		s.overflow = true
		return
	}
	s.pending[id] = &pendingSync{change: 1, tenant: tenant, id: externalID}
	s.notify()
}
func (s *Worker) Retry(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p := s.pending[id]; p != nil {
		p.attempts = 0
		p.stopped = false
		p.due = time.Time{}
		p.err = ""
		s.notify()
	}
}
func (s *Worker) notify() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}
func (s *Worker) Status(id string) (bool, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p := s.pending[id]; p != nil {
		return true, p.err
	}
	return false, ""
}

// Disk is the pending-data buffer. This queue holds only bounded references;
// startup and subsequent scans rediscover changes that could not be queued.
func (s *Worker) scan(ctx context.Context) error {
	s.mu.Lock()
	s.overflow = false
	s.mu.Unlock()
	var after string
	for {
		batch, err := s.opts.Scan(ctx, after, 100)
		if err != nil {
			return err
		}
		if len(batch) == 0 {
			return nil
		}
		for _, session := range batch {
			after = core.SessionKey(session.Tenant, session.ID)
			s.mu.Lock()
			known := s.pending[core.SessionKey(session.Tenant, session.ID)] != nil
			full := len(s.pending) >= s.capacity
			s.mu.Unlock()
			if known {
				continue
			}
			state, size, err := s.opts.State(ctx, session)
			if err != nil {
				return err
			}
			if state != nil && state.Session.UpdatedAt.Equal(session.UpdatedAt) && session.Checkpoint != nil && state.Session.Checkpoint.ID == session.Checkpoint.ID && state.HistoryBytes == size {
				continue
			}
			if full {
				s.mu.Lock()
				s.overflow = true
				s.mu.Unlock()
				return nil
			}
			s.Dirty(session.Tenant, session.ID)
		}
	}
}

func (s *Worker) claim(after string, available int) ([]publication, string) {
	if available == 0 {
		return nil, after
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	jobs := make([]publication, 0, min(available, len(s.pending)))
	for len(jobs) < available {
		next, first := "", ""
		for id, p := range s.pending {
			if p.running || p.stopped || now.Before(p.due) {
				continue
			}
			if first == "" || id < first {
				first = id
			}
			if id > after && (next == "" || id < next) {
				next = id
			}
		}
		if next == "" {
			next = first
		}
		if next == "" {
			break
		}
		p := s.pending[next]
		p.running = true
		jobs = append(jobs, publication{next, p.tenant, p.id, p.change})
		after = next
	}
	return jobs, after
}

func (s *Worker) publish(job publication) completion {
	ctx, cancel := context.WithTimeout(s.ctx, 45*time.Second)
	defer cancel()
	started := time.Now()
	_, err := s.opts.Flush(core.WithTenant(ctx, job.tenant), job.id)
	if s.opts.Duration != nil {
		s.opts.Duration.Record(ctx, time.Since(started).Seconds())
		if err != nil && !errors.Is(err, ErrDeferred) {
			s.opts.Failures.Add(ctx, 1)
		}
	}
	return completion{job, err}
}

func (s *Worker) complete(result completion) {
	deferred := errors.Is(result.err, ErrDeferred)
	s.mu.Lock()
	p := s.pending[result.key]
	p.running = false
	if result.err == nil {
		if p.change == result.change {
			delete(s.pending, result.key)
		} else {
			p.attempts = 0
			p.due = time.Time{}
			p.err = ""
		}
	} else if deferred {
		p.due = time.Now().Add(s.interval)
	} else {
		p.attempts++
		p.err = "external synchronization failed; inspect server logs"
		p.stopped = p.attempts >= 5 || persistence.PermanentError(result.err)
		p.due = time.Now().Add(min(5*time.Minute, s.interval*time.Duration(1<<p.attempts)))
	}
	s.mu.Unlock()
	if result.err != nil && !deferred && s.ctx.Err() == nil {
		s.opts.Logger.Error("synchronize session", "session", result.key, "error", result.err)
	}
}

func (s *Worker) run() {
	defer close(s.Done)
	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()
	var workers sync.WaitGroup
	defer workers.Wait()
	concurrency := 4
	if s.opts.MaxConcurrent > 0 {
		concurrency = min(concurrency, s.opts.MaxConcurrent)
	}
	// Every claimed slot can finish reporting after the dispatcher stops.
	results := make(chan completion, concurrency)
	active, after, scan := 0, "", true
	for {
		if s.ctx.Err() != nil {
			return
		}
		if scan {
			if err := s.scan(s.ctx); err != nil {
				if s.ctx.Err() != nil {
					return
				}
				s.mu.Lock()
				s.overflow = true
				s.mu.Unlock()
				s.opts.Logger.Error("scan pending synchronization", "error", err)
			}
			s.mu.Lock()
			s.initialized = true
			if s.opts.Pending != nil {
				s.opts.Pending.Record(s.ctx, int64(len(s.pending)))
			}
			s.mu.Unlock()
			scan = false
		}
		jobs, next := s.claim(after, concurrency-active)
		after = next
		for _, job := range jobs {
			active++
			workers.Go(func() { results <- s.publish(job) })
		}
		select {
		case <-s.ctx.Done():
			return
		case result := <-results:
			active--
			s.complete(result)
		case <-s.wake:
		case <-ticker.C:
			scan = true
		}
	}
}
