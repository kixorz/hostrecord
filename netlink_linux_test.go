//go:build linux

package main

import (
	"context"
	"errors"
	"net"
	"os"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
	"golang.org/x/sys/unix"

	"hostrecord/models"
)

// newTestNetns creates a fresh network namespace and returns a handle to it
// and a netlink handle inside it. Nothing here touches the host's network. The
// test is skipped when namespaces cannot be created (not root, no CAP_SYS_ADMIN,
// restricted container).
func newTestNetns(t *testing.T) (netns.NsHandle, *netlink.Handle) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("needs root to create a network namespace")
	}

	// netns.New switches the calling OS thread into the new namespace; keep
	// the goroutine on that thread until it is switched back.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	orig, err := netns.Get()
	if err != nil {
		t.Skipf("netns.Get: %v", err)
	}
	defer orig.Close()
	ns, err := netns.New()
	if err != nil {
		t.Skipf("cannot create network namespace: %v", err)
	}
	if err := netns.Set(orig); err != nil {
		ns.Close()
		t.Fatalf("returning to original namespace: %v", err)
	}
	h, err := netlink.NewHandleAt(ns)
	if err != nil {
		ns.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { h.Close(); ns.Close() })
	return ns, h
}

func addDummy(t *testing.T, h *netlink.Handle, name string) netlink.Link {
	t.Helper()
	l := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: name}}
	if err := h.LinkAdd(l); err != nil {
		if errors.Is(err, unix.EPERM) || errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.ENODEV) {
			t.Skipf("cannot create dummy interface (dummy module missing?): %v", err)
		}
		t.Fatalf("LinkAdd %s: %v", name, err)
	}
	if err := h.LinkSetUp(l); err != nil {
		t.Fatalf("LinkSetUp %s: %v", name, err)
	}
	return l
}

// addAddr adds addr (CIDR) with IFA_F_NODAD, so IPv6 addresses are never tentative.
func addAddr(t *testing.T, h *netlink.Handle, l netlink.Link, cidr string) {
	t.Helper()
	a, err := netlink.ParseAddr(cidr)
	if err != nil {
		t.Fatal(err)
	}
	a.Flags |= unix.IFA_F_NODAD
	if err := h.AddrAdd(l, a); err != nil {
		t.Fatalf("AddrAdd %s: %v", cidr, err)
	}
}

func delAddr(t *testing.T, h *netlink.Handle, l netlink.Link, cidr string) {
	t.Helper()
	a, err := netlink.ParseAddr(cidr)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.AddrDel(l, a); err != nil {
		t.Fatalf("AddrDel %s: %v", cidr, err)
	}
}

func startLinuxWatcher(t *testing.T, ns netns.NsHandle, iface string) *running {
	t.Helper()
	w, err := newIfaceWatcher(&Config{Interface: iface, Stack: StackDual}, newNetlinkBackend(&ns))
	if err != nil {
		t.Fatal(err)
	}
	w.timing.pollInterval = 100 * time.Millisecond
	w.logf = t.Logf
	return start(t, w)
}

func TestLinuxWatcherEvents(t *testing.T) {
	ns, h := newTestNetns(t)
	link := addDummy(t, h, "hr0")
	// existing before the watcher starts; the kernel also adds fe80::/64 on up
	addAddr(t, h, link, "192.0.2.10/24")
	addAddr(t, h, link, "2001:db8::1/64")
	other := addDummy(t, h, "hr1")
	addAddr(t, h, other, "198.51.100.1/24")

	r := startLinuxWatcher(t, ns, "hr0")

	// startup dump (AF_UNSPEC): both families, link-local filtered
	r.expect(t, up(rec4("192.0.2.10")), up(rec6("2001:db8::1")))

	// live add / delete, both families
	// /32: a different subnet, so it is not a secondary of .10 (the kernel
	// removes secondaries together with their primary)
	addAddr(t, h, link, "192.0.2.11/32")
	r.expect(t, up(rec4("192.0.2.11")))
	addAddr(t, h, link, "2001:db8::2/64")
	r.expect(t, up(rec6("2001:db8::2")))
	delAddr(t, h, link, "192.0.2.10/24")
	r.expect(t, del(rec4("192.0.2.10")))

	// filtered: link-local, and another interface
	addAddr(t, h, link, "fe80::dead:beef/64")
	addAddr(t, h, other, "198.51.100.2/24")
	r.expectNone(t)

	// removing the interface removes its addresses
	if err := h.LinkDel(link); err != nil {
		t.Fatal(err)
	}
	got := map[AddrEvent]bool{}
	for range 3 {
		select {
		case ev := <-r.events:
			got[ev] = true
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for deletes after link removal, got %v", got)
		}
	}
	for _, want := range []AddrEvent{del(rec4("192.0.2.11")), del(rec6("2001:db8::1")), del(rec6("2001:db8::2"))} {
		if !got[want] {
			t.Errorf("missing %v in %v", want, got)
		}
	}

	r.stop(t)
}

