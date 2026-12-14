package main

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"hostrecord/models"
)

// fakeDNS records Sync calls and returns scripted results. Results are
// queued per record type; an empty queue means success. It is safe for use
// from the Run goroutine and the test goroutine.
type fakeDNS struct {
	mu     sync.Mutex
	calls  []string // formatted like "A[1.2.3.4+5.6.7.8]"
	script map[models.RecordType][]bool
	called chan struct{} // receives one value per call

	// block, if non-nil, makes Sync wait for it or for ctx; started is
	// closed when the first blocked Sync begins.
	block   chan struct{}
	started chan struct{}
}

var errScripted = errors.New("scripted failure")

func newFakeDNS() *fakeDNS {
	return &fakeDNS{
		script: make(map[models.RecordType][]bool),
		called: make(chan struct{}, 1000),
	}
}

// queue appends scripted results (true = success) for type t.
func (f *fakeDNS) queue(t models.RecordType, ok ...bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.script[t] = append(f.script[t], ok...)
}

func (f *fakeDNS) Sync(ctx context.Context, t models.RecordType, ips []string) error {
	f.mu.Lock()
	f.calls = append(f.calls, formatCall(t, ips))
	ok := true
	if q := f.script[t]; len(q) > 0 {
		ok, f.script[t] = q[0], q[1:]
	}
	block, started := f.block, f.started
	f.mu.Unlock()
	f.called <- struct{}{}

	if block != nil {
		close(started)
		select {
		case <-block:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if !ok {
		return errScripted
	}
	return nil
}

// take returns the calls recorded since the last take.
func (f *fakeDNS) take() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.calls
	f.calls = nil
	return c
}

// pending returns the number of scripted results not yet consumed.
func (f *fakeDNS) pending() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, q := range f.script {
		n += len(q)
	}
	return n
}

func formatCall(t models.RecordType, ips []string) string {
	return fmt.Sprintf("%s[%s]", t, strings.Join(ips, "+"))
}

// fakeClock is a manually advanced clock.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// quietLog returns a log function that collects lines (to keep test output
// clean and allow assertions) and a getter for them.
func quietLog() (func(string, ...any), func() []string) {
	var mu sync.Mutex
	var lines []string
	logf := func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		lines = append(lines, fmt.Sprintf(format, args...))
	}
	get := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), lines...)
	}
	return logf, get
}

// csvStep is one row of a reconcile fixture.
type csvStep struct {
	line       int
	action     string // upsert, delete or tick
	typ        models.RecordType
	ip         string
	advance    time.Duration
	syncResult string
	expect     string
}

// csvCase is a named scenario: all rows sharing a Case value.
type csvCase struct {
	name  string
	stack Stack
	steps []csvStep
}

// loadReconcileCSV reads a fixture with the columns
//
//	Case,Stack,Action,Type,IP,Advance,SyncResult,Expect
//
// Rows with the same Case form one scenario, run in file order. Action is
// "upsert" or "delete" (feed an event: Type, IP) or "tick" (advance the fake
// clock by Advance seconds, then run one sync pass). SyncResult queues
// scripted Sync results as space-separated "A:fail" / "AAAA:ok" tokens;
// unscripted calls succeed. Expect lists the Sync calls a tick must make, in
// order, as space-separated "A[ip+ip]" tokens ("-" for none, "A[]" for an
// empty set). Time is always an offset, never absolute.
func loadReconcileCSV(t *testing.T, path string) []*csvCase {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer f.Close()

	r := csv.NewReader(f)
	header, err := r.Read()
	if err != nil {
		t.Fatalf("read header of %s: %v", path, err)
	}
	want := []string{"Case", "Stack", "Action", "Type", "IP", "Advance", "SyncResult", "Expect"}
	if strings.Join(header, ",") != strings.Join(want, ",") {
		t.Fatalf("%s: header %v, want %v", path, header, want)
	}

	var cases []*csvCase
	byName := map[string]*csvCase{}
	for line := 2; ; line++ {
		rec, err := r.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("%s:%d: %v", path, line, err)
		}
		stack, err := strconv.Atoi(rec[1])
		if err != nil {
			t.Fatalf("%s:%d: bad Stack %q", path, line, rec[1])
		}
		c := byName[rec[0]]
		if c == nil {
			c = &csvCase{name: rec[0], stack: Stack(stack)}
			byName[rec[0]] = c
			cases = append(cases, c)
		} else if c.stack != Stack(stack) {
			t.Fatalf("%s:%d: case %s changes Stack", path, line, rec[0])
		}
		step := csvStep{line: line, action: rec[2], typ: models.RecordType(rec[3]), ip: rec[4], syncResult: rec[6], expect: rec[7]}
		switch step.action {
		case "upsert", "delete":
		case "tick":
			secs := 0
			if rec[5] != "" {
				if secs, err = strconv.Atoi(rec[5]); err != nil {
					t.Fatalf("%s:%d: bad Advance %q", path, line, rec[5])
				}
			}
			step.advance = time.Duration(secs) * time.Second
		default:
			t.Fatalf("%s:%d: unknown Action %q", path, line, step.action)
		}
		c.steps = append(c.steps, step)
	}
	if len(cases) == 0 {
		t.Fatalf("%s: no rows", path)
	}
	return cases
}

