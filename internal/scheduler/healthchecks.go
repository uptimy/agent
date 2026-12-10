package scheduler

import (
	"context"
	"math/rand/v2"
	"strconv"
	"sync"
	"time"

	"github.com/uptimy/agent/internal/events"
	"github.com/uptimy/agent/internal/monitor"
)

// healthcheckRunner probes a healthcheck on its interval.
type healthcheckRunner struct {
	cancel context.CancelFunc
	done   chan struct{}
	now    chan struct{} // "check now", from the UI

	mu        sync.Mutex
	current   monitor.Status
	failures  int // consecutive failed probes
	successes int // consecutive good probes
	slow      int // consecutive good probes that were slow (or partial)
	fast      int // consecutive good probes that weren't
}

func (r *healthcheckRunner) stop() {
	r.cancel()
	<-r.done
}

func (r *healthcheckRunner) status() monitor.Status {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.current
}

func (s *Scheduler) startHealthcheck(m monitor.Monitor) *healthcheckRunner {
	ctx, cancel := context.WithCancel(s.ctx)
	r := &healthcheckRunner{cancel: cancel, done: make(chan struct{}), now: make(chan struct{}, 1), current: s.lastStatus(m.ID)}
	go s.runHealthcheck(ctx, r, m)
	return r
}

func (s *Scheduler) runHealthcheck(ctx context.Context, r *healthcheckRunner, m monitor.Monitor) {
	defer close(r.done)
	interval := m.Check.Interval()
	// Stagger first checks so a restart doesn't fire everything at once.
	first := time.Duration(rand.Int64N(int64(min(interval, 5*time.Second)))) //nolint:gosec // G404: timing jitter, not a secret
	timer := time.NewTimer(first)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		case <-r.now:
		}
		s.probe(ctx, r, m)
		// Go 1.23+ timers: Reset discards any pending fire, no drain needed.
		timer.Reset(interval)
	}
}

// CheckNow probes a healthcheck right away instead of waiting for its
// interval. It reports false if the healthcheck isn't running (paused).
func (s *Scheduler) CheckNow(id int64) bool {
	s.mu.Lock()
	r, ok := s.runners[id].(*healthcheckRunner)
	s.mu.Unlock()
	if !ok {
		return false
	}
	select {
	case r.now <- struct{}{}:
	default: // a check is already queued
	}
	return true
}

// probe runs one check, records the result and updates the status:
//   - down after FailureThreshold failures in a row, and back up after
//     RecoveryThreshold good checks in a row;
//   - degraded after FailureThreshold slow checks in a row (over
//     degraded_latency_ms, or only some replicas ready), and up again after
//     RecoveryThreshold fast ones.
func (s *Scheduler) probe(ctx context.Context, r *healthcheckRunner, m monitor.Monitor) {
	c := *m.Check
	start := time.Now()
	cctx, cancel := context.WithTimeout(ctx, c.Timeout())
	out := s.checker.Run(cctx, c)
	if cctx.Err() == context.DeadlineExceeded && !out.OK {
		out.Message = "timed out after " + c.Timeout().String()
	}
	cancel()
	if ctx.Err() != nil {
		return // stopped or edited mid-check
	}

	latency := time.Since(start)
	if out.Latency > 0 {
		latency = out.Latency
	}
	res := monitor.Result{
		MonitorID: m.ID, Time: start.UTC(), OK: out.OK, LatencyMS: latency.Milliseconds(), Message: out.Message,
		StatusCode: out.StatusCode, ErrorClass: out.ErrorClass,
	}
	slowBy := ""
	switch {
	case !res.OK:
	case out.Partial:
		slowBy = res.Message // "1/3 ready"
	case c.Config.DegradedLatencyMS > 0 && res.LatencyMS > int64(c.Config.DegradedLatencyMS):
		slowBy = "slow: " + formatMS(res.LatencyMS) + ", over " + formatMS(int64(c.Config.DegradedLatencyMS))
	}

	r.mu.Lock()
	prev := r.current
	next := nextStatus(r, c, prev, res.OK, slowBy != "")
	r.current = next
	r.mu.Unlock()

	res.Status = next
	if err := s.store.InsertResult(ctx, res); err != nil {
		s.log.Error("saving result", "monitor", m.Name, "err", err)
	}
	s.hub.Publish(events.Message{Type: "result", MonitorID: m.ID, Data: res})
	s.countCheck(m.ID, res.OK, latency, start)

	message := res.Message
	if next == monitor.StatusDegraded {
		message = slowBy
	}
	if record, _ := changed(prev, next); record {
		s.recordTransition(m, prev, next, message)
	}
}

// nextStatus counts one check and returns the status it leads to. r.mu is
// held.
func nextStatus(r *healthcheckRunner, c monitor.Check, prev monitor.Status, ok, slow bool) monitor.Status {
	if !ok {
		r.successes, r.slow, r.fast = 0, 0, 0
		r.failures++
		if r.failures >= c.FailureThreshold {
			return monitor.StatusDown
		}
		return prev
	}
	r.failures = 0
	r.successes++
	if slow {
		r.slow, r.fast = r.slow+1, 0
	} else {
		r.fast, r.slow = r.fast+1, 0
	}
	switch prev {
	case monitor.StatusDown:
		// Once down, it takes RecoveryThreshold good checks in a row to be
		// working again, degraded if this one was slow.
		if r.successes < c.RecoveryThreshold {
			return prev
		}
		if slow {
			return monitor.StatusDegraded
		}
		return monitor.StatusUp
	case monitor.StatusDegraded:
		if r.fast >= c.RecoveryThreshold {
			return monitor.StatusUp
		}
		return prev
	default: // pending or up: the first good check will do
		if r.slow >= c.FailureThreshold {
			return monitor.StatusDegraded
		}
		return monitor.StatusUp
	}
}

// formatMS is a latency the way the UI shows it: 278 ms, 1.8 s.
func formatMS(ms int64) string {
	if ms < 1000 {
		return strconv.FormatInt(ms, 10) + " ms"
	}
	return strconv.FormatFloat(float64(ms)/1000, 'f', 1, 64) + " s"
}
