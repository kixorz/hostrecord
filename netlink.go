package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"sort"
	"time"

	"hostrecord/models"
)

// AddrEvent is one address change on the watched interface.
type AddrEvent struct {
	Action models.Action // Upsert: address added/present, Delete: address removed
	Record models.Record // family and IP
}

// Watcher reports address changes of the configured interface.
type Watcher interface {
	// Watch sends the interface's current addresses first (as Upsert events),
	// then live changes, until ctx is done or an unrecoverable error occurs.
	// It must not close events.
	Watch(ctx context.Context, events chan<- AddrEvent) error
}

// The rest of this file is platform neutral: address filtering, the known-set
// bookkeeping that makes resyncs converge, and the watch loop. Only the kernel
// access sits behind addrBackend (netlink_linux.go), so everything here is
// unit tested without rtnetlink.

// IPv6 address flags (linux/if_addr.h) relevant to publishing.
const (
	ifaFTemporary = 0x01 // RFC 4941 privacy address (IPv4: "secondary", not the same thing)
	ifaFDadFailed = 0x08
	ifaFTentative = 0x40
)

// classifyAddr decides whether ip is worth publishing under stack and returns
// its Record. Rejected: nil/malformed, unspecified, loopback, multicast, IPv4
// limited broadcast, IPv6 link-local, and any family the stack does not select.
//
// IPv4-mapped IPv6 values (::ffff:a.b.c.d, as net.ParseIP returns for dotted
// quads) are IPv4: they are published as an A record with the dotted form.
func classifyAddr(ip net.IP, stack Stack) (models.Record, bool) {
	if ip.IsUnspecified() || ip.IsLoopback() || ip.IsMulticast() {
		return models.Record{}, false
	}
	if ip4 := ip.To4(); ip4 != nil {
		if stack != StackDual && stack != StackIPv4 {
			return models.Record{}, false
		}
		if ip4.Equal(net.IPv4bcast) {
			return models.Record{}, false
		}
		return models.Record{Type: models.TypeA, IP: ip4.String()}, true
	}
	if len(ip) != net.IPv6len {
		return models.Record{}, false
	}
	if stack != StackDual && stack != StackIPv6 {
		return models.Record{}, false
	}
	if ip.IsLinkLocalUnicast() { // fe80::/10
		return models.Record{}, false
	}
	return models.Record{Type: models.TypeAAAA, IP: ip.String()}, true
}

// addrUpdate is the watcher's own view of one rtnetlink address message, so
// the library's type does not leak into platform-neutral code.
type addrUpdate struct {
	Index int    // link index
	IP    net.IP // IPv4: IFA_LOCAL, IPv6: IFA_ADDRESS
	Flags uint32 // IFA_F_* flags
	Added bool   // RTM_NEWADDR (or listed), false for RTM_DELADDR
}

// usable reports the Record for u if it should be published right now.
//
// Tentative IPv6 addresses (duplicate address detection still running) and
// DAD-failed ones are not usable yet: the kernel sends another NEWADDR when
// DAD completes, which then publishes them. Deprecated addresses (expired
// preferred lifetime, but still valid) are kept: they are still reachable and
// removing them would make the name flap during normal SLAAC renewals.
//
// IPv6 temporary (privacy, RFC 4941) addresses are for outgoing connections
// and are replaced every few hours or days, so they make a poor DNS target.
// They are published only if temporary is true (HOSTRECORD_IPV6_TEMPORARY).
// The temporary flag shares its bit with IPv4 "secondary", which is a normal
// address and is never skipped, so the flag is only looked at for IPv6.
func (u addrUpdate) usable(stack Stack, temporary bool) (models.Record, bool) {
	rec, ok := classifyAddr(u.IP, stack)
	if !ok || u.Flags&(ifaFTentative|ifaFDadFailed) != 0 {
		return models.Record{}, false
	}
	if rec.Type == models.TypeAAAA && !temporary && u.Flags&ifaFTemporary != 0 {
		return models.Record{}, false
	}
	return rec, true
}

// addrTracker remembers which records the watcher has told the consumer are
// present, so that it can emit exactly the events needed to converge after a
// resubscribe and so that duplicate kernel notifications are not forwarded.
type addrTracker struct {
	stack     Stack
	temporary bool // publish IPv6 temporary (privacy) addresses
	known     map[models.Record]struct{}
}

func newAddrTracker(stack Stack) *addrTracker {
	return &addrTracker{stack: stack, known: make(map[models.Record]struct{})}
}

