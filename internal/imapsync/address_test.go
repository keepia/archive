package imapsync_test

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/pklnx/archivum/internal/imapsync"
	"github.com/pklnx/archivum/internal/imaptest"
)

func addrs(list ...string) []netip.Addr {
	out := make([]netip.Addr, len(list))
	for i, s := range list {
		out[i] = netip.MustParseAddr(s)
	}
	return out
}

// Every blocked range with the addresses at both of its ends and beside
// them, and the IPv6 forms of IPv4 addresses.
// Counter-proofs: drop Unmap or WithZone in plainAddr, or a range.
func TestAddressAllowed(t *testing.T) {
	for _, c := range []struct {
		public  bool
		address []string
	}{
		{false, []string{"0.0.0.0", "0.255.255.255"}},
		{true, []string{"1.0.0.0"}},
		{true, []string{"9.255.255.255"}},
		{false, []string{"10.0.0.0", "10.255.255.255"}},
		{true, []string{"11.0.0.0"}},
		{true, []string{"100.63.255.255"}},
		{false, []string{"100.64.0.0", "100.127.255.255"}},
		{true, []string{"100.128.0.0"}},
		{true, []string{"126.255.255.255"}},
		{false, []string{"127.0.0.0", "127.255.255.255"}},
		{true, []string{"128.0.0.0"}},
		{true, []string{"169.253.255.255"}},
		{false, []string{"169.254.0.0", "169.254.169.254", "169.254.255.255"}},
		{true, []string{"169.255.0.0"}},
		{true, []string{"172.15.255.255"}},
		{false, []string{"172.16.0.0", "172.31.255.255"}},
		{true, []string{"172.32.0.0"}},
		{true, []string{"191.255.255.255"}},
		{false, []string{"192.0.0.0", "192.0.0.192", "192.0.0.255"}},
		{true, []string{"192.0.1.0", "192.0.2.10"}},
		{true, []string{"192.167.255.255"}},
		{false, []string{"192.168.0.0", "192.168.255.255"}},
		{true, []string{"192.169.0.0"}},
		{true, []string{"198.17.255.255"}},
		{false, []string{"198.18.0.0", "198.19.255.255"}},
		{true, []string{"198.20.0.0"}},
		{true, []string{"223.255.255.255"}},
		{false, []string{"224.0.0.0", "239.255.255.255", "240.0.0.0", "255.255.255.255"}},
		// IPv6: public only in 2000::/3.
		{false, []string{"::", "::1", "1fff:ffff:ffff:ffff:ffff:ffff:ffff:ffff"}},
		{true, []string{"2000::", "2a00::1", "3fff:ffff:ffff:ffff:ffff:ffff:ffff:ffff"}},
		{false, []string{"4000::", "100::1", "fc00::1", "fd7a:115c:a1e0::1", "fe80::1", "fe80::1%eth0", "fec0::1", "ff02::1"}},
		// IPv4 inside IPv6.
		{false, []string{"::ffff:10.0.0.1", "::ffff:127.0.0.1", "::127.0.0.1", "::ffff:0:127.0.0.1", "64:ff9b:1::8.8.8.8"}},
		{true, []string{"::ffff:8.8.8.8"}},
		{false, []string{"64:ff9b::10.0.0.1", "64:ff9b::127.0.0.1", "2002:a00:1::1", "2002:c0a8:101::1"}},
		{true, []string{"64:ff9b::8.8.8.8", "2002:808:808::1"}},
	} {
		for _, s := range c.address {
			if got := imapsync.AddressAllowed(netip.MustParseAddr(s), nil); got != c.public {
				t.Errorf("%s allowed = %v, want %v", s, got, c.public)
			}
		}
	}
}

// The list allows what it names in every form, and not its neighbour.
func TestAddressAllowedByList(t *testing.T) {
	list := []netip.Prefix{
		netip.MustParsePrefix("10.0.0.1/32"), netip.MustParsePrefix("fd00:1234::/64"),
		netip.MustParsePrefix("fe80::/10"), netip.MustParsePrefix("64:ff9b::192.168.1.0/120"),
	}
	for s, want := range map[string]bool{
		"10.0.0.1": true, "::ffff:10.0.0.1": true, "64:ff9b::10.0.0.1": true, "2002:a00:1::1": true,
		"10.0.0.2": false, "::ffff:10.0.0.2": false, "64:ff9b::10.0.0.2": false, "2002:a00:2::1": false,
		"fd00:1234::7": true, "fd00:1235::7": false, "fe80::1%eth0": true,
		"64:ff9b::192.168.1.9": true, "192.168.1.9": false, "8.8.8.8": true,
	} {
		if got := imapsync.AddressAllowed(netip.MustParseAddr(s), list); got != want {
			t.Errorf("%s allowed = %v, want %v", s, got, want)
		}
	}
}

