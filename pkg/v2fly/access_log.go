package v2fly

import (
	"net"
	"regexp"
	"strings"
	"time"
)

// AccessEvent is one accepted proxy request whose destination is a hostname.
type AccessEvent struct {
	// AcceptedAt is the time written by V2Fly. The log carries no zone, so it is read in the
	// location given to ParseAccessLine.
	AcceptedAt time.Time
	// Email is the backend identity as logged, including a "#vless" suffix when present.
	Email string
	// Domain is the lower-case destination hostname without port or trailing dot.
	Domain string
}

// AccessSkip explains why a log line produced no event.
type AccessSkip string

const (
	AccessOK            AccessSkip = ""
	AccessSkipMalformed AccessSkip = "malformed"      // not an access-log line or violates the strict grammar
	AccessSkipRejected  AccessSkip = "not_accepted"   // status other than accepted
	AccessSkipIP        AccessSkip = "ip_destination" // destination is an IP address
	AccessSkipDomain    AccessSkip = "invalid_domain" // destination is not a valid ASCII hostname
	AccessSkipNoEmail   AccessSkip = "no_email"       // no user identity on the line
	AccessSkipTime      AccessSkip = "invalid_time"   // timestamp cannot be read
	AccessSkipNonTCPUDP AccessSkip = "other_network"  // destination is not tcp: or udp:
)

// The grammar is deliberately strict. Clients control the destination hostname, so the line is
// only accepted when destination and identity are single whitespace-free tokens and the identity
// ends the line. A hostname containing spaces or line breaks therefore cannot forge an identity.
//
//	2026/12/02 21:56:00[.000000] [from ]<source> accepted <network>:<destination> [<detour>] email: <identity>
var accessLine = regexp.MustCompile(
	`^(\d{4}/\d{2}/\d{2} \d{2}:\d{2}:\d{2}(?:\.\d+)?) (?:from )?(\S+) (\S+) (\S+)(?: \[([^\]\s][^\]]*)\])?(?: email: (\S+))?$`)

// minAccessTimeMillis is the oldest timestamp the MU Server accepts (2020-01-01 UTC).
const minAccessTimeMillis = 1577836800000

const (
	accessTimeLayout = "2006/01/02 15:04:05"
	maxAccessLine    = 4096
	maxEmailLength   = 128
)

// ParseAccessLine reads one V2Fly access-log line. It returns an event only for accepted
// requests with a hostname destination and a user identity.
func ParseAccessLine(line string, loc *time.Location) (AccessEvent, AccessSkip) {
	line = strings.TrimRight(line, "\r\n")
	if len(line) > maxAccessLine {
		return AccessEvent{}, AccessSkipMalformed
	}
	match := accessLine.FindStringSubmatch(line)
	if match == nil {
		return AccessEvent{}, AccessSkipMalformed
	}
	stamp, status, destination, email := match[1], match[3], match[4], match[6]
	if status != "accepted" {
		if status == "rejected" || status == "failed" {
			return AccessEvent{}, AccessSkipRejected
		}
		return AccessEvent{}, AccessSkipMalformed
	}
	if email == "" {
		return AccessEvent{}, AccessSkipNoEmail
	}
	// "#vless" is the only '#' V2Fly identities carry; the MU Server rejects anything else.
	if len(email) > maxEmailLength || strings.Contains(strings.TrimSuffix(strings.ToLower(email), "#vless"), "#") {
		return AccessEvent{}, AccessSkipMalformed
	}
	if loc == nil {
		loc = time.Local
	}
	accepted, err := time.ParseInLocation(accessTimeLayout, stamp[:len(accessTimeLayout)], loc)
	if err != nil {
		return AccessEvent{}, AccessSkipTime
	}
	if fraction := stamp[len(accessTimeLayout):]; fraction != "" {
		nanos, ok := parseFraction(fraction[1:])
		if !ok {
			return AccessEvent{}, AccessSkipTime
		}
		accepted = accepted.Add(time.Duration(nanos))
	}
	if accepted.UnixMilli() < minAccessTimeMillis {
		return AccessEvent{}, AccessSkipTime
	}
	host, skip := destinationHost(destination)
	if skip != AccessOK {
		return AccessEvent{}, skip
	}
	domain, ok := NormalizeAccessDomain(host)
	if !ok {
		if net.ParseIP(strings.Trim(host, "[]")) != nil {
			return AccessEvent{}, AccessSkipIP
		}
		return AccessEvent{}, AccessSkipDomain
	}
	return AccessEvent{AcceptedAt: accepted, Email: email, Domain: domain}, AccessOK
}

func parseFraction(digits string) (int64, bool) {
	if digits == "" {
		return 0, false
	}
	digits = digits[:min(len(digits), 9)]
	var value int64
	for _, char := range digits {
		if char < '0' || char > '9' {
			return 0, false
		}
		value = value*10 + int64(char-'0')
	}
	for i := len(digits); i < 9; i++ {
		value *= 10
	}
	return value, true
}

// destinationHost extracts the host from "<network>:<host>:<port>", "tcp:[v6]:443" or "tcp:host".
func destinationHost(destination string) (string, AccessSkip) {
	network, rest, found := strings.Cut(destination, ":")
	if !found || (network != "tcp" && network != "udp") {
		return "", AccessSkipNonTCPUDP
	}
	if strings.HasPrefix(rest, "[") {
		end := strings.Index(rest, "]")
		if end < 0 {
			return "", AccessSkipMalformed
		}
		return rest[:end+1], AccessOK
	}
	if index := strings.LastIndexByte(rest, ':'); index >= 0 {
		port := rest[index+1:]
		if port == "" || strings.Trim(port, "0123456789") != "" {
			return "", AccessSkipMalformed
		}
		rest = rest[:index]
	}
	return rest, AccessOK
}

// NormalizeAccessDomain returns the canonical form of a destination hostname: lower case, one
// trailing dot removed, ASCII labels of letters, digits, underscore and inner hyphens. IP addresses and
// anything else are rejected. The MU Server applies the same rules before aggregating.
func NormalizeAccessDomain(host string) (string, bool) {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if host == "" || len(host) > 253 || net.ParseIP(host) != nil {
		return "", false
	}
	labels := strings.Split(host, ".")
	// The server rejects a numeric top-level label (RFC 3696), as in 256.1.1.1 or foo.123. Sending one
	// would make it refuse, and every event it was batched with would have to be split and resent.
	if allDigits(labels[len(labels)-1]) {
		return "", false
	}
	for _, label := range labels {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return "", false
		}
		for i := 0; i < len(label); i++ {
			char := label[i]
			if (char < 'a' || char > 'z') && (char < '0' || char > '9') && char != '-' && char != '_' {
				return "", false
			}
		}
	}
	return host, true
}

func allDigits(label string) bool {
	for i := 0; i < len(label); i++ {
		if label[i] < '0' || label[i] > '9' {
			return false
		}
	}
	return label != ""
}
