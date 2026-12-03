package accessreceiver

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"sort"
	"time"
)

// Batch is the canonical, transport-independent form of one Loki push. Both
// the Connect handler and the Loki JSON webhook adapter build it, so payload
// comparison and event numbering are shared.
type Batch struct {
	Streams []Stream
}

// Stream is one Loki stream: labels (sorted by key) plus ordered entries.
type Stream struct {
	Labels  []Label
	Entries []Entry
}

// Label is one stream label.
type Label struct {
	Key   string
	Value string
}

// Entry is one Loki log entry.
type Entry struct {
	// Time is the Loki timestamp in nanoseconds since the Unix epoch.
	TimeNano int64
	Line     string
}

// NewStream builds a Stream with labels sorted by key, so that label order in
// the transport does not change the payload hash.
func NewStream(labels map[string]string, entries []Entry) Stream {
	ls := make([]Label, 0, len(labels))
	for k, v := range labels {
		ls = append(ls, Label{Key: k, Value: v})
	}
	sort.Slice(ls, func(i, j int) bool { return ls[i].Key < ls[j].Key })
	return Stream{Labels: ls, Entries: entries}
}

// Label returns the value of a label.
func (s Stream) Label(key string) (string, bool) {
	for _, l := range s.Labels {
		if l.Key == key {
			return l.Value, true
		}
	}
	return "", false
}

// EntryCount returns the total number of entries.
func (b Batch) EntryCount() int {
	n := 0
	for _, s := range b.Streams {
		n += len(s.Entries)
	}
	return n
}

// Hash returns a stable hex digest of the batch. It covers stream order,
// sorted labels, entry order, timestamps, lines and duplicate entries, with
// length prefixes so that no two different batches share an encoding.
func (b Batch) Hash() string {
	h := sha256.New()
	var buf [8]byte
	writeInt := func(v uint64) {
		binary.BigEndian.PutUint64(buf[:], v)
		h.Write(buf[:])
	}
	writeString := func(s string) {
		writeInt(uint64(len(s)))
		h.Write([]byte(s))
	}
	writeInt(uint64(len(b.Streams)))
	for _, s := range b.Streams {
		writeInt(uint64(len(s.Labels)))
		for _, l := range s.Labels {
			writeString(l.Key)
			writeString(l.Value)
		}
		writeInt(uint64(len(s.Entries)))
		for _, e := range s.Entries {
			writeInt(uint64(e.TimeNano))
			writeString(e.Line)
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Event is one stored domain access.
type Event struct {
	NodeID       string
	BackendEmail string
	Account      string
	Domain       string
	RootDomain   string
	EventTime    time.Time
	LokiTime     time.Time
	DeliveryID   string
	// EventSeq is the flat index of the source entry within the delivery, so
	// (DeliveryID, EventSeq) identifies an event across retries.
	EventSeq uint32
}

// DeliveryStatus is the state of a delivery record.
type DeliveryStatus string

// Delivery statuses.
const (
	DeliveryPending   DeliveryStatus = "pending"
	DeliveryCommitted DeliveryStatus = "committed"
)

// Delivery is an idempotency record. A delivery id gets a pending record before
// its events are written and a committed record once they are all stored.
type Delivery struct {
	ID          string
	PayloadHash string
	Status      DeliveryStatus
	// EventCount is the number of events written for the delivery (committed
	// records only).
	EventCount uint32
}
