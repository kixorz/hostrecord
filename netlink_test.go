package main

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"hostrecord/models"
)

// readCSV returns the rows of a testdata file without the header. Lines
// starting with # are comments.
func readCSV(t *testing.T, path string) [][]string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer f.Close()
	r := csv.NewReader(f)
	r.Comment = '#'
	rows, err := r.ReadAll()
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return rows[1:]
}

func TestClassifyAddrFromCSV(t *testing.T) {
	for i, row := range readCSV(t, "testdata/link_local_test.csv") {
		ip, stack, wantType, wantIP, wantOK := row[0], row[1], row[2], row[3], row[4]
		t.Run(fmt.Sprintf("%02d_%s_stack%s", i, ip, stack), func(t *testing.T) {
			s, err := strconv.Atoi(stack)
			if err != nil {
				t.Fatalf("bad stack %q", stack)
			}
			parsed := net.ParseIP(ip)
			if parsed == nil {
				t.Fatalf("bad ip %q", ip)
			}
			rec, ok := classifyAddr(parsed, Stack(s))
			if ok != (wantOK == "true") {
				t.Fatalf("accepted = %v, want %s (rec %+v)", ok, wantOK, rec)
			}
			if !ok {
				if rec != (models.Record{}) {
					t.Errorf("rejected but record = %+v", rec)
				}
				return
			}
			if string(rec.Type) != wantType || rec.IP != wantIP {
				t.Errorf("record = %+v, want {%s %s}", rec, wantType, wantIP)
			}
		})
	}
}

// The kernel returns IPv4 as 4 bytes and IPv6 as 16; both forms of the same
// IPv4 address must classify identically.
func TestClassifyAddrRawLengths(t *testing.T) {
	v4 := net.IPv4(192, 0, 2, 1)
	for _, ip := range []net.IP{v4, v4.To4(), v4.To16()} {
		rec, ok := classifyAddr(ip, StackDual)
		if !ok || rec != (models.Record{Type: models.TypeA, IP: "192.0.2.1"}) {
			t.Errorf("len %d: got %+v %v", len(ip), rec, ok)
		}
	}
	for _, ip := range []net.IP{nil, {}, {1, 2, 3}, make(net.IP, 17)} {
		if rec, ok := classifyAddr(ip, StackDual); ok {
			t.Errorf("malformed %v accepted as %+v", []byte(ip), rec)
		}
	}
}

func rec4(ip string) models.Record  { return models.Record{Type: models.TypeA, IP: ip} }
func rec6(ip string) models.Record  { return models.Record{Type: models.TypeAAAA, IP: ip} }
func up(r models.Record) AddrEvent  { return AddrEvent{Action: models.Upsert, Record: r} }
func del(r models.Record) AddrEvent { return AddrEvent{Action: models.Delete, Record: r} }

func add(idx int, ip string, flags uint32) addrUpdate {
	return addrUpdate{Index: idx, IP: net.ParseIP(ip), Flags: flags, Added: true}
}

func gone(idx int, ip string) addrUpdate {
	return addrUpdate{Index: idx, IP: net.ParseIP(ip)}
}

func eventsEqual(a, b []AddrEvent) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestTrackerUpdate(t *testing.T) {
	tr := newAddrTracker(StackDual)
	steps := []struct {
		name string
		in   addrUpdate
		want []AddrEvent
	}{
		{"add v4", add(2, "192.0.2.10", 0), []AddrEvent{up(rec4("192.0.2.10"))}},
		{"duplicate add is silent", add(2, "192.0.2.10", 0), nil},
		{"add v6", add(2, "2001:db8::1", 0), []AddrEvent{up(rec6("2001:db8::1"))}},
		{"link-local ignored", add(2, "fe80::1", 0), nil},
		{"tentative not published", add(2, "2001:db8::2", ifaFTentative), nil},
		{"dad completes", add(2, "2001:db8::2", 0), []AddrEvent{up(rec6("2001:db8::2"))}},
		{"deprecated-style flags kept", add(2, "2001:db8::2", 0x20), nil},
		{"delete v4", gone(2, "192.0.2.10"), []AddrEvent{del(rec4("192.0.2.10"))}},
		{"delete unknown is silent", gone(2, "192.0.2.99"), nil},
		{"delete link-local ignored", gone(2, "fe80::1"), nil},
		{"known address turns dad-failed", add(2, "2001:db8::2", ifaFDadFailed), []AddrEvent{del(rec6("2001:db8::2"))}},
		{"loopback ignored", add(2, "::1", 0), nil},
	}
	for _, s := range steps {
		if got := tr.update(s.in); !eventsEqual(got, s.want) {
			t.Errorf("%s: got %v, want %v", s.name, got, s.want)
		}
	}
}

