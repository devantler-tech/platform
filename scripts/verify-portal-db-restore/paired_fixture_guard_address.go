package main

import (
	"net/netip"
	"strings"
)

// Keep the pinned ZITADEL release's defaults around the single address
// reserved for this run's private callback. The production provider keeps its
// own configuration. The fixture never accepts an address from workflow input.
func pairedFixtureGuardDenylist(raw string) (string, error) {
	addr, err := netip.ParseAddr(raw)
	if err != nil || !addr.Is4() || !addr.IsPrivate() || addr.String() != raw {
		return "", refusal{"fixture-guard-address"}
	}
	defaults := strings.Fields("0.0.0.0/8 10.0.0.0/8 100.64.0.0/10 127.0.0.0/8 169.254.0.0/16 172.16.0.0/12 192.168.0.0/16 198.18.0.0/15 ::/128 ::1/128 fc00::/7 fe80::/10")
	denied := []string{"localhost"}
	for _, entry := range defaults {
		prefix := netip.MustParsePrefix(entry)
		if !prefix.Contains(addr) {
			denied = append(denied, entry)
			continue
		}
		for bit := prefix.Bits(); bit < addr.BitLen(); bit++ {
			sibling := addr.As4()
			sibling[bit/8] ^= 1 << (7 - bit%8)
			denied = append(denied, netip.PrefixFrom(netip.AddrFrom4(sibling), bit+1).Masked().String())
		}
	}
	return strings.Join(denied, ","), nil
}