// The interface does not exist when the watcher starts and is created later.
func TestLinuxWatcherInterfaceAppearsLater(t *testing.T) {
	ns, h := newTestNetns(t)
	r := startLinuxWatcher(t, ns, "hr0")
	r.expectNone(t)

	link := addDummy(t, h, "hr0")
	addAddr(t, h, link, "192.0.2.10/24")
	r.expect(t, up(rec4("192.0.2.10")))
	r.stop(t)
}

// Tentative IPv6 addresses are published once DAD completes (or immediately on
// interfaces where the kernel skips DAD); either way exactly one Upsert.
func TestLinuxWatcherDADAddress(t *testing.T) {
	ns, h := newTestNetns(t)
	link := addDummy(t, h, "hr0")
	r := startLinuxWatcher(t, ns, "hr0")

	a, _ := netlink.ParseAddr("2001:db8::7/64") // DAD enabled
	if err := h.AddrAdd(link, a); err != nil {
		t.Fatal(err)
	}
	select {
	case ev := <-r.events:
		if ev != up(rec6("2001:db8::7")) {
			t.Fatalf("got %v", ev)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("DAD address never published")
	}
	r.expectNone(t)
	r.stop(t)
}

// setSysctl writes a net sysctl in the network namespace ns. The kernel
// resolves /proc/sys/net per calling thread, so switch this thread into ns.
func setSysctl(t *testing.T, ns netns.NsHandle, path, value string) {
	t.Helper()
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	orig, err := netns.Get()
	if err != nil {
		t.Skipf("netns.Get: %v", err)
	}
	defer orig.Close()
	if err := netns.Set(ns); err != nil {
		t.Skipf("netns.Set: %v", err)
	}
	defer netns.Set(orig)
	if err := os.WriteFile("/proc/sys/net/"+path, []byte(value), 0o644); err != nil {
		t.Skipf("cannot write sysctl %s (read-only /proc/sys?): %v", path, err)
	}
}

// addManaged adds a /64 address that makes the kernel create RFC 4941 temporary
// addresses for it (IFA_F_MANAGETEMPADDR), the way SLAAC does. Userspace cannot
// set IFA_F_TEMPORARY itself, so this is the only way to get a real one.
func addManaged(t *testing.T, h *netlink.Handle, l netlink.Link, cidr string) {
	t.Helper()
	a, err := netlink.ParseAddr(cidr)
	if err != nil {
		t.Fatal(err)
	}
	a.Flags |= unix.IFA_F_NODAD | unix.IFA_F_MANAGETEMPADDR
	a.ValidLft, a.PreferedLft = 3600, 1800
	if err := h.AddrAdd(l, a); err != nil {
		t.Fatalf("AddrAdd %s: %v", cidr, err)
	}
}

// tempAddrs lists the IPv6 temporary addresses the kernel created on l.
func tempAddrs(t *testing.T, h *netlink.Handle, l netlink.Link) []string {
	t.Helper()
	addrs, err := h.AddrList(l, netlink.FAMILY_V6)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, a := range addrs {
		if a.Flags&unix.IFA_F_TEMPORARY != 0 {
			out = append(out, a.IP.String())
		}
	}
	return out
}

// expectSet reads len(want) events in any order.
func (r *running) expectSet(t *testing.T, want ...AddrEvent) {
	t.Helper()
	left := map[AddrEvent]bool{}
	for _, w := range want {
		left[w] = true
	}
	for range want {
		select {
		case got := <-r.events:
			if !left[got] {
				t.Fatalf("unexpected event %v, still waiting for %v", got, left)
			}
			delete(left, got)
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out, still waiting for %v", left)
		}
	}
}

// Temporary (privacy) IPv6 addresses are skipped by default and published with
// Config.IPv6Temporary, using real kernel-generated temporary addresses. The
// IPv4 "secondary" flag shares the bit and must not be mistaken for them.
func TestLinuxWatcherTemporary(t *testing.T) {
	for _, publish := range []bool{false, true} {
		ns, h := newTestNetns(t)
		link := addDummy(t, h, "hr0")
		setSysctl(t, ns, "ipv6/conf/hr0/use_tempaddr", "2")
		setSysctl(t, ns, "ipv6/conf/hr0/accept_dad", "0")
		addAddr(t, h, link, "192.0.2.10/24")
		addManaged(t, h, link, "2001:db8::1/64")
		temps := tempAddrs(t, h, link)
		if len(temps) == 0 {
			t.Skip("kernel did not create a temporary address")
		}

		w, err := newIfaceWatcher(&Config{Interface: "hr0", Stack: StackDual, IPv6Temporary: publish}, newNetlinkBackend(&ns))
		if err != nil {
			t.Fatal(err)
		}
		w.logf = t.Logf
		r := start(t, w)

		// startup dump
		want := []AddrEvent{up(rec4("192.0.2.10")), up(rec6("2001:db8::1"))}
		if publish {
			for _, ip := range temps {
				want = append(want, up(rec6(ip)))
			}
		}
		r.expectSet(t, want...)
		r.expectNone(t)

		// live: another managed address makes the kernel add another temporary one
		addManaged(t, h, link, "2001:db8:1::1/64")
		want = []AddrEvent{up(rec6("2001:db8:1::1"))}
		if publish {
			for _, ip := range tempAddrs(t, h, link) {
				if !slices.Contains(temps, ip) {
					want = append(want, up(rec6(ip)))
				}
			}
			if len(want) < 2 {
				t.Fatal("kernel did not create a second temporary address")
			}
		}
		r.expectSet(t, want...)
		r.expectNone(t)

		// IPv4 secondary shares the flag bit and is published either way
		addAddr(t, h, link, "192.0.2.20/24")
		r.expect(t, up(rec4("192.0.2.20")))
		r.expectNone(t)
		r.stop(t)
	}
}

// A burst of changes while the consumer is slow must converge. (This does not
// reliably overflow the kernel socket buffer; the ENOBUFS/resync path is
// covered with a fake kernel in netlink_test.go.)
func TestLinuxWatcherBurstConverges(t *testing.T) {
	ns, h := newTestNetns(t)
	link := addDummy(t, h, "hr0")
	addAddr(t, h, link, "192.0.2.10/24")

	w, err := newIfaceWatcher(&Config{Interface: "hr0", Stack: StackDual}, newNetlinkBackend(&ns))
	if err != nil {
		t.Fatal(err)
	}
	w.logf = t.Logf
	w.timing.backoffMin = 10 * time.Millisecond
	r := start(t, w)
	r.expect(t, up(rec4("192.0.2.10")))

	// A burst of 200 address adds: every address must end up announced,
	// whichever path (live or resync) delivered it.
	want := map[models.Record]bool{}
	for i := 1; i <= 200; i++ {
		ip := net.IPv4(198, 51, 100, byte(i)).String()
		addAddr(t, h, link, ip+"/32")
		want[rec4(ip)] = true
	}
	deadline := time.After(10 * time.Second)
	for len(want) > 0 {
		select {
		case ev := <-r.events:
			if ev.Action == models.Upsert {
				delete(want, ev.Record)
			}
		case <-deadline:
			t.Fatalf("%d addresses never announced", len(want))
		}
	}
	r.stop(t)
}

func TestNewWatcherLinux(t *testing.T) {
	if _, err := NewWatcher(&Config{}); err == nil {
		t.Error("empty interface accepted")
	}
	w, err := NewWatcher(&Config{Interface: "lo"})
	if err != nil || w == nil {
		t.Fatalf("NewWatcher: %v", err)
	}
	// Shutdown works against the real kernel in the host namespace (read-only use).
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Watch(ctx, make(chan AddrEvent, 16)) }()
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Watch: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Watch did not stop")
	}
}