// runReconcileCSV runs every scenario of a fixture against a fresh
// Reconciler, driving handle and process directly (no goroutines, no sleeps).
func runReconcileCSV(t *testing.T, path string) {
	for _, c := range loadReconcileCSV(t, path) {
		t.Run(c.name, func(t *testing.T) {
			dns := newFakeDNS()
			clock := newFakeClock()
			logf, _ := quietLog()
			rc := NewReconciler(&Config{Stack: c.stack}, dns, WithClock(clock.Now), WithLogf(logf))

			for _, s := range c.steps {
				where := fmt.Sprintf("%s:%d", path, s.line)
				for _, tok := range strings.Fields(s.syncResult) {
					typ, res, ok := strings.Cut(tok, ":")
					if !ok || (res != "ok" && res != "fail") {
						t.Fatalf("%s: bad SyncResult token %q", where, tok)
					}
					dns.queue(models.RecordType(typ), res == "ok")
				}
				switch s.action {
				case "upsert", "delete":
					action := models.Upsert
					if s.action == "delete" {
						action = models.Delete
					}
					rc.handle(AddrEvent{Action: action, Record: models.Record{Type: s.typ, IP: s.ip}})
					if got := dns.take(); len(got) != 0 {
						t.Fatalf("%s: event must not sync by itself, got %v", where, got)
					}
				case "tick":
					clock.Advance(s.advance)
					rc.process(context.Background())
					got := strings.Join(dns.take(), " ")
					if got == "" {
						got = "-"
					}
					if got != s.expect {
						t.Errorf("%s: sync calls = %q, want %q", where, got, s.expect)
					}
				}
			}
			if n := dns.pending(); n != 0 {
				t.Errorf("%d scripted sync results were never used", n)
			}
		})
	}
}

func TestSingleStackCSV(t *testing.T)  { runReconcileCSV(t, "testdata/single_stack_test.csv") }
func TestDualStackCSV(t *testing.T)    { runReconcileCSV(t, "testdata/dual_stack_test.csv") }
func TestMultiAddressCSV(t *testing.T) { runReconcileCSV(t, "testdata/multi_address_test.csv") }
func TestDeleteCSV(t *testing.T)       { runReconcileCSV(t, "testdata/delete_test.csv") }
func TestRetryCSV(t *testing.T)        { runReconcileCSV(t, "testdata/retry_test.csv") }

// TestBackoff checks the delay sequence: doubling from 2s, capped at 5min,
// without overflow for absurd attempt counts.
func TestBackoff(t *testing.T) {
	r := NewReconciler(&Config{}, newFakeDNS())
	tests := []struct {
		attempts int
		want     time.Duration
	}{
		{1, 2 * time.Second},
		{2, 4 * time.Second},
		{3, 8 * time.Second},
		{4, 16 * time.Second},
		{8, 256 * time.Second},
		{9, 300 * time.Second},
		{10, 300 * time.Second},
		{1000, 300 * time.Second},
	}
	for _, tt := range tests {
		if got := r.backoff(tt.attempts); got != tt.want {
			t.Errorf("backoff(%d) = %s, want %s", tt.attempts, got, tt.want)
		}
	}
	custom := NewReconciler(&Config{}, newFakeDNS(), WithBackoff(time.Second, 3*time.Second))
	if got := custom.backoff(5); got != 3*time.Second {
		t.Errorf("custom backoff(5) = %s, want 3s", got)
	}
}