func TestAddressErrorText(t *testing.T) {
	for _, c := range []struct {
		addrs []netip.Addr
		want  string
	}{
		{nil, "the IMAP server has an internal address; to allow it, add it to ARCHIVUM_IMAP_ALLOWED_NETWORKS"},
		{addrs("192.168.1.20"), "the IMAP server has an internal address (192.168.1.20); to allow it, add it to ARCHIVUM_IMAP_ALLOWED_NETWORKS"},
		{addrs("100.101.102.103"), "the IMAP server has an internal address (100.101.102.103, a range Tailscale uses); to allow it, add it to ARCHIVUM_IMAP_ALLOWED_NETWORKS"},
		{addrs("192.168.1.20", "100.101.102.103"), "the IMAP server has internal addresses (192.168.1.20; 100.101.102.103, a range Tailscale uses); to allow them, add them to ARCHIVUM_IMAP_ALLOWED_NETWORKS"},
	} {
		if got := (&imapsync.AddressError{Addrs: c.addrs}).Error(); got != c.want {
			t.Errorf("text %q, want %q", got, c.want)
		}
	}
}

// The order of the reasons of a failed dial. A refused address comes
// before the dial deadline: a second address that drops packets must not
// hide the setting.
func TestDialCategory(t *testing.T) {
	for _, c := range []struct {
		callerEnded, refused, deadlineOver bool
		want                               imapsync.Category
	}{
		{false, false, false, imapsync.CategoryConnect},
		{false, false, true, imapsync.CategoryTimeout},
		{false, true, false, imapsync.CategoryBlocked},
		{false, true, true, imapsync.CategoryBlocked},
		{true, false, false, imapsync.CategoryTimeout},
		{true, false, true, imapsync.CategoryTimeout},
		{true, true, false, imapsync.CategoryTimeout},
		{true, true, true, imapsync.CategoryTimeout},
	} {
		if got := imapsync.DialCategory(c.callerEnded, c.refused, c.deadlineOver); got != c.want {
			t.Errorf("caller ended %v, refused %v, deadline over %v: %s, want %s", c.callerEnded, c.refused, c.deadlineOver, got, c.want)
		}
	}
}

// wantBlocked checks that err is a refused dial and returns its addresses.
func wantBlocked(t *testing.T, err error) []netip.Addr {
	t.Helper()
	wantCategory(t, err, imapsync.CategoryBlocked, false)
	var ae *imapsync.AddressError
	if !errors.As(err, &ae) || !strings.HasSuffix(err.Error(), ": "+ae.Error()) || strings.Contains(err.Error(), "dial tcp") {
		t.Fatalf("err = %v, want the AddressError's own text", err)
	}
	return ae.Addrs
}

// Without AllowedNetworks no spelling of an internal address is connected
// to: the listener's first connection is the test's own.
func TestDialRefusesInternal(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	port := ln.Addr().(*net.TCPAddr).Port
	for host, want := range map[string]string{
		"127.0.0.1": "127.0.0.1", "localhost": "127.0.0.1", "::ffff:127.0.0.1": "127.0.0.1", "0.0.0.0": "0.0.0.0", "::1": "::1",
	} {
		_, err := imapsync.Dial(t.Context(), imapsync.Config{
			Host: host, Port: port, TLSMode: imapsync.TLSModeNone, Username: "u", Password: "pw",
		})
		if got := wantBlocked(t, err); !slices.Contains(got, netip.MustParseAddr(want)) {
			t.Errorf("%s: refused %v, want %s", host, got, want)
		}
	}
	// An empty host has no address to read; it is refused all the same.
	_, err = imapsync.Dial(t.Context(), imapsync.Config{Port: port, TLSMode: imapsync.TLSModeNone})
	if got := wantBlocked(t, err); len(got) != 0 {
		t.Errorf("empty host: refused %v", got)
	}

	own, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = own.Close() }()
	first, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = first.Close() }()
	if first.RemoteAddr().String() != own.LocalAddr().String() {
		t.Errorf("the first connection came from %s, not from the test (%s)", first.RemoteAddr(), own.LocalAddr())
	}
}

