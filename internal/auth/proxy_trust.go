package auth

import (
	"errors"
	"fmt"
	"net"
	"strings"
)

// TrustedProxySet is the explicit allowlist of reverse proxies whose
// X-Forwarded-For header the panel may trust (ADR-009 condition 3,
// threat-model revision T18). Forwarded headers are trusted ONLY from
// these proxies. An empty set trusts nothing: every forwarded header is
// ignored and the socket peer is the client identity.
//
// Operators must configure their proxy to overwrite X-Forwarded-For with
// the client address it observed, not append to a client-supplied value;
// otherwise a client can prepend arbitrary addresses and the leftmost
// entry below is attacker-chosen.
type TrustedProxySet struct {
	nets []*net.IPNet
	ips  map[string]bool
}

// NewTrustedProxySet parses IP or CIDR entries. Any unparseable entry is
// a configuration error: a half-understood allowlist must never silently
// become "trust nobody" or "trust everybody".
func NewTrustedProxySet(entries []string) (*TrustedProxySet, error) {
	s := &TrustedProxySet{ips: make(map[string]bool)}
	for _, entry := range entries {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			return nil, errors.New("trusted proxy entry must not be empty")
		}
		if strings.Contains(entry, "/") {
			_, network, err := net.ParseCIDR(entry)
			if err != nil {
				return nil, fmt.Errorf("invalid trusted proxy CIDR %q: %w", entry, err)
			}
			s.nets = append(s.nets, network)
			continue
		}
		ip := net.ParseIP(entry)
		if ip == nil {
			return nil, fmt.Errorf("invalid trusted proxy IP %q", entry)
		}
		s.ips[ip.String()] = true
	}
	return s, nil
}

// Trusts reports whether ip is an explicitly configured trusted proxy.
func (s *TrustedProxySet) Trusts(ip net.IP) bool {
	if s == nil || ip == nil {
		return false
	}
	if s.ips[ip.String()] {
		return true
	}
	for _, network := range s.nets {
		if network.Contains(ip) {
			return true
		}
	}
	return false
}

// ResolveClientIP returns the client identity for rate limiting and audit
// attribution. peerIP is the address of the socket peer observed by the
// panel itself; xForwardedFor is the raw X-Forwarded-For header value.
//
//   - The peer is not a trusted proxy: the header is ignored entirely and
//     the peer address is returned. A spoofed X-Forwarded-For from an
//     untrusted source can never change rate-limit identity or audit
//     attribution (TP3 checklist §6.4, negative test N13).
//   - The peer is a trusted proxy: the leftmost header entry is the client
//     the proxy observed. An empty header means the peer itself.
//   - A malformed header from a trusted proxy fails closed with an error;
//     the caller must deny the request, not guess an identity.
func ResolveClientIP(peerIP, xForwardedFor string, trusted *TrustedProxySet) (string, error) {
	peer := net.ParseIP(strings.TrimSpace(peerIP))
	if peer == nil || peer.IsUnspecified() {
		return "", errors.New("invalid socket peer IP")
	}
	if !trusted.Trusts(peer) {
		return peer.String(), nil
	}
	header := strings.TrimSpace(xForwardedFor)
	if header == "" {
		return peer.String(), nil
	}
	first := strings.TrimSpace(strings.SplitN(header, ",", 2)[0])
	client := net.ParseIP(first)
	if client == nil || client.IsUnspecified() {
		return "", fmt.Errorf("malformed X-Forwarded-For from trusted proxy")
	}
	return client.String(), nil
}
