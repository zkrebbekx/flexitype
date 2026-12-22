package safedial

import (
	"net"
	"testing"

	. "github.com/smartystreets/goconvey/convey"
)

// documentedRanges is the text form of every blocked range, as RFCs and
// operators write them.
func documentedRanges() []string {
	return []string{
		"100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "198.18.0.0/15",
		"198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4",
		"64:ff9b::/96", "100::/64", "2001:db8::/32",
	}
}

func TestBlockedPrefixes(t *testing.T) {
	Convey("Given the blocked prefixes built from bytes", t, func() {
		got := make([]string, 0, len(blockedPrefixes()))
		for _, p := range blockedPrefixes() {
			got = append(got, p.String())
		}

		Convey("When they are printed", func() {
			Convey("Then they are the documented ranges", func() {
				So(got, ShouldResemble, documentedRanges())
			})
		})

		Convey("When an address at or next to each range edge is checked", func() {
			addrs := []string{
				"100.63.255.255", "100.64.0.0", "100.127.255.255", "100.128.0.0",
				"192.0.0.1", "192.0.1.1", "192.0.2.1", "198.17.255.255", "198.18.0.1",
				"198.19.255.255", "198.20.0.0", "198.51.100.7", "203.0.113.9",
				"239.255.255.254", "240.0.0.1", "255.255.255.254", "8.8.8.8",
				"::ffff:100.64.0.1", "::ffff:8.8.8.8", "64:ff9b::1.2.3.4",
				"64:ff9b:1::1", "100::1", "100:0:0:1::1", "2001:db8::1",
				"2001:db9::1", "2606:4700::1111",
			}

			Convey("Then each verdict equals a check against the parsed ranges", func() {
				for _, a := range addrs {
					ip := net.ParseIP(a)
					So(isPublic(ip), ShouldEqual, parsedIsPublic(ip))
				}
			})
		})
	})
}

// parsedIsPublic is the check with net.ParseCIDR ranges, which the byte-built
// prefixes replaced.
func parsedIsPublic(ip net.IP) bool {
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return false
	}
	for _, c := range documentedRanges() {
		_, n, err := net.ParseCIDR(c)
		So(err, ShouldBeNil)
		if n.Contains(ip) {
			return false
		}
	}
	return true
}