// TestNextWake checks that the idle wait is the tick, shortened to the
// earliest pending retry.
func TestNextWake(t *testing.T) {
	dns := newFakeDNS()
	dns.queue(models.TypeA, false)
	clock := newFakeClock()
	logf, _ := quietLog()
	r := NewReconciler(&Config{}, dns, WithClock(clock.Now), WithLogf(logf))

	if got := r.nextWake(); got != 5*time.Second {
		t.Errorf("idle wake = %s, want 5s", got)
	}
	r.handle(upsertEv(models.TypeA, "192.0.2.10"))
	r.process(context.Background()) // fails, retry in 2s
	if got := r.nextWake(); got != 2*time.Second {
		t.Errorf("wake during backoff = %s, want 2s", got)
	}
	clock.Advance(time.Second)
	if got := r.nextWake(); got != time.Second {
		t.Errorf("wake after 1s = %s, want 1s", got)
	}
	clock.Advance(time.Hour)
	if got := r.nextWake(); got != time.Millisecond {
		t.Errorf("overdue wake = %s, want 1ms", got)
	}
}

// TestLogMessages checks the log format on success and failure.
func TestLogMessages(t *testing.T) {
	dns := newFakeDNS()
	clock := newFakeClock()
	logf, lines := quietLog()
	r := NewReconciler(&Config{}, dns, WithClock(clock.Now), WithLogf(logf))
	ctx := context.Background()

	r.handle(upsertEv(models.TypeA, "1.2.3.4"))
	r.process(ctx)
	dns.queue(models.TypeAAAA, false, false)
	r.handle(upsertEv(models.TypeAAAA, "2001:db8::1"))
	r.process(ctx)
	clock.Advance(2 * time.Second)
	r.process(ctx) // second failure: retry in 4s
	clock.Advance(4 * time.Second)
	r.process(ctx) // succeeds
	r.handle(deleteEv(models.TypeA, "1.2.3.4"))
	r.process(ctx)

	want := []string{
		"hostrecord upsert A 1.2.3.4",
		"hostrecord: sync AAAA failed (attempt 1), retry in 2s: scripted failure",
		"hostrecord: sync AAAA failed (attempt 2), retry in 4s: scripted failure",
		"hostrecord upsert AAAA 2001:db8::1",
		"hostrecord delete A 1.2.3.4",
	}
	got := lines()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("log lines:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// runAsync starts Run in a goroutine and returns its result channel.
func runAsync(ctx context.Context, r *Reconciler, events <-chan AddrEvent) <-chan error {
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx, events) }()
	return done
}

func waitErr(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return")
		return nil
	}
}

func waitCall(t *testing.T, dns *fakeDNS) {
	t.Helper()
	select {
	case <-dns.called:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for a Sync call")
	}
}

func upsertEv(typ models.RecordType, ip string) AddrEvent {
	return AddrEvent{Action: models.Upsert, Record: models.Record{Type: typ, IP: ip}}
}

func deleteEv(typ models.RecordType, ip string) AddrEvent {
	return AddrEvent{Action: models.Delete, Record: models.Record{Type: typ, IP: ip}}
}

// TestRunCancelReturnsNil checks that cancelling ctx stops an idle loop with
// no error.
func TestRunCancelReturnsNil(t *testing.T) {
	logf, _ := quietLog()
	r := NewReconciler(&Config{}, newFakeDNS(), WithLogf(logf))
	ctx, cancel := context.WithCancel(context.Background())
	done := runAsync(ctx, r, make(chan AddrEvent))
	cancel()
	if err := waitErr(t, done); err != nil {
		t.Errorf("Run returned %v, want nil", err)
	}
}

// TestRunCancelBeforeStart checks Run with an already-cancelled context.
func TestRunCancelBeforeStart(t *testing.T) {
	dns := newFakeDNS()
	logf, _ := quietLog()
	r := NewReconciler(&Config{}, dns, WithLogf(logf))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	events := make(chan AddrEvent, 1)
	events <- upsertEv(models.TypeA, "192.0.2.10")
	if err := waitErr(t, runAsync(ctx, r, events)); err != nil {
		t.Errorf("Run returned %v, want nil", err)
	}
	if got := dns.take(); len(got) != 0 {
		t.Errorf("no sync expected after cancel, got %v", got)
	}
}

// TestRunCancelDuringSync checks that a Sync interrupted by shutdown is not
// logged as a failure and Run still returns nil.
func TestRunCancelDuringSync(t *testing.T) {
	dns := newFakeDNS()
	dns.block = make(chan struct{})
	dns.started = make(chan struct{})
	logf, lines := quietLog()
	r := NewReconciler(&Config{}, dns, WithLogf(logf))
	ctx, cancel := context.WithCancel(context.Background())
	events := make(chan AddrEvent, 1)
	events <- upsertEv(models.TypeA, "192.0.2.10")
	done := runAsync(ctx, r, events)
	<-dns.started
	cancel()
	if err := waitErr(t, done); err != nil {
		t.Errorf("Run returned %v, want nil", err)
	}
	for _, l := range lines() {
		if strings.Contains(l, "failed") {
			t.Errorf("shutdown logged as failure: %q", l)
		}
	}
}