// memoryDNS is a resolver whose every name has the IPv4 addresses, in
// this order. It uses no network.
func memoryDNS(list []netip.Addr) *net.Resolver {
	return &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {
		client, server := net.Pipe()
		go answerDNS(server, list)
		return client, nil
	}}
}

// answerDNS answers the queries on c, framed as over TCP, until it closes.
func answerDNS(c net.Conn, list []netip.Addr) {
	defer func() { _ = c.Close() }()
	for {
		var size [2]byte
		if _, err := io.ReadFull(c, size[:]); err != nil {
			return
		}
		b := make([]byte, binary.BigEndian.Uint16(size[:]))
		if _, err := io.ReadFull(c, b); err != nil {
			return
		}
		var q dnsmessage.Message
		if q.Unpack(b) != nil || len(q.Questions) != 1 {
			return
		}
		r := dnsmessage.Message{
			Header:    dnsmessage.Header{ID: q.ID, Response: true, RecursionAvailable: true},
			Questions: q.Questions,
		}
		if q.Questions[0].Type == dnsmessage.TypeA {
			for _, a := range list {
				r.Answers = append(r.Answers, dnsmessage.Resource{
					Header: dnsmessage.ResourceHeader{Name: q.Questions[0].Name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET},
					Body:   &dnsmessage.AResource{A: a.As4()},
				})
			}
		}
		out, err := r.Pack()
		if err != nil || len(out) > 65535 {
			return
		}
		if _, err := c.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(out))), out...)); err != nil { //nolint:gosec // checked above
			return
		}
	}
}

// A name with several addresses: a refused one does not end the dial, and
// a failed dial names the refused ones even if another address failed for
// another reason. All addresses are loopback: Go sorts the answers by
// scope and keeps the order of these.
func TestDialSeveralAddresses(t *testing.T) {
	only1 := []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}
	config := func(port int, allowed []netip.Prefix, list ...string) imapsync.Config {
		cfg := imapsync.Config{
			Host: "mail.example.", Port: port, TLSMode: imapsync.TLSModeNone, Username: "u", Password: "pw", AllowedNetworks: allowed,
		}
		imapsync.SetResolver(&cfg, memoryDNS(addrs(list...)))
		return cfg
	}

	t.Run("refused then allowed", func(t *testing.T) {
		s := imaptest.StartScript(t, func(c *imaptest.ScriptConn) error {
			if err := c.Greet(""); err != nil {
				return err
			}
			return drain(c)
		})
		// Nothing allowed: both are tried, the refused one first.
		_, err := imapsync.Dial(t.Context(), config(s.Port, nil, "127.0.0.2", "127.0.0.1"))
		if got := wantBlocked(t, err); !slices.Equal(got, addrs("127.0.0.2", "127.0.0.1")) {
			t.Fatalf("tried %v, want 127.0.0.2 before 127.0.0.1", got)
		}
		// The same answer with the second one allowed connects to it.
		conn, err := imapsync.Dial(t.Context(), config(s.Port, only1, "127.0.0.2", "127.0.0.1"))
		if err != nil {
			t.Fatal(err)
		}
		_ = conn.Close()
	})

	// A port nothing listens on.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	t.Run("closed port and refused", func(t *testing.T) {
		// Go returns the first address's error, "connection refused".
		for _, list := range [][]string{{"127.0.0.1", "127.0.0.2"}, {"127.0.0.2", "127.0.0.1"}} {
			_, err := imapsync.Dial(t.Context(), config(closed, only1, list...))
			if got := wantBlocked(t, err); !slices.Equal(got, addrs("127.0.0.2")) {
				t.Errorf("%v: refused %v, want 127.0.0.2", list, got)
			}
		}
	})

	t.Run("many refused", func(t *testing.T) {
		var list []string
		for i := range 50 {
			list = append(list, fmt.Sprintf("127.0.1.%d", i/2+1)) // each twice
		}
		_, err := imapsync.Dial(t.Context(), config(closed, nil, list...))
		if got := wantBlocked(t, err); !slices.Equal(got, addrs("127.0.1.1", "127.0.1.2", "127.0.1.3", "127.0.1.4")) {
			t.Errorf("refused %v, want the first four, each once", got)
		}
	})

	t.Run("caller ended", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err := imapsync.Dial(ctx, config(closed, nil, "127.0.0.2"))
		wantCategory(t, err, imapsync.CategoryTimeout, false)
	})
}
