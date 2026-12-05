package clientip

import "net/netip"

// DefaultIPv6PrefixBits is the IPv6 prefix one client is counted by: a
// host usually holds a whole /64, so counting its addresses one by one
// gives it 2^64 allowances.
const DefaultIPv6PrefixBits = 64

// Key is the part of a client address that one client holds, for keying
// per-client limits and counters: an IPv4 address (an IPv4-mapped IPv6
// address counts as its IPv4 address), or the /64 of an IPv6 address in
// prefix form ("2001:db8:1:2::/64"). It returns "" when ip is not an
// address.
func Key(ip string) string {
	return Prefix(ip, DefaultIPv6PrefixBits)
}

// Prefix is [Key] with an IPv6 prefix of v6Bits (1 to 128; 128 keeps
// every IPv6 address on its own). It returns "" when ip is not an
// address. Panics if v6Bits is out of range.
func Prefix(ip string, v6Bits int) string {
	if v6Bits < 1 || v6Bits > 128 {
		panic("clientip: Prefix requires an IPv6 prefix of 1 to 128 bits")
	}
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return ""
	}
	if addr = addr.Unmap(); addr.Is4() {
		return addr.String()
	}
	return netip.PrefixFrom(addr.WithZone(""), v6Bits).Masked().String()
}
