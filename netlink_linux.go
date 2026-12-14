//go:build linux

package main

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
)

// NewWatcher returns the rtnetlink based Watcher for cfg.Interface.
//
// It uses github.com/vishvananda/netlink rather than raw x/sys/unix: the
// library already provides the subscription loop, message parsing (including
// the IFA_LOCAL/IFA_ADDRESS peer address handling for point-to-point links
// such as ppp) and per-interface dumps with EINTR/"dump interrupted"
// reporting.
// What the library does not do (restart, resync, known-set tracking) lives in
// platform-neutral netlink.go.
//
// ListExisting is deliberately not used for the initial dump: it streams the
// addresses of every interface into the live channel, with no marker for the
// end of the dump, which makes it impossible to tell which known addresses are
// gone after a resubscribe. The watcher subscribes first and then lists the
// one interface with AddrList (AF_UNSPEC, all families).
func NewWatcher(cfg *Config) (Watcher, error) {
	return newIfaceWatcher(cfg, newNetlinkBackend(nil))
}

// netlinkBackend implements addrBackend with rtnetlink. All calls go to the
// network namespace in ns, or the current one if ns is nil, which is what
// makes the Linux integration test possible without touching the host.
type netlinkBackend struct {
	ns *netns.NsHandle
}

func newNetlinkBackend(ns *netns.NsHandle) *netlinkBackend {
	return &netlinkBackend{ns: ns}
}

// handle returns a netlink handle for the backend's namespace. The caller
// must Close it.
func (b *netlinkBackend) handle() (*netlink.Handle, error) {
	if b.ns == nil {
		return netlink.NewHandle()
	}
	return netlink.NewHandleAt(*b.ns)
}

func (b *netlinkBackend) Subscribe(ctx context.Context) (addrSubscription, error) {
	s := &netlinkSub{
		libCh: make(chan netlink.AddrUpdate, 64),
		out:   make(chan addrUpdate, 64),
		done:  make(chan struct{}),
	}
	opts := netlink.AddrSubscribeOptions{
		Namespace: b.ns,
		// Receive errors (including ENOBUFS) are reported here, after which
		// the library closes libCh. Other errors (bad message) are not fatal.
		ErrorCallback: s.setErr,
	}
	if err := netlink.AddrSubscribeWithOptions(s.libCh, s.done, opts); err != nil {
		return nil, err
	}
	go s.pump()
	// Close the socket when the caller's context ends, even if nobody calls Close.
	go func() {
		select {
		case <-ctx.Done():
			s.Close()
		case <-s.done:
		}
	}()
	return s, nil
}

func (b *netlinkBackend) Addrs(name string) ([]addrUpdate, error) {
	h, err := b.handle()
	if err != nil {
		return nil, err
	}
	defer h.Close()

	link, err := h.LinkByName(name)
	if err != nil {
		var nf netlink.LinkNotFoundError
		if errors.As(err, &nf) {
			return nil, fmt.Errorf("%s: %w", name, errNoInterface)
		}
		return nil, err
	}

	// A dump can be interrupted by a concurrent change; retry for a
	// consistent view instead of publishing a possibly partial one.
	var addrs []netlink.Addr
	for attempt := 0; ; attempt++ {
		addrs, err = h.AddrList(link, netlink.FAMILY_ALL)
		if !errors.Is(err, netlink.ErrDumpInterrupted) {
			break
		}
		if attempt >= 5 {
			return nil, err
		}
	}
	if err != nil {
		// The interface may have vanished between LinkByName and AddrList.
		return nil, err
	}
	out := make([]addrUpdate, 0, len(addrs))
	for _, a := range addrs {
		if a.IPNet == nil {
			continue
		}
		out = append(out, addrUpdate{Index: a.LinkIndex, IP: a.IPNet.IP, Flags: uint32(a.Flags), Added: true})
	}
	return out, nil
}

func (b *netlinkBackend) InterfaceName(index int) (string, error) {
	h, err := b.handle()
	if err != nil {
		return "", err
	}
	defer h.Close()
	link, err := h.LinkByIndex(index)
	if err != nil {
		return "", err
	}
	return link.Attrs().Name, nil
}

// netlinkSub adapts the library's subscription to addrSubscription.
type netlinkSub struct {
	libCh chan netlink.AddrUpdate
	out   chan addrUpdate
	done  chan struct{}

	closeOnce sync.Once

	mu  sync.Mutex
	err error
}

func (s *netlinkSub) setErr(err error) {
	s.mu.Lock()
	s.err = err
	s.mu.Unlock()
}

// pump converts library updates. It keeps draining libCh after Close so the
// library goroutine never blocks on a send and always exits.
func (s *netlinkSub) pump() {
	defer close(s.out)
	for u := range s.libCh {
		select {
		case <-s.done:
			// closing: drop
		case s.out <- addrUpdate{
			Index: u.LinkIndex,
			IP:    u.LinkAddress.IP,
			Flags: uint32(u.Flags),
			Added: u.NewAddr,
		}:
		}
	}
}

func (s *netlinkSub) Updates() <-chan addrUpdate { return s.out }

func (s *netlinkSub) Err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

func (s *netlinkSub) Close() { s.closeOnce.Do(func() { close(s.done) }) }
