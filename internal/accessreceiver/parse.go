// Package accessreceiver implements the V2Fly access log receiver: it accepts
// Loki pushes forwarded by the Loki Gateway, stores domain access events in
// ClickHouse and serves statistics over ConnectRPC.
package accessreceiver

import (
	"errors"
	"net"
	"net/netip"
	"regexp"
	"strings"
	"time"

	"golang.org/x/net/publicsuffix"
)

// Skip reasons reported in IngestLokiPushResponse.skipped_events and metrics.
const (
	SkipMalformed     = "malformed"
	SkipRejected      = "rejected"
	SkipIPDestination = "ip_destination"
	SkipNoAccount     = "no_account"
	SkipInvalidDomain = "invalid_domain"
	SkipOversizeLine  = "oversize_line"
)

const (
	maxDomainLength = 253
	maxLabelLength  = 63
)

// ErrInvalidDomain is returned for names that are not plain hostnames.
var ErrInvalidDomain = errors.New("not a valid hostname")

// NormalizeDomain lower-cases the host, drops one trailing dot and rejects IP
// addresses, host:port pairs and anything that is not a valid DNS name
// (including all-numeric top-level labels, which indicate a malformed IPv4
// address). It returns the normalized domain and its registrable root (eTLD+1).
// Hosts that are themselves a public suffix, or single labels, are their own
// root.
func NormalizeDomain(raw string) (domain, root string, err error) {
	domain = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(raw)), ".")
	if !validHostname(domain) {
		return "", "", ErrInvalidDomain
	}
	root, err = publicsuffix.EffectiveTLDPlusOne(domain)
	if err != nil {
		root = domain
	}
	return domain, root, nil
}

func validHostname(host string) bool {
	if host == "" || len(host) > maxDomainLength || strings.ContainsAny(host, ":/[]@%") {
		return false
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return false
	}
	labels := strings.Split(host, ".")
	for _, label := range labels {
		if !validLabel(label) {
			return false
		}
	}
	return !allDigits(labels[len(labels)-1])
}

func validLabel(label string) bool {
	if label == "" || len(label) > maxLabelLength || label[0] == '-' || label[len(label)-1] == '-' {
		return false
	}
	for i := 0; i < len(label); i++ {
		c := label[i]
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-', c == '_':
		default:
			return false
		}
	}
	return true
}

func allDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return s != ""
}

// NormalizeAccount strips the protocol suffix (everything from the first '#')
// and lower-cases the account so VMess and VLESS access of one proxy account
// merge. It returns "" when nothing is left.
func NormalizeAccount(raw string) string {
	raw = strings.TrimSpace(raw)
	if i := strings.IndexByte(raw, '#'); i >= 0 {
		raw = raw[:i]
	}
	return strings.ToLower(strings.TrimSpace(raw))
}

// ParsedAccess is one accepted V2Fly access log line with a hostname target.
type ParsedAccess struct {
	BackendEmail string
	Account      string
	Domain       string
	RootDomain   string
	// EventTime is the V2Fly accept time, in UTC.
	EventTime time.Time
}

// sourcePattern matches the optional client address that follows the
// timestamp. V2Fly prints either "from <addr> " (often with a network prefix,
// e.g. "from tcp:1.2.3.4:5678 ") or, in newer builds, the bare endpoint
// ("1.2.3.4:5678 " or "[2001:db8::1]:5678 ") without the "from" keyword. The
// bare form is restricted to an IPv4 or bracketed IPv6 endpoint so that stray
// words before "accepted" are not mistaken for an address.
const sourcePattern = `(?:from \S+|(?:(?:tcp|udp):)?(?:\d{1,3}(?:\.\d{1,3}){3}|\[[^\]\s]+\]):\d{1,5})`

// accessLine matches V2Fly access log lines:
//
//	2026/12/02 16:25:19.123456 from tcp:1.2.3.4:5678 accepted tcp:example.com:443 [in -> out] email: user@x#vless
//	2026/12/02 16:25:19.123456 1.2.3.4:5678 accepted tcp:example.com:443 email: user@x#vless
//
// The source address (with or without "from"), the [detour] block and the
// email are optional so that older formats still parse; a missing email is
// reported as no_account.
var accessLine = regexp.MustCompile(
	`^(\d{4}/\d{2}/\d{2} \d{2}:\d{2}:\d{2}(?:\.\d{1,9})?) (?:(` + sourcePattern + `) )?(accepted|rejected)\s+(\S+)(?:\s+\[[^\]]*\])?(?:\s+email:\s*(.*))?$`)

// rejectedLine matches refused connections, whose tail is free-form text.
var rejectedLine = regexp.MustCompile(
	`^\d{4}/\d{2}/\d{2} \d{2}:\d{2}:\d{2}(?:\.\d{1,9})? (?:` + sourcePattern + ` )?rejected(?:\s|$)`)

// ParseAccessLine parses one raw log line. loc interprets the zone-less V2Fly
// timestamp. On a skipped line the second result is one of the Skip* reasons.
func ParseAccessLine(line string, loc *time.Location) (ParsedAccess, string) {
	line = strings.TrimSpace(line)
	if rejectedLine.MatchString(line) {
		return ParsedAccess{}, SkipRejected
	}
	m := accessLine.FindStringSubmatch(line)
	if m == nil || m[3] != "accepted" {
		return ParsedAccess{}, SkipMalformed
	}
	eventTime, ok := parseV2FlyTime(m[1], loc)
	if !ok {
		return ParsedAccess{}, SkipMalformed
	}
	host, reason := destinationHost(m[4])
	if reason != "" {
		return ParsedAccess{}, reason
	}
	backendEmail := strings.TrimSpace(m[5])
	account := NormalizeAccount(backendEmail)
	if account == "" {
		return ParsedAccess{}, SkipNoAccount
	}
	domain, root, err := NormalizeDomain(host)
	if err != nil {
		return ParsedAccess{}, SkipInvalidDomain
	}
	return ParsedAccess{
		BackendEmail: backendEmail,
		Account:      account,
		Domain:       domain,
		RootDomain:   root,
		EventTime:    eventTime,
	}, ""
}

func parseV2FlyTime(s string, loc *time.Location) (time.Time, bool) {
	layout := "2006/01/02 15:04:05"
	if strings.Contains(s, ".") {
		layout += ".999999999"
	}
	t, err := time.ParseInLocation(layout, s, loc)
	if err != nil {
		return time.Time{}, false
	}
	return t.UTC(), true
}

// destinationHost extracts the host of "tcp:host:port". IP targets are
// reported as SkipIPDestination.
func destinationHost(dest string) (string, string) {
	for _, prefix := range []string{"tcp:", "udp:"} {
		if strings.HasPrefix(dest, prefix) {
			dest = dest[len(prefix):]
			break
		}
	}
	host, _, err := net.SplitHostPort(dest)
	if err != nil || host == "" {
		return "", SkipMalformed
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return "", SkipIPDestination
	}
	return host, ""
}