// update turns one live kernel message into zero or one events.
func (t *addrTracker) update(u addrUpdate) []AddrEvent {
	rec, ok := classifyAddr(u.IP, t.stack)
	if !ok {
		return nil
	}
	_, known := t.known[rec]
	if _, usable := u.usable(t.stack, t.temporary); u.Added && usable {
		if known {
			return nil // lifetime refresh or duplicate
		}
		t.known[rec] = struct{}{}
		return []AddrEvent{{Action: models.Upsert, Record: rec}}
	}
	// Removed, or (re-)reported tentative/failed: no longer publishable.
	if !known {
		return nil
	}
	delete(t.known, rec)
	return []AddrEvent{{Action: models.Delete, Record: rec}}
}

// sync replaces the known set with current (a complete listing of the
// interface). It emits Upserts for current addresses (all of them if emitAll,
// else only new ones) followed by Deletes for known addresses that are gone.
// Output is sorted, so it is deterministic.
func (t *addrTracker) sync(current []addrUpdate, emitAll bool) []AddrEvent {
	cur := make(map[models.Record]struct{}, len(current))
	for _, u := range current {
		if rec, ok := u.usable(t.stack, t.temporary); ok && u.Added {
			cur[rec] = struct{}{}
		}
	}
	var events []AddrEvent
	for _, rec := range sortedRecords(cur) {
		if _, known := t.known[rec]; emitAll || !known {
			events = append(events, AddrEvent{Action: models.Upsert, Record: rec})
		}
	}
	for _, rec := range sortedRecords(t.known) {
		if _, still := cur[rec]; !still {
			events = append(events, AddrEvent{Action: models.Delete, Record: rec})
		}
	}
	t.known = cur
	return events
}

func sortedRecords(m map[models.Record]struct{}) []models.Record {
	recs := make([]models.Record, 0, len(m))
	for r := range m {
		recs = append(recs, r)
	}
	sort.Slice(recs, func(i, j int) bool {
		if recs[i].Type != recs[j].Type {
			return recs[i].Type < recs[j].Type
		}
		return recs[i].IP < recs[j].IP
	})
	return recs
}

// errNoInterface is returned by addrBackend.Addrs when the interface does not
// exist (yet).
var errNoInterface = errors.New("no such interface")

// addrBackend is the kernel access the watcher needs.
type addrBackend interface {
	// Subscribe starts delivering live address changes of all interfaces.
	Subscribe(ctx context.Context) (addrSubscription, error)
	// Addrs lists all addresses (every family) of the named interface. It
	// returns an error wrapping errNoInterface if the interface is absent.
	Addrs(name string) ([]addrUpdate, error)
	// InterfaceName resolves a link index to its current name.
	InterfaceName(index int) (string, error)
}

// addrSubscription is a live stream of address changes.
type addrSubscription interface {
	// Updates delivers changes. It is closed when the subscription ended for
	// any reason (kernel buffer overflow, socket error, Close).
	Updates() <-chan addrUpdate
	// Err is the last error seen by the subscription; meaningful once Updates is closed.
	Err() error
	// Close releases the socket. It does not block and may be called repeatedly.
	Close()
}

// Tunable timings, overridden in tests.
type watchTimings struct {
	backoffMin     time.Duration // first delay before resubscribing
	backoffMax     time.Duration
	pollInterval   time.Duration // check for the interface this often while it is missing
	resyncInterval time.Duration // safety-net diff against the kernel while healthy
}

var defaultWatchTimings = watchTimings{
	backoffMin:     time.Second,
	backoffMax:     time.Minute,
	pollInterval:   5 * time.Second,
	resyncInterval: 5 * time.Minute,
}

// ifaceWatcher implements Watcher on top of an addrBackend.
type ifaceWatcher struct {
	iface   string
	backend addrBackend
	tracker *addrTracker
	timing  watchTimings
	logf    func(format string, args ...any)

	// per-session state
	names   map[int]string // link index -> name cache
	present bool           // interface existed at the last listing

	missingLogged bool // "not found" was logged for the current absence
}

func newIfaceWatcher(cfg *Config, backend addrBackend) (*ifaceWatcher, error) {
	if cfg == nil {
		return nil, errors.New("netlink: nil config")
	}
	if cfg.Interface == "" {
		return nil, errors.New("netlink: no interface configured")
	}
	tracker := newAddrTracker(cfg.Stack)
	tracker.temporary = cfg.IPv6Temporary
	return &ifaceWatcher{
		iface:   cfg.Interface,
		backend: backend,
		tracker: tracker,
		timing:  defaultWatchTimings,
		logf:    func(format string, args ...any) { log.Printf("netlink: "+format, args...) },
	}, nil
}

