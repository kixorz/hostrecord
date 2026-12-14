package main

import (
	"context"
	"log"
	"net/netip"
	"sort"
	"time"

	"hostrecord/models"
)

const (
	// defaultTick is the longest the loop sleeps without looking at its state.
	defaultTick = 5 * time.Second
	// defaultBackoffBase is the delay after the first failed sync.
	defaultBackoffBase = 2 * time.Second
	// defaultBackoffMax caps the retry delay.
	defaultBackoffMax = 5 * time.Minute
)

// recordTypes is the processing order. Types are independent of each other.
var recordTypes = []models.RecordType{models.TypeA, models.TypeAAAA}

// typeState is the reconciliation state of one record type (A or AAAA).
type typeState struct {
	// desired is the set of addresses currently on the interface, as built
	// from events.
	desired map[string]struct{}
	// published is the set last successfully passed to DNS.Sync. It starts
	// empty, meaning "nothing published by this process".
	published map[string]struct{}
	// uncertain is true after a failed Sync: the remote record set may or may
	// not match published (a timed-out request can still have been applied),
	// so a Sync is required even if desired equals published.
	uncertain bool
	// attempts counts consecutive failed Syncs since the last success or
	// since desired last changed.
	attempts int
	// nextTry is the earliest time of the next Sync attempt. Only meaningful
	// while a failure is pending.
	nextTry time.Time
}

// needsSync reports whether the remote record set may differ from desired.
//
// A Sync is needed when the last attempt failed (uncertain), or when desired
// differs from what we last published. The initial state is
// published == {} and uncertain == false, so an empty initial dump with a
// stale record in Route 53 does nothing, and a delete event
// for an address that was never published does nothing. After a failed
// upsert, however, a following delete does Sync an empty set because the
// failed request may have been applied remotely.
func (s *typeState) needsSync() bool {
	return s.uncertain || !sameSet(s.desired, s.published)
}

// Reconciler turns address events into DNS.Sync calls. It keeps the desired
// address set per record type, coalesces events, skips work that is already
// done, and retries failures with capped exponential backoff until they
// succeed or are superseded. It is not safe for concurrent use: Run owns it.
type Reconciler struct {
	cfg *Config
	dns DNS

	now         func() time.Time
	after       func(time.Duration) <-chan time.Time
	logf        func(format string, args ...any)
	tick        time.Duration
	backoffBase time.Duration
	backoffMax  time.Duration

	state map[models.RecordType]*typeState
}

// Option customizes a Reconciler. Options exist mainly so tests can inject a
// clock and wake-up source and need no real sleeping.
type Option func(*Reconciler)

// WithClock sets the time source (default time.Now).
func WithClock(now func() time.Time) Option {
	return func(r *Reconciler) { r.now = now }
}

// WithAfter sets the wake-up source (default time.After). Run calls it with
// the time to the next useful wake-up: at most the tick interval, less if a
// retry is due sooner. The returned channel fires once.
func WithAfter(after func(d time.Duration) <-chan time.Time) Option {
	return func(r *Reconciler) { r.after = after }
}

// WithLogf sets the log function (default log.Printf).
func WithLogf(logf func(format string, args ...any)) Option {
	return func(r *Reconciler) { r.logf = logf }
}

// WithTick sets the maximum idle wake-up interval (default 5s).
func WithTick(d time.Duration) Option {
	return func(r *Reconciler) { r.tick = d }
}

// WithBackoff sets the first retry delay and its cap (defaults 2s and 5min).
// The delay doubles with every consecutive failure.
func WithBackoff(base, max time.Duration) Option {
	return func(r *Reconciler) { r.backoffBase, r.backoffMax = base, max }
}

// NewReconciler creates a Reconciler that publishes through dns the address
// families selected by cfg.Stack.
func NewReconciler(cfg *Config, dns DNS, opts ...Option) *Reconciler {
	r := &Reconciler{
		cfg:         cfg,
		dns:         dns,
		now:         time.Now,
		after:       time.After,
		logf:        log.Printf,
		tick:        defaultTick,
		backoffBase: defaultBackoffBase,
		backoffMax:  defaultBackoffMax,
		state:       make(map[models.RecordType]*typeState),
	}
	for _, t := range recordTypes {
		r.state[t] = &typeState{
			desired:   make(map[string]struct{}),
			published: make(map[string]struct{}),
		}
	}
	for _, opt := range opts {
		opt(r)
	}
	return r
}

// Run consumes events until ctx is cancelled or events is closed, and returns
// nil in both cases. Failed syncs never end the loop; they are retried.
//
// Each iteration reads whatever events are immediately available (so bursts
// coalesce into one final desired set), then syncs every type that needs it
// and is due, then waits for the next event, the next due retry, or the tick.
// It never sleeps while holding events back. When events is closed, events
// still queued are applied and one last sync pass runs (retries that are not
// yet due are abandoned) before returning.
func (r *Reconciler) Run(ctx context.Context, events <-chan AddrEvent) error {
	for {
		r.process(ctx)
		if ctx.Err() != nil {
			return nil
		}

		select {
		case <-ctx.Done():
			return nil
		case ev, ok := <-events:
			if !ok {
				return nil
			}
			r.handle(ev)
			// Drain the burst so it collapses into a single sync.
			for drained := false; !drained; {
				select {
				case ev, ok := <-events:
					if !ok {
						r.process(ctx)
						return nil
					}
					r.handle(ev)
				default:
					drained = true
				}
			}
		case <-r.after(r.nextWake()):
		}
	}
}

