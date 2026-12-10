// Package scheduler wraps robfig/cron with a fluent API for defining
// scheduled tasks, named jobs, and graceful shutdown.
//
// Every process that calls Start runs every job. With several nodes, either
// run the scheduler on exactly one of them or give it a shared lock with
// WithLock so each tick runs on one node only. With an Oni Memory cluster:
//
//	s.WithLock(mem.SchedulerLock())
//
// With Redis it is three lines:
//
//	s.WithLock(func(ctx context.Context, key string, ttl time.Duration) (bool, error) {
//		return rdb.SetNX(ctx, "oni:sched:"+key, 1, ttl).Result() // SET NX PX
//	})
package scheduler

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/robfig/cron/v3"
)

// Job is a named scheduled task.
type Job struct {
	name     string
	schedule string
	fn       func(ctx context.Context) error
	timeout  time.Duration

	// running guards against overlapping runs: if a tick fires while a previous
	// run of the same job is still in progress, the new run is skipped.
	running atomic.Bool
}

// Scheduler manages cron-based scheduled tasks.
type Scheduler struct {
	mu          sync.Mutex
	cron        *cron.Cron
	jobs        []*Job
	logger      *slog.Logger
	ctx         context.Context
	cancel      context.CancelFunc
	started     bool
	stopTimeout time.Duration
	lock        func(ctx context.Context, key string, ttl time.Duration) (bool, error)
}

// New creates a Scheduler. Start must be called to begin processing.
func New(logger ...*slog.Logger) *Scheduler {
	log := slog.Default()
	if len(logger) > 0 && logger[0] != nil {
		log = logger[0]
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Scheduler{
		cron:        cron.New(cron.WithSeconds()),
		logger:      log,
		ctx:         ctx,
		cancel:      cancel,
		stopTimeout: 30 * time.Second,
	}
}

// WithStopTimeout sets how long Stop waits for in-flight jobs to finish
// before cancelling their contexts (default 30s).
func (s *Scheduler) WithStopTimeout(d time.Duration) *Scheduler {
	s.mu.Lock()
	s.stopTimeout = d
	s.mu.Unlock()
	return s
}

// WithLock makes each run first acquire key (job name + tick second) via fn,
// holding it for the job's timeout; the run is skipped when fn returns false,
// so with a shared lock (e.g. Redis SET NX PX) each tick runs on one node.
// fn errors also skip the run.
func (s *Scheduler) WithLock(fn func(ctx context.Context, key string, ttl time.Duration) (bool, error)) *Scheduler {
	s.mu.Lock()
	s.lock = fn
	s.mu.Unlock()
	return s
}

// Every schedules fn using a cron expression (supports seconds: "*/5 * * * * *").
// It may be called before or after Start: jobs added after Start are registered
// with the running cron engine immediately.
//
//	s.Every("0 0 * * * *", "hourly-cleanup", func(ctx context.Context) error { ... })
func (s *Scheduler) Every(expr, name string, fn func(ctx context.Context) error) *Job {
	j := &Job{name: name, schedule: expr, fn: fn, timeout: 5 * time.Minute}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.jobs = append(s.jobs, j)
	if s.started {
		// The engine is already running: register now, otherwise the job would
		// silently never fire.
		if err := s.register(j); err != nil {
			s.logger.Error("scheduler: failed to register job added after Start", "name", name, "schedule", expr, "error", err)
		}
	}
	return j
}

// Daily schedules fn to run at a specific time each day (HH:MM, 24h).
//
//	s.Daily("03:00", "nightly-backup", func(ctx context.Context) error { ... })
func (s *Scheduler) Daily(at, name string, fn func(ctx context.Context) error) (*Job, error) {
	var hh, mm int
	if _, err := fmt.Sscanf(at, "%d:%d", &hh, &mm); err != nil {
		return nil, fmt.Errorf("scheduler: invalid time %q (want HH:MM)", at)
	}
	expr := fmt.Sprintf("0 %d %d * * *", mm, hh)
	return s.Every(expr, name, fn), nil
}

// Hourly schedules fn at the top of every hour.
func (s *Scheduler) Hourly(name string, fn func(ctx context.Context) error) *Job {
	return s.Every("0 0 * * * *", name, fn)
}

// WithTimeout sets the per-run timeout for this job.
func (j *Job) WithTimeout(d time.Duration) *Job {
	j.timeout = d
	return j
}

// Start registers all jobs and starts the cron engine. Calling Start more
// than once is a no-op.
func (s *Scheduler) Start() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started {
		return nil
	}
	for _, j := range s.jobs {
		if err := s.register(j); err != nil {
			return err
		}
	}
	s.started = true
	s.cron.Start()
	return nil
}

// register adds a job to the cron engine. Caller must hold s.mu.
func (s *Scheduler) register(j *Job) error {
	job := j // capture
	_, err := s.cron.AddFunc(job.schedule, func() {
		s.run(job)
	})
	if err != nil {
		return fmt.Errorf("scheduler: register %q (%s): %w", job.name, job.schedule, err)
	}
	s.logger.Info("scheduler: registered job", "name", job.name, "schedule", job.schedule)
	return nil
}

// Stop halts scheduling of new runs and waits — up to the stop timeout
// (default 30s, see WithStopTimeout) — for in-flight jobs to finish before
// cancelling their contexts. The returned context completes once all running
// jobs have returned.
func (s *Scheduler) Stop() context.Context {
	s.mu.Lock()
	timeout := s.stopTimeout
	s.mu.Unlock()

	// Stop the cron engine first so no new runs begin; its context completes
	// when all in-flight jobs have finished.
	stopCtx := s.cron.Stop()
	select {
	case <-stopCtx.Done():
	case <-time.After(timeout):
		s.logger.Warn("scheduler: stop timeout elapsed, cancelling running jobs", "timeout", timeout)
	}
	// Only now cancel job contexts: on the happy path everything has already
	// finished; on timeout this force-cancels stragglers.
	s.cancel()
	return stopCtx
}

func (s *Scheduler) run(j *Job) {
	// cron fires at the scheduled second on every node, so the truncated
	// time is the same tick everywhere.
	// shortcut: a run delayed past the next second (long GC pause) gets its
	// own key and may duplicate; use cron entry Prev times if that bites.
	tick := time.Now().Unix()

	// Skip if a previous run is still in progress (no self-overlap).
	if !j.running.CompareAndSwap(false, true) {
		s.logger.Warn("scheduler: skipping job, previous run still in progress", "name", j.name)
		return
	}
	defer j.running.Store(false)

	// Recover from a panicking job so it can never crash the whole process.
	defer func() {
		if r := recover(); r != nil {
			s.logger.Error("scheduler: job panicked", "name", j.name, "panic", r)
		}
	}()

	s.mu.Lock()
	lock := s.lock
	s.mu.Unlock()
	if lock != nil {
		ok, err := lock(s.ctx, j.name+":"+strconv.FormatInt(tick, 10), j.timeout)
		if err != nil {
			s.logger.Error("scheduler: lock failed, skipping run", "name", j.name, "error", err)
			return
		}
		if !ok {
			s.logger.Debug("scheduler: another node holds this tick, skipping", "name", j.name)
			return
		}
	}

	ctx, cancel := context.WithTimeout(s.ctx, j.timeout)
	defer cancel()

	start := time.Now()
	s.logger.Debug("scheduler: running job", "name", j.name)

	if err := j.fn(ctx); err != nil {
		s.logger.Error("scheduler: job error", "name", j.name, "duration", time.Since(start), "error", err)
		return
	}
	s.logger.Debug("scheduler: job completed", "name", j.name, "duration", time.Since(start))
}
