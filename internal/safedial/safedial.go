// Package safedial builds HTTP clients that refuse to connect to private,
// loopback, link-local or otherwise non-public addresses. It guards
// outbound requests to consumer-supplied URLs (webhook deliveries) against
// SSRF: the check runs at dial time against the resolved IP, so it defeats
// DNS rebinding and applies to every redirect hop, not just the first URL.
package safedial

import (
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"syscall"
	"time"
)

// BlockedAddressError is returned when a dial target resolves to a
// non-public address and private egress is not allowed.
type BlockedAddressError struct {
	Host string
	IP   string
}

func (e *BlockedAddressError) Error() string {
	return fmt.Sprintf("safedial: blocked connection to non-public address %s (%s)", e.Host, e.IP)
}

// Options configures a guarded client.
type Options struct {
	// AllowPrivate disables the guard entirely — for on-prem deployments
	// whose consumers legitimately live on private networks.
	AllowPrivate bool
	// Timeout is the whole-request timeout (default 10s).
	Timeout time.Duration
	// UseEnvironmentProxy honours HTTP_PROXY, HTTPS_PROXY and NO_PROXY.
	//
	// It is OFF by default, and turning it on DISABLES the SSRF guard for
	// every request the proxy handles. A proxy moves the connect target from
	// the destination to the proxy itself: the guard then validates the
	// proxy's address, which is public and allowed, and never sees where the
	// request is really going. The proxy makes the internal connection on the
	// caller's behalf.
	//
	// Set it only where the destinations are trusted, or where the proxy
	// enforces its own egress policy.
	UseEnvironmentProxy bool
}

// NewClient returns an *http.Client whose dialer rejects non-public
// targets unless opts.AllowPrivate is set.
func NewClient(opts Options) *http.Client {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}

	// Control runs after the dialer has resolved the name and is about to
	// connect, with the ACTUAL destination address — so validating the IP here
	// closes the DNS-rebinding TOCTOU that a separate pre-dial lookup leaves
	// open (a low-TTL name could resolve to a public IP for the check and a
	// private IP for the connection). It is invoked for every connection
	// attempt, so a multi-record host cannot slip a private IP past on a retry.
	dialer := &net.Dialer{
		Timeout: 5 * time.Second,
		Control: func(_, address string, _ syscall.RawConn) error {
			if opts.AllowPrivate {
				return nil
			}
			return guardAddress(address)
		},
	}
	// No proxy by default, so the Control hook above always sees the real
	// destination.
	//
	// http.ProxyFromEnvironment used to be set here, which quietly handed the
	// decision to the environment: with HTTP_PROXY configured, a webhook aimed
	// at 169.254.169.254 was dialled as a connection to the proxy — public,
	// allowed — and the proxy fetched the metadata service. The guard was
	// still there, still correct, and answering a question about the wrong
	// address.
	proxy := func(*http.Request) (*url.URL, error) {
		return nil, nil //nolint:nilnil // http.Transport.Proxy contract: a nil URL means no proxy.
	}
	if opts.UseEnvironmentProxy {
		proxy = http.ProxyFromEnvironment
	}
	transport := &http.Transport{
		Proxy:                 proxy,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
		DialContext:           dialer.DialContext,
	}
	return &http.Client{Timeout: timeout, Transport: transport}
}

// guardAddress rejects a resolved "ip:port" connection address whose IP is
// non-public. It is called by the dialer's Control hook on the actual address
// being connected to, so it validates the real destination (not a re-resolvable
// name), defeating DNS rebinding.
func guardAddress(address string) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		host = address
	}
	ip := net.ParseIP(host)
	if ip == nil || !isPublic(ip) {
		return &BlockedAddressError{Host: address, IP: host}
	}
	return nil
}

// isPublic reports whether ip is a globally routable unicast address.
func isPublic(ip net.IP) bool {
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return false
	}
	// Cloud metadata and shared CGNAT/benchmark/reserved ranges that
	// net.IP does not classify as private.
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return false
	}
	addr = addr.Unmap()
	for _, p := range blockedPrefixes() {
		if p.Contains(addr) {
			return false
		}
	}
	return true
}

// blockedPrefixes are ranges net.IP does not classify as private but which
// must never be dialled. IPv4-mapped IPv6 is deliberately absent: isPublic
// unmaps an address before the check, and mapped loopback/private addresses
// are already caught by the IsLoopback/IsPrivate checks.
//
// The prefixes are built from bytes rather than parsed, so there is no parse
// error to handle; TestBlockedPrefixes pins their text form.
func blockedPrefixes() []netip.Prefix {
	v4 := func(a, b, c byte, bits int) netip.Prefix {
		return netip.PrefixFrom(netip.AddrFrom4([4]byte{a, b, c, 0}), bits)
	}
	v6 := func(hi0, hi1, hi2, hi3 byte, bits int) netip.Prefix {
		return netip.PrefixFrom(netip.AddrFrom16([16]byte{hi0, hi1, hi2, hi3}), bits)
	}
	return []netip.Prefix{
		v4(100, 64, 0, 10),             // RFC 6598 CGNAT
		v4(192, 0, 0, 24),              // RFC 6890 IETF protocol assignments
		v4(192, 0, 2, 24),              // TEST-NET-1
		v4(198, 18, 0, 15),             // benchmarking
		v4(198, 51, 100, 24),           // TEST-NET-2
		v4(203, 0, 113, 24),            // TEST-NET-3
		v4(240, 0, 0, 4),               // reserved
		v6(0x00, 0x64, 0xff, 0x9b, 96), // NAT64 64:ff9b::/96
		v6(0x01, 0x00, 0x00, 0x00, 64), // discard-only 100::/64
		v6(0x20, 0x01, 0x0d, 0xb8, 32), // documentation 2001:db8::/32
	}
}
