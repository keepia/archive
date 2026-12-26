package imapsync

import (
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"syscall"

	"github.com/pklnx/archivum/internal/config"
)

// Every logged-in user chooses which IMAP server the archive connects to,
// so Dial refuses internal addresses (the own network, the archive's host,
// cloud metadata) unless Config.AllowedNetworks has them. It checks the
// address it is about to connect to, after the name lookup and before the
// first packet, so neither a name nor a spelling gets around it.

// internal4 are the IPv4 networks Dial does not connect to by itself.
var internal4 = prefixes(
	"0.0.0.0/8",      // unspecified: reaches this host
	"10.0.0.0/8",     // private
	"100.64.0.0/10",  // shared address space, used by Tailscale
	"127.0.0.0/8",    // loopback
	"169.254.0.0/16", // link-local, cloud metadata
	"172.16.0.0/12",  // private
	"192.0.0.0/24",   // protocol assignments; one cloud's metadata service
	"192.168.0.0/16", // private
	"198.18.0.0/15",  // benchmarking
	"224.0.0.0/3",    // multicast, reserved, broadcast
)

var (
	tailscale = netip.MustParsePrefix("100.64.0.0/10")
	// public6 is the only public IPv6 space: everything outside is
	// loopback, unique local, link-local, multicast or a special form.
	public6 = netip.MustParsePrefix("2000::/3")
	// nat64 and sixToFour hold an IPv4 address, which is the one reached.
	nat64     = netip.MustParsePrefix("64:ff9b::/96")
	sixToFour = netip.MustParsePrefix("2002::/16")
)

func prefixes(list ...string) []netip.Prefix {
	out := make([]netip.Prefix, len(list))
	for i, s := range list {
		out[i] = netip.MustParsePrefix(s)
	}
	return out
}

func containsAddr(list []netip.Prefix, a netip.Addr) bool {
	return slices.ContainsFunc(list, func(p netip.Prefix) bool { return p.Contains(a) })
}

// plainAddr is a without an IPv4-in-IPv6 form and without its zone, with
// which no Prefix contains it.
func plainAddr(a netip.Addr) netip.Addr { return a.Unmap().WithZone("") }

// addressAllowed reports whether Dial may connect to a: a public address,
// or one in list.
func addressAllowed(a netip.Addr, list []netip.Prefix) bool {
	a = plainAddr(a)
	if containsAddr(list, a) {
		return true
	}
	b := a.As16()
	switch {
	case a.Is4():
		return !containsAddr(internal4, a)
	case nat64.Contains(a):
		return addressAllowed(netip.AddrFrom4([4]byte(b[12:16])), list)
	case sixToFour.Contains(a):
		return addressAllowed(netip.AddrFrom4([4]byte(b[2:6])), list)
	}
	return public6.Contains(a)
}

// BlockedText is the sentence for a blocked server without its address.
const BlockedText = "the IMAP server has an internal address; to allow it, add it to " + config.EnvIMAPAllowedNetworks

// AddressError reports that the server's name or address leads to internal
// addresses that Config.AllowedNetworks does not have. Nothing was sent to
// them.
type AddressError struct {
	// Addrs are the refused addresses, at most maxRefused; none if the
	// address could not be read.
	Addrs []netip.Addr
}

// Error is the archive's own sentence: nothing of the server's or the
// network's text is in it, only the addresses in their canonical form.
func (e *AddressError) Error() string {
	if len(e.Addrs) == 0 {
		return BlockedText
	}
	list := make([]string, len(e.Addrs))
	for i, a := range e.Addrs {
		list[i] = a.String()
		if tailscale.Contains(a) {
			list[i] += ", a range Tailscale uses"
		}
	}
	if len(list) == 1 {
		return fmt.Sprintf("the IMAP server has an internal address (%s); to allow it, add it to %s",
			list[0], config.EnvIMAPAllowedNetworks)
	}
	return fmt.Sprintf("the IMAP server has internal addresses (%s); to allow them, add them to %s",
		strings.Join(list, "; "), config.EnvIMAPAllowedNetworks)
}

// maxRefused caps the addresses an AddressError names: a hostile name can
// have hundreds.
const maxRefused = 4

// addressGuard refuses the internal addresses of one dial and remembers
// them.
type addressGuard struct {
	allowed []netip.Prefix

	mu      sync.Mutex
	refused bool
	addrs   []netip.Addr
}

// control is a net.Dialer's Control: it runs for each address the dialer
// tries, before it connects, from up to two goroutines at a time. A refused
// address does not end the dial; the dialer goes on to the next one.
func (g *addressGuard) control(_, address string, _ syscall.RawConn) error {
	// An address that cannot be read is refused.
	ap, err := netip.ParseAddrPort(address)
	if err == nil && addressAllowed(ap.Addr(), g.allowed) {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.refused = true
	if err != nil {
		return &AddressError{}
	}
	a := plainAddr(ap.Addr())
	if len(g.addrs) < maxRefused && !slices.Contains(g.addrs, a) {
		g.addrs = append(g.addrs, a)
	}
	return &AddressError{Addrs: []netip.Addr{a}}
}

// blocked returns the error for the refused addresses, nil if none was.
func (g *addressGuard) blocked() *AddressError {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.refused {
		return nil
	}
	return &AddressError{Addrs: slices.Clone(g.addrs)}
}

// dialCategory is the category of a failed dial. callerEnded: the caller's
// context ended. refused: an address was refused. deadlineOver: the dial
// deadline ended.
//
// A refused address comes before the deadline and before any other
// address's failure: a server with an internal address and a second one
// that does not answer must still name the setting.
func dialCategory(callerEnded, refused, deadlineOver bool) Category {
	switch {
	case callerEnded:
		return CategoryTimeout
	case refused:
		return CategoryBlocked
	case deadlineOver:
		return CategoryTimeout
	}
	return CategoryConnect
}