// IPv6 temporary (privacy) addresses are skipped unless asked for. The same
// bit means "secondary" on IPv4 and must never hide a normal address.
func TestTrackerTemporary(t *testing.T) {
	steps := []struct {
		name      string
		temporary bool
		in        addrUpdate
		want      []AddrEvent
	}{
		{"temp v6 skipped by default", false, add(2, "2001:db8::a", ifaFTemporary), nil},
		{"temp v6 with other flags skipped", false, add(2, "2001:db8::a", ifaFTemporary|0x20), nil},
		{"stable v6 published", false, add(2, "2001:db8::1", 0), []AddrEvent{up(rec6("2001:db8::1"))}},
		{"secondary v4 still published", false, add(2, "192.0.2.11", ifaFTemporary), []AddrEvent{up(rec4("192.0.2.11"))}},
		{"temp v6 published when enabled", true, add(2, "2001:db8::a", ifaFTemporary), []AddrEvent{up(rec6("2001:db8::a"))}},
		{"temp v6 delete when enabled", true, gone(2, "2001:db8::a"), []AddrEvent{del(rec6("2001:db8::a"))}},
	}
	trs := map[bool]*addrTracker{false: newAddrTracker(StackDual), true: newAddrTracker(StackDual)}
	trs[true].temporary = true
	for _, s := range steps {
		if got := trs[s.temporary].update(s.in); !eventsEqual(got, s.want) {
			t.Errorf("%s: got %v, want %v", s.name, got, s.want)
		}
	}

	// delete of a skipped temporary address is silent
	if got := trs[false].update(gone(2, "2001:db8::a")); got != nil {
		t.Errorf("delete of skipped temp address: %v", got)
	}

	// the stable address is kept when a known address turns out to be temporary
	tr := newAddrTracker(StackDual)
	tr.update(add(2, "2001:db8::b", 0))
	if got := tr.update(add(2, "2001:db8::b", ifaFTemporary)); !eventsEqual(got, []AddrEvent{del(rec6("2001:db8::b"))}) {
		t.Errorf("known address re-reported as temporary: %v", got)
	}

	// sync (startup dump and resync) applies the same rule
	tr = newAddrTracker(StackDual)
	got := tr.sync([]addrUpdate{add(2, "2001:db8::1", 0), add(2, "2001:db8::a", ifaFTemporary), add(2, "192.0.2.11", ifaFTemporary)}, true)
	if want := []AddrEvent{up(rec4("192.0.2.11")), up(rec6("2001:db8::1"))}; !eventsEqual(got, want) {
		t.Errorf("sync without temporary: got %v, want %v", got, want)
	}
	tr = newAddrTracker(StackDual)
	tr.temporary = true
	got = tr.sync([]addrUpdate{add(2, "2001:db8::1", 0), add(2, "2001:db8::a", ifaFTemporary)}, true)
	if want := []AddrEvent{up(rec6("2001:db8::1")), up(rec6("2001:db8::a"))}; !eventsEqual(got, want) {
		t.Errorf("sync with temporary: got %v, want %v", got, want)
	}
}

func TestTrackerUpdateStack(t *testing.T) {
	tr := newAddrTracker(StackIPv6)
	if got := tr.update(add(2, "192.0.2.10", 0)); got != nil {
		t.Errorf("v4 on v6-only stack: %v", got)
	}
	if got := tr.update(add(2, "2001:db8::1", 0)); !eventsEqual(got, []AddrEvent{up(rec6("2001:db8::1"))}) {
		t.Errorf("v6 on v6-only stack: %v", got)
	}
}

