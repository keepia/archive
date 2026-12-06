package smtpd

import (
	"net/netip"
	"slices"
)

// Exchange Online journal reports (keepia/archive#21). Exchange Online
// cannot log in, so with Server.MicrosoftNetworks set it may hand over
// journal reports without a login: only from those ranges, only over TLS,
// and only to a usable journal address of one smtp account
// (auth.ValidJournalLocalPart), which names the account like a secret.

// MicrosoftNetworksSource is where BuiltinMicrosoftNetworks comes from:
// Microsoft's list of Microsoft 365 IP address ranges, Worldwide (+GCC),
// row 10 ("*.mail.protection.outlook.com", TCP 25), as read on
// MicrosoftNetworksDate. docs/development/process.md section 16 compares
// it with Microsoft's list and its change log before each release; other
// clouds (GCC High, DoD, 21Vianet) have pages of their own and are set
// through KEEPIA_ARCHIVE_SMTP_MICROSOFT_NETWORKS.
const (
	MicrosoftNetworksSource = "https://learn.microsoft.com/en-us/microsoft-365/enterprise/urls-and-ip-address-ranges"
	MicrosoftNetworksDate   = "2026-12-05"
)

// builtinMicrosoftNetworks is row 10 of MicrosoftNetworksSource.
var builtinMicrosoftNetworks = []string{
	"40.92.0.0/15",
	"40.107.0.0/16",
	"52.100.0.0/14",
	"104.47.0.0/17",
	"2a01:111:f400::/48",
	"2a01:111:f403::/48",
}

// BuiltinMicrosoftNetworks returns Exchange Online's sending ranges
// (Worldwide, +GCC), a new slice on each call.
func BuiltinMicrosoftNetworks() []netip.Prefix {
	out := make([]netip.Prefix, 0, len(builtinMicrosoftNetworks))
	for _, s := range builtinMicrosoftNetworks {
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}

// inPrefixes tells whether ip is in one of the prefixes.
func inPrefixes(ip netip.Addr, prefixes []netip.Prefix) bool {
	return slices.ContainsFunc(prefixes, func(p netip.Prefix) bool { return p.Contains(ip) })
}

// UncoveredNetworks returns the prefixes of want that no prefix of
// allowed contains as a whole. With an empty allowlist every address may
// connect, so nothing is uncovered.
func UncoveredNetworks(want, allowed []netip.Prefix) []netip.Prefix {
	if len(allowed) == 0 {
		return nil
	}
	var out []netip.Prefix
	for _, w := range want {
		covered := slices.ContainsFunc(allowed, func(a netip.Prefix) bool {
			return a.Addr().BitLen() == w.Addr().BitLen() && a.Bits() <= w.Bits() && a.Contains(w.Addr())
		})
		if !covered {
			out = append(out, w)
		}
	}
	return out
}
