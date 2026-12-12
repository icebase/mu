package accessreceiver

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Trojan access logs are routed by a stream label: Loki streams whose
// TrojanServiceLabel value is one of the trojan service names are parsed with
// ParseTrojanLine, every other stream (including streams without the label)
// keeps using the V2Fly parser.
const (
	// TrojanServiceLabel is the Loki stream label that selects the parser.
	TrojanServiceLabel = "compose_service"

	// TrojanAccountPrefix namespaces Trojan accounts so they can never collide
	// with V2Fly e-mail accounts.
	TrojanAccountPrefix = "trojan:"

	// SkipInvalidUser marks a Trojan access record whose user is not a
	// 56-character hexadecimal SHA224 digest.
	SkipInvalidUser = "invalid_user"
	// SkipIgnored marks well-formed Trojan log lines that are not access
	// records (connection accepted, TLS handshake failed, redirection, ...).
	SkipIgnored = "ignored"
)

// trojanServices lists the compose_service values of Trojan containers. Both
// spellings exist in production ("trajon" is a typo that is deployed).
var trojanServices = map[string]struct{}{"trojan": {}, "trajon": {}}

// IsTrojanStream reports whether the stream carries Trojan access logs.
func IsTrojanStream(s Stream) bool {
	v, ok := s.Label(TrojanServiceLabel)
	if !ok {
		return false
	}
	_, ok = trojanServices[strings.ToLower(strings.TrimSpace(v))]
	return ok
}

// ParseStreamLine parses one line of a stream with the parser that matches the
// stream's labels.
func ParseStreamLine(s Stream, line string, loc *time.Location) (ParsedAccess, string) {
	if IsTrojanStream(s) {
		return ParseTrojanLine(line, loc)
	}
	return ParseAccessLine(line, loc)
}

var (
	sha224Hex = regexp.MustCompile(`^[0-9a-fA-F]{56}$`)

	// trojanTextPrefix matches the prefix of the legacy text format:
	//
	//	[INFO]  2026/12/11 15:51:27 <message>
	trojanTextPrefix = regexp.MustCompile(`^\[[A-Za-z]+\]\s+(\d{4}/\d{2}/\d{2} \d{2}:\d{2}:\d{2}(?:\.\d{1,9})?)\s+(.*)$`)

	// trojanTextClosed matches the message of a closed connection in the legacy
	// text format (the traffic counters after "closed" are not stored):
	//
	//	user <sha224> from <ip:port> tunneling to <host:port> closed sent: 44.07 KiB recv: 107.81 KiB
	trojanTextClosed = regexp.MustCompile(`^user (\S+) from (\S+) tunneling to (\S+) closed(?:\s.*)?$`)
)

// trojanClosedMsg is the slog message of a finished, authenticated connection.
const trojanClosedMsg = "user connection closed"

// ParseTrojanLine parses one Trojan log line. Both supported formats describe
// a closed connection; only those lines yield an access, every other Trojan
// line is skipped with SkipIgnored. Byte counters are not stored. loc
// interprets the zone-less legacy timestamp; slog timestamps are RFC 3339.
//
//	[INFO]  2026/12/11 15:51:27 user <sha224> from 1.2.3.4:5678 tunneling to example.com:443 closed sent: 44.07 KiB recv: 107.81 KiB
//	time=2026-12-11T15:47:04.393Z level=INFO msg="user connection closed" user=<sha224> remote=1.2.3.4:5678 target=example.com:443 sent="127 B" recv="86 B"
func ParseTrojanLine(line string, loc *time.Location) (ParsedAccess, string) {
	line = strings.TrimSpace(line)
	if m := trojanTextPrefix.FindStringSubmatch(line); m != nil {
		cm := trojanTextClosed.FindStringSubmatch(m[2])
		if cm == nil {
			return ParsedAccess{}, SkipIgnored
		}
		t, ok := parseV2FlyTime(m[1], loc) // same zone-less "2006/01/02 15:04:05" layout
		if !ok {
			return ParsedAccess{}, SkipMalformed
		}
		return trojanAccess(t, cm[1], cm[3])
	}
	if strings.HasPrefix(line, "time=") {
		kv, ok := parseLogfmt(line)
		if !ok {
			return ParsedAccess{}, SkipMalformed
		}
		if kv["msg"] != trojanClosedMsg {
			if _, hasLevel := kv["level"]; hasLevel {
				return ParsedAccess{}, SkipIgnored
			}
			return ParsedAccess{}, SkipMalformed
		}
		t, err := time.Parse(time.RFC3339Nano, kv["time"])
		if err != nil {
			return ParsedAccess{}, SkipMalformed
		}
		return trojanAccess(t.UTC(), kv["user"], kv["target"])
	}
	return ParsedAccess{}, SkipMalformed
}

func trojanAccess(eventTime time.Time, user, target string) (ParsedAccess, string) {
	if target == "" {
		return ParsedAccess{}, SkipMalformed
	}
	if !sha224Hex.MatchString(user) {
		return ParsedAccess{}, SkipInvalidUser
	}
	host, reason := destinationHost(target)
	if reason != "" {
		return ParsedAccess{}, reason
	}
	domain, root, err := NormalizeDomain(host)
	if err != nil {
		return ParsedAccess{}, SkipInvalidDomain
	}
	account := TrojanAccountPrefix + strings.ToLower(user)
	return ParsedAccess{
		BackendEmail: account,
		Account:      account,
		Domain:       domain,
		RootDomain:   root,
		EventTime:    eventTime.UTC(),
	}, ""
}

// parseLogfmt parses a slog text line (key=value pairs, values optionally
// double-quoted with Go escapes). Duplicate keys keep the last value.
func parseLogfmt(s string) (map[string]string, bool) {
	kv := map[string]string{}
	for i := 0; i < len(s); {
		for i < len(s) && s[i] == ' ' {
			i++
		}
		if i >= len(s) {
			break
		}
		eq := strings.IndexByte(s[i:], '=')
		if eq <= 0 {
			return nil, false
		}
		key := s[i : i+eq]
		if strings.ContainsAny(key, " \"") {
			return nil, false
		}
		i += eq + 1
		if i < len(s) && s[i] == '"' {
			end := i + 1
			for end < len(s) && s[end] != '"' {
				if s[end] == '\\' {
					end++
				}
				end++
			}
			if end >= len(s) {
				return nil, false
			}
			v, err := strconv.Unquote(s[i : end+1])
			if err != nil {
				return nil, false
			}
			kv[key] = v
			i = end + 1
			continue
		}
		end := strings.IndexByte(s[i:], ' ')
		if end < 0 {
			end = len(s) - i
		}
		kv[key] = s[i : i+end]
		i += end
	}
	return kv, true
}