func TestTrackerSync(t *testing.T) {
	tr := newAddrTracker(StackDual)

	// startup: everything current is announced, sorted, without link-local
	got := tr.sync([]addrUpdate{
		add(2, "2001:db8::2", 0), add(2, "fe80::1", 0), add(2, "192.0.2.10", 0),
		add(2, "2001:db8::1", 0), add(2, "2001:db8::3", ifaFTentative),
	}, true)
	want := []AddrEvent{up(rec4("192.0.2.10")), up(rec6("2001:db8::1")), up(rec6("2001:db8::2"))}
	if !eventsEqual(got, want) {
		t.Fatalf("initial sync: got %v, want %v", got, want)
	}

	// resubscribe after overflow: all re-announced (emitAll), vanished ones deleted
	got = tr.sync([]addrUpdate{add(2, "192.0.2.11", 0), add(2, "2001:db8::1", 0)}, true)
	want = []AddrEvent{up(rec4("192.0.2.11")), up(rec6("2001:db8::1")), del(rec4("192.0.2.10")), del(rec6("2001:db8::2"))}
	if !eventsEqual(got, want) {
		t.Fatalf("resync: got %v, want %v", got, want)
	}

	// periodic diff: nothing new, nothing emitted
	got = tr.sync([]addrUpdate{add(2, "192.0.2.11", 0), add(2, "2001:db8::1", 0)}, false)
	if len(got) != 0 {
		t.Fatalf("diff sync with no change: %v", got)
	}

	// periodic diff: new one only, and removals
	got = tr.sync([]addrUpdate{add(2, "2001:db8::9", 0), add(2, "2001:db8::1", 0)}, false)
	want = []AddrEvent{up(rec6("2001:db8::9")), del(rec4("192.0.2.11"))}
	if !eventsEqual(got, want) {
		t.Fatalf("diff sync: got %v, want %v", got, want)
	}

	// interface gone: everything deleted
	got = tr.sync(nil, false)
	want = []AddrEvent{del(rec6("2001:db8::1")), del(rec6("2001:db8::9"))}
	if !eventsEqual(got, want) {
		t.Fatalf("empty sync: got %v, want %v", got, want)
	}
}

// ---- watcher loop against a fake kernel -----------------------------------

type fakeSub struct {
	ch     chan addrUpdate
	mu     sync.Mutex
	err    error
	closed bool
}

func newFakeSub() *fakeSub { return &fakeSub{ch: make(chan addrUpdate, 16)} }

// fail simulates the library closing the stream after a receive error.
func (s *fakeSub) fail(err error) {
	s.mu.Lock()
	s.err = err
	s.mu.Unlock()
	close(s.ch)
}
func (s *fakeSub) Updates() <-chan addrUpdate { return s.ch }
func (s *fakeSub) Err() error                 { s.mu.Lock(); defer s.mu.Unlock(); return s.err }
func (s *fakeSub) Close()                     { s.mu.Lock(); s.closed = true; s.mu.Unlock() }
func (s *fakeSub) isClosed() bool             { s.mu.Lock(); defer s.mu.Unlock(); return s.closed }

type fakeKernel struct {
	mu      sync.Mutex
	links   map[int]string // index -> name
	addrs   map[int][]addrUpdate
	subs    []*fakeSub
	subErrs []error // consumed by Subscribe, one per call
	listErr error
	subCh   chan *fakeSub
}

func newFakeKernel() *fakeKernel {
	return &fakeKernel{
		links: map[int]string{}, addrs: map[int][]addrUpdate{}, subCh: make(chan *fakeSub, 16),
	}
}

func (k *fakeKernel) Subscribe(ctx context.Context) (addrSubscription, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if len(k.subErrs) > 0 {
		err := k.subErrs[0]
		k.subErrs = k.subErrs[1:]
		if err != nil {
			return nil, err
		}
	}
	s := newFakeSub()
	k.subs = append(k.subs, s)
	// Never block here: this runs under k.mu, and a slow machine can resubscribe
	// more often than the test reads subCh. k.subs keeps every subscription.
	select {
	case k.subCh <- s:
	default:
	}
	return s, nil
}

func (k *fakeKernel) Addrs(name string) ([]addrUpdate, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.listErr != nil {
		return nil, k.listErr
	}
	for idx, n := range k.links {
		if n == name {
			return append([]addrUpdate(nil), k.addrs[idx]...), nil
		}
	}
	return nil, fmt.Errorf("%s: %w", name, errNoInterface)
}

func (k *fakeKernel) InterfaceName(index int) (string, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if n, ok := k.links[index]; ok {
		return n, nil
	}
	return "", errors.New("no such link")
}

func (k *fakeKernel) setLink(idx int, name string, addrs ...addrUpdate) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.links[idx] = name
	k.addrs[idx] = addrs
}

func (k *fakeKernel) dropLink(idx int) {
	k.mu.Lock()
	defer k.mu.Unlock()
	delete(k.links, idx)
	delete(k.addrs, idx)
}