// Watch implements Watcher. It keeps (re)subscribing with capped exponential
// backoff and only returns when ctx is done.
func (w *ifaceWatcher) Watch(ctx context.Context, events chan<- AddrEvent) error {
	backoff := w.timing.backoffMin
	for {
		started := time.Now()
		err := w.session(ctx, events)
		if ctx.Err() != nil {
			return nil
		}
		if time.Since(started) > 2*w.timing.backoffMax {
			backoff = w.timing.backoffMin // it ran fine for a while
		}
		w.logf("%v; resubscribing in %s", err, backoff)
		if !sleepCtx(ctx, backoff) {
			return nil
		}
		if backoff *= 2; backoff > w.timing.backoffMax {
			backoff = w.timing.backoffMax
		}
	}
}

// session runs one subscription until it fails or ctx ends. It always returns
// a non-nil error describing why it ended.
func (w *ifaceWatcher) session(ctx context.Context, events chan<- AddrEvent) error {
	w.names = make(map[int]string)
	sub, err := w.backend.Subscribe(ctx)
	if err != nil {
		return fmt.Errorf("subscribe: %w", err)
	}
	defer sub.Close()

	// List only after subscribing: changes between the two are then seen in
	// both places and the tracker de-duplicates them, instead of being lost.
	// emitAll: after any (re)subscribe the consumer gets the full picture.
	if err := w.resync(ctx, events, true); err != nil {
		return err
	}
	lastSync := time.Now()

	ticker := time.NewTicker(w.timing.pollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case u, ok := <-sub.Updates():
			if !ok {
				if err := sub.Err(); err != nil {
					return fmt.Errorf("address subscription closed: %w", err)
				}
				return errors.New("address subscription closed")
			}
			name, err := w.name(u.Index)
			if err != nil || name != w.iface {
				continue // unknown (already gone) or other interface
			}
			for _, ev := range w.tracker.update(u) {
				if !w.send(ctx, events, ev) {
					return ctx.Err()
				}
			}
		case <-ticker.C:
			if w.present && time.Since(lastSync) < w.timing.resyncInterval {
				continue
			}
			if err := w.resync(ctx, events, false); err != nil {
				return err
			}
			lastSync = time.Now()
		}
	}
}

// resync lists the interface and emits the events that make the consumer
// match the kernel: Upserts (all if emitAll, else new ones) and Deletes for
// addresses known before but gone now. A missing interface is not an error:
// it counts as having no addresses, and polling continues.
func (w *ifaceWatcher) resync(ctx context.Context, events chan<- AddrEvent, emitAll bool) error {
	addrs, err := w.backend.Addrs(w.iface)
	switch {
	case errors.Is(err, errNoInterface):
		if !w.missingLogged {
			w.logf("interface %s not found, waiting for it", w.iface)
			w.missingLogged = true
		}
		w.present = false
		w.names = make(map[int]string)
		addrs = nil
	case err != nil:
		return fmt.Errorf("list addresses of %s: %w", w.iface, err)
	default:
		if w.missingLogged {
			w.logf("interface %s found", w.iface)
			w.missingLogged = false
		}
		w.present = true
		w.names = make(map[int]string, 1) // forget stale indexes (recreated interface)
		for _, a := range addrs {
			w.names[a.Index] = w.iface
		}
	}
	for _, ev := range w.tracker.sync(addrs, emitAll) {
		if !w.send(ctx, events, ev) {
			return ctx.Err()
		}
	}
	return nil
}

// name resolves a link index to a name, with a cache so that unrelated
// interfaces do not cost a syscall per event. Failures (interface already
// removed) are not cached.
func (w *ifaceWatcher) name(index int) (string, error) {
	if n, ok := w.names[index]; ok {
		return n, nil
	}
	n, err := w.backend.InterfaceName(index)
	if err != nil {
		return "", err
	}
	w.names[index] = n
	return n, nil
}

func (w *ifaceWatcher) send(ctx context.Context, events chan<- AddrEvent, ev AddrEvent) bool {
	select {
	case events <- ev:
		return true
	case <-ctx.Done():
		return false
	}
}

// sleepCtx sleeps for d and reports false if ctx ended first.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}