// TestRunProcessesQueuedEventsOnClose checks that closing the channel stops
// Run only after queued events are applied and synced, and that a burst is
// coalesced into the final desired set.
func TestRunProcessesQueuedEventsOnClose(t *testing.T) {
	dns := newFakeDNS()
	logf, _ := quietLog()
	r := NewReconciler(&Config{}, dns, WithLogf(logf))
	events := make(chan AddrEvent, 10)
	events <- upsertEv(models.TypeA, "192.0.2.10")
	events <- upsertEv(models.TypeA, "198.51.100.7")
	events <- deleteEv(models.TypeA, "198.51.100.7") // coalesced away
	events <- upsertEv(models.TypeAAAA, "2001:db8::1")
	close(events)

	if err := waitErr(t, runAsync(context.Background(), r, events)); err != nil {
		t.Errorf("Run returned %v, want nil", err)
	}
	got := strings.Join(dns.take(), " ")
	want := "A[192.0.2.10] AAAA[2001:db8::1]"
	if got != want {
		t.Errorf("sync calls = %q, want %q", got, want)
	}
}

// TestRunBurstAddThenDeleteCoalesces checks that add+delete queued together
// produce no Sync at all when nothing was published.
func TestRunBurstAddThenDeleteCoalesces(t *testing.T) {
	dns := newFakeDNS()
	logf, _ := quietLog()
	r := NewReconciler(&Config{}, dns, WithLogf(logf))
	events := make(chan AddrEvent, 4)
	events <- upsertEv(models.TypeA, "192.0.2.10")
	events <- deleteEv(models.TypeA, "192.0.2.10")
	close(events)
	if err := waitErr(t, runAsync(context.Background(), r, events)); err != nil {
		t.Fatalf("Run returned %v", err)
	}
	if got := dns.take(); len(got) != 0 {
		t.Errorf("expected no sync, got %v", got)
	}
}

// TestRunRetriesWithoutBlocking drives the real loop with a fake clock and
// wake-up source: a failed sync is retried when the wake-up fires after the
// backoff, and events arriving during the backoff are still read at once.
func TestRunRetriesWithoutBlocking(t *testing.T) {
	dns := newFakeDNS()
	dns.queue(models.TypeA, false, false)
	clock := newFakeClock()
	logf, _ := quietLog()

	waits := make(chan time.Duration, 100)
	wake := make(chan time.Time)
	after := func(d time.Duration) <-chan time.Time {
		waits <- d
		return wake
	}
	r := NewReconciler(&Config{}, dns, WithClock(clock.Now), WithAfter(after), WithLogf(logf))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	events := make(chan AddrEvent)
	done := runAsync(ctx, r, events)

	nextWait := func() time.Duration {
		t.Helper()
		select {
		case d := <-waits:
			return d
		case <-time.After(5 * time.Second):
			t.Fatal("Run did not wait")
			return 0
		}
	}

	if d := nextWait(); d != 5*time.Second {
		t.Errorf("idle wait = %s, want 5s", d)
	}
	events <- upsertEv(models.TypeA, "192.0.2.10")
	waitCall(t, dns) // fails
	if d := nextWait(); d != 2*time.Second {
		t.Errorf("wait after first failure = %s, want 2s", d)
	}

	// An unrelated event is handled right away, during the backoff.
	events <- upsertEv(models.TypeAAAA, "2001:db8::1")
	waitCall(t, dns)
	if d := nextWait(); d != 2*time.Second {
		t.Errorf("wait with A still in backoff = %s, want 2s", d)
	}

	// The wake-up fires after the backoff: A is retried (fails again, 4s).
	clock.Advance(2 * time.Second)
	wake <- clock.Now()
	waitCall(t, dns)
	if d := nextWait(); d != 4*time.Second {
		t.Errorf("wait after second failure = %s, want 4s", d)
	}

	// Third attempt succeeds.
	clock.Advance(4 * time.Second)
	wake <- clock.Now()
	waitCall(t, dns)
	if d := nextWait(); d != 5*time.Second {
		t.Errorf("idle wait after success = %s, want 5s", d)
	}

	cancel()
	if err := waitErr(t, done); err != nil {
		t.Errorf("Run returned %v, want nil", err)
	}
	got := strings.Join(dns.take(), " ")
	want := "A[192.0.2.10] AAAA[2001:db8::1] A[192.0.2.10] A[192.0.2.10]"
	if got != want {
		t.Errorf("sync calls = %q, want %q", got, want)
	}
}