func fastWatcher(t *testing.T, stack Stack, k *fakeKernel) *ifaceWatcher {
	t.Helper()
	w, err := newIfaceWatcher(&Config{Interface: "eth2", Stack: stack}, k)
	if err != nil {
		t.Fatal(err)
	}
	w.timing = watchTimings{
		backoffMin:     time.Millisecond,
		backoffMax:     5 * time.Millisecond,
		pollInterval:   5 * time.Millisecond,
		resyncInterval: time.Hour,
	}
	w.logf = t.Logf
	return w
}

type running struct {
	events chan AddrEvent
	done   chan error
	cancel context.CancelFunc
}

func start(t *testing.T, w Watcher) *running {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	r := &running{events: make(chan AddrEvent, 64), done: make(chan error, 1), cancel: cancel}
	go func() { r.done <- w.Watch(ctx, r.events) }()
	t.Cleanup(func() { cancel() })
	return r
}

func (r *running) expect(t *testing.T, want ...AddrEvent) {
	t.Helper()
	for i, w := range want {
		select {
		case got := <-r.events:
			if got != w {
				t.Fatalf("event %d: got %v, want %v", i, got, w)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("event %d: timed out waiting for %v", i, w)
		}
	}
}

func (r *running) expectNone(t *testing.T) {
	t.Helper()
	select {
	case got := <-r.events:
		t.Fatalf("unexpected event %v", got)
	case <-time.After(50 * time.Millisecond):
	}
}

func (r *running) stop(t *testing.T) {
	t.Helper()
	r.cancel()
	select {
	case err := <-r.done:
		if err != nil {
			t.Errorf("Watch returned %v after cancel, want nil", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Watch did not return after cancel")
	}
}

func TestWatchInitialThenLive(t *testing.T) {
	k := newFakeKernel()
	k.setLink(2, "eth2", add(2, "192.0.2.10", 0), add(2, "fe80::1", 0), add(2, "2001:db8::1", 0))
	k.setLink(3, "lan", add(3, "10.0.0.1", 0))
	w := fastWatcher(t, StackDual, k)
	r := start(t, w)

	r.expect(t, up(rec4("192.0.2.10")), up(rec6("2001:db8::1")))
	sub := <-k.subCh

	sub.ch <- add(3, "10.0.0.2", 0) // other interface
	sub.ch <- add(9, "10.9.9.9", 0) // unknown index
	sub.ch <- add(2, "2001:db8::5", ifaFTentative)
	sub.ch <- add(2, "2001:db8::5", 0)
	sub.ch <- add(2, "fe80::2", 0)
	sub.ch <- gone(2, "192.0.2.10")
	r.expect(t, up(rec6("2001:db8::5")), del(rec4("192.0.2.10")))
	r.expectNone(t)
	r.stop(t)
	if !sub.isClosed() {
		t.Error("subscription not closed on shutdown")
	}
}

func TestWatchStackFilter(t *testing.T) {
	k := newFakeKernel()
	k.setLink(2, "eth2", add(2, "192.0.2.10", 0), add(2, "2001:db8::1", 0))
	r := start(t, fastWatcher(t, StackIPv4, k))
	r.expect(t, up(rec4("192.0.2.10")))
	sub := <-k.subCh
	sub.ch <- add(2, "2001:db8::2", 0)
	r.expectNone(t)
	r.stop(t)
}

// ENOBUFS: the library closes the stream. The watcher must resubscribe,
// re-announce what is there and delete what disappeared while blind.
func TestWatchResyncAfterOverflow(t *testing.T) {
	k := newFakeKernel()
	k.setLink(2, "eth2", add(2, "192.0.2.10", 0), add(2, "2001:db8::1", 0))
	r := start(t, fastWatcher(t, StackDual, k))
	r.expect(t, up(rec4("192.0.2.10")), up(rec6("2001:db8::1")))
	sub1 := <-k.subCh

	// while "blind": v4 replaced, v6 kept
	k.setLink(2, "eth2", add(2, "192.0.2.11", 0), add(2, "2001:db8::1", 0))
	sub1.fail(errors.New("Receive failed: no buffer space available"))

	r.expect(t, up(rec4("192.0.2.11")), up(rec6("2001:db8::1")), del(rec4("192.0.2.10")))
	sub2 := <-k.subCh
	if sub2 == sub1 || !sub1.isClosed() {
		t.Error("expected old subscription closed and a new one opened")
	}
	// the new subscription is live
	sub2.ch <- gone(2, "2001:db8::1")
	r.expect(t, del(rec6("2001:db8::1")))
	r.stop(t)
}

func TestWatchRetriesSubscribeAndListErrors(t *testing.T) {
	k := newFakeKernel()
	k.subErrs = []error{errors.New("socket: too many open files"), errors.New("again")}
	k.setLink(2, "eth2", add(2, "192.0.2.10", 0))
	k.listErr = errors.New("dump failed")
	r := start(t, fastWatcher(t, StackDual, k))
	time.Sleep(30 * time.Millisecond) // several failed sessions
	r.expectNone(t)

	k.mu.Lock()
	k.listErr = nil
	k.mu.Unlock()
	r.expect(t, up(rec4("192.0.2.10")))
	r.stop(t)

	k.mu.Lock()
	defer k.mu.Unlock()
	for i, s := range k.subs {
		if !s.closed && i != len(k.subs)-1 {
			t.Errorf("subscription %d leaked", i)
		}
	}
}

func TestWatchInterfaceAppearsLater(t *testing.T) {
	k := newFakeKernel()
	r := start(t, fastWatcher(t, StackDual, k))
	r.expectNone(t) // missing interface: keep waiting, do not exit
	select {
	case err := <-r.done:
		t.Fatalf("Watch returned early: %v", err)
	default:
	}

	k.setLink(5, "eth2", add(5, "192.0.2.10", 0), add(5, "2001:db8::1", 0))
	r.expect(t, up(rec4("192.0.2.10")), up(rec6("2001:db8::1")))
	r.stop(t)
}

// ppp-style: the interface goes away (addresses deleted) and returns with a
// new index; events must keep flowing, matched by name.
func TestWatchInterfaceRecreated(t *testing.T) {
	k := newFakeKernel()
	k.setLink(7, "eth2", add(7, "192.0.2.10", 0))
	r := start(t, fastWatcher(t, StackDual, k))
	r.expect(t, up(rec4("192.0.2.10")))
	sub := <-k.subCh

	// teardown: kernel sends DELADDR after which the link is gone (name unresolvable,
	// the cache still knows index 7)
	k.dropLink(7)
	sub.ch <- gone(7, "192.0.2.10")
	r.expect(t, del(rec4("192.0.2.10")))

	// recreated with a new index
	k.setLink(8, "eth2")
	sub.ch <- add(8, "198.51.100.4", 0)
	r.expect(t, up(rec4("198.51.100.4")))
	r.stop(t)
}

// If DELADDR was lost while the interface vanished, the safety-net resync
// catches up, and polling then notices the interface coming back.
func TestWatchResyncDeletesWhenInterfaceDisappears(t *testing.T) {
	k := newFakeKernel()
	k.setLink(7, "eth2", add(7, "192.0.2.10", 0))
	w := fastWatcher(t, StackDual, k)
	w.timing.resyncInterval = 10 * time.Millisecond
	r := start(t, w)
	r.expect(t, up(rec4("192.0.2.10")))
	<-k.subCh
	k.dropLink(7)
	r.expect(t, del(rec4("192.0.2.10")))
	k.setLink(8, "eth2", add(8, "192.0.2.10", 0))
	r.expect(t, up(rec4("192.0.2.10")))
	r.stop(t)
}

func TestWatchPeriodicResyncCatchesMissedEvent(t *testing.T) {
	k := newFakeKernel()
	k.setLink(2, "eth2", add(2, "192.0.2.10", 0))
	w := fastWatcher(t, StackDual, k)
	w.timing.resyncInterval = 10 * time.Millisecond
	r := start(t, w)
	r.expect(t, up(rec4("192.0.2.10")))
	k.setLink(2, "eth2", add(2, "192.0.2.10", 0), add(2, "192.0.2.20", 0)) // no event delivered
	r.expect(t, up(rec4("192.0.2.20")))
	r.expectNone(t) // diff only, no repeats of 192.0.2.10
	r.stop(t)
}

func TestWatchBlockedConsumerStillStops(t *testing.T) {
	k := newFakeKernel()
	k.setLink(2, "eth2", add(2, "192.0.2.10", 0), add(2, "192.0.2.11", 0))
	w := fastWatcher(t, StackDual, k)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Watch(ctx, make(chan AddrEvent)) }() // nobody reads
	time.Sleep(20 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("got %v, want nil", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Watch blocked on a consumer that is gone")
	}
}

func TestNewIfaceWatcherValidation(t *testing.T) {
	k := newFakeKernel()
	if _, err := newIfaceWatcher(nil, k); err == nil {
		t.Error("nil config accepted")
	}
	if _, err := newIfaceWatcher(&Config{}, k); err == nil || !strings.Contains(err.Error(), "interface") {
		t.Errorf("empty interface: %v", err)
	}
}