// handle applies one event to the desired state. Events for families the
// stack does not publish, with unknown types or with unparsable addresses
// are ignored. A new event that changes the desired set of a type resets its
// retry state, so the change is tried immediately. A duplicate that changes
// nothing does not: it carries no new information and must not shorten an
// ongoing backoff.
func (r *Reconciler) handle(ev AddrEvent) {
	rec := ev.Record
	if !r.cfg.WantsFamily(rec.Type) {
		return
	}
	ip, ok := normalizeIP(rec)
	if !ok {
		r.logf("hostrecord: ignoring invalid %s address %q", rec.Type, rec.IP)
		return
	}
	s := r.state[rec.Type]
	_, present := s.desired[ip]
	switch ev.Action {
	case models.Delete:
		if !present {
			return
		}
		delete(s.desired, ip)
	default:
		if present {
			return
		}
		s.desired[ip] = struct{}{}
	}
	s.attempts = 0
	s.nextTry = time.Time{}
}

// process runs one sync pass: for each type that needs a sync and whose
// retry time has come, it calls DNS.Sync with the complete sorted address
// list. Types are independent: one failing does not delay the other.
// Nothing is recorded if ctx is cancelled during the call.
func (r *Reconciler) process(ctx context.Context) {
	for _, t := range recordTypes {
		if ctx.Err() != nil {
			return
		}
		s := r.state[t]
		if !s.needsSync() {
			continue
		}
		now := r.now()
		if now.Before(s.nextTry) {
			continue
		}

		ips := sortedIPs(s.desired)
		err := r.dns.Sync(ctx, t, ips)
		if err != nil {
			if ctx.Err() != nil {
				return // shutting down, not a real failure
			}
			s.uncertain = true
			s.attempts++
			delay := r.backoff(s.attempts)
			s.nextTry = now.Add(delay)
			r.logf("hostrecord: sync %s failed (attempt %d), retry in %s: %v", t, s.attempts, delay, err)
			continue
		}

		r.logChanges(t, s.published, s.desired)
		s.published = copySet(s.desired)
		s.uncertain = false
		s.attempts = 0
		s.nextTry = time.Time{}
	}
}

// logChanges logs one line per address added to or removed from the record
// set. If the sync changed nothing we know of (a retry after an uncertain
// failure), it logs the resulting set instead.
func (r *Reconciler) logChanges(t models.RecordType, old, cur map[string]struct{}) {
	logged := false
	for _, ip := range sortedIPs(cur) {
		if _, ok := old[ip]; !ok {
			r.logf("hostrecord upsert %s %s", t, ip)
			logged = true
		}
	}
	for _, ip := range sortedIPs(old) {
		if _, ok := cur[ip]; !ok {
			r.logf("hostrecord delete %s %s", t, ip)
			logged = true
		}
	}
	if !logged {
		if len(cur) == 0 {
			r.logf("hostrecord delete %s (record set)", t)
		} else {
			r.logf("hostrecord synced %s %v", t, sortedIPs(cur))
		}
	}
}

// backoff returns the retry delay after the given number of consecutive
// failures (1-based): base, 2*base, 4*base, ... capped at the maximum.
func (r *Reconciler) backoff(attempts int) time.Duration {
	d := r.backoffBase
	for i := 1; i < attempts; i++ {
		d *= 2
		if d >= r.backoffMax || d <= 0 {
			return r.backoffMax
		}
	}
	if d > r.backoffMax {
		return r.backoffMax
	}
	return d
}

// nextWake returns how long Run may sleep: the tick interval, or less if a
// retry becomes due sooner (never less than 1ms, to avoid a busy loop).
func (r *Reconciler) nextWake() time.Duration {
	wake := r.tick
	now := r.now()
	for _, t := range recordTypes {
		s := r.state[t]
		if !s.needsSync() || s.nextTry.IsZero() {
			continue
		}
		if d := s.nextTry.Sub(now); d < wake {
			wake = d
		}
	}
	if wake < time.Millisecond {
		wake = time.Millisecond
	}
	return wake
}

// normalizeIP returns the canonical text form of rec's address, or false if
// it does not parse or does not match the record type (A needs IPv4, AAAA
// needs IPv6, zone stripped). Canonical form makes set membership independent of spelling.
func normalizeIP(rec models.Record) (string, bool) {
	addr, err := netip.ParseAddr(rec.IP)
	if err != nil {
		return "", false
	}
	switch rec.Type {
	case models.TypeA:
		if !addr.Is4() {
			return "", false
		}
	case models.TypeAAAA:
		if !addr.Is6() || addr.Is4In6() {
			return "", false
		}
		addr = addr.WithZone("")
	default:
		return "", false
	}
	return addr.String(), true
}

// sortedIPs returns the set as a sorted (lexical) slice. The slice is never
// nil, so an empty set is passed to Sync as an empty list.
func sortedIPs(set map[string]struct{}) []string {
	ips := make([]string, 0, len(set))
	for ip := range set {
		ips = append(ips, ip)
	}
	sort.Strings(ips)
	return ips
}

func copySet(set map[string]struct{}) map[string]struct{} {
	c := make(map[string]struct{}, len(set))
	for ip := range set {
		c[ip] = struct{}{}
	}
	return c
}

func sameSet(a, b map[string]struct{}) bool {
	if len(a) != len(b) {
		return false
	}
	for ip := range a {
		if _, ok := b[ip]; !ok {
			return false
		}
	}
	return true
}
