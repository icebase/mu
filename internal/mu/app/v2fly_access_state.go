package app

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"github.com/google/uuid"
)

const (
	accessStateVersion = 1
	// maxAccessPendingEvents bounds the durable outbox. At capacity the collector stops reading, so
	// the log cursor stops advancing instead of dropping events.
	maxAccessPendingEvents = 100000
	maxAccessStateBytes    = 64 << 20
	// maxAccessDone remembers the most recent fully read files so a tie in modification times can
	// never make the collector read a rotated generation twice.
	maxAccessDone = 32
	// maxAccessQuarantined keeps the newest events the server refused one by one, for manual recovery.
	maxAccessQuarantined = 1000
)

// accessCursor identifies the position reached in the V2Fly access log. The device and inode
// recognise rotation by rename; the prefix hash recognises a file that was truncated and
// refilled in place.
type accessCursor struct {
	Device     uint64
	Inode      uint64
	Offset     int64
	PrefixLen  int
	PrefixHash string
}

// accessFileID identifies a fully read file. Size and modification time guard against inode reuse.
type accessFileID struct {
	Device, Inode uint64
	Size          int64
	ModTimeNanos  int64
}

type accessEvent struct {
	AcceptedAtUnixMillis int64
	BackendEmail         string
	Domain               string
}

// accessBatch is a closed set of events with a stable ID. Its events are never regrouped, so
// resending the batch after a restart or lost response carries the same ID and the same events.
type accessBatch struct {
	ID     string
	Events []accessEvent
}

type accessStateData struct {
	Version int
	NodeID  string
	LogPath string
	Cursor  *accessCursor
	Pending []accessBatch
	// Done lists the newest files read to their end, oldest first.
	Done []accessFileID
	// Quarantined holds the newest events the server refused even when sent alone. A batch the
	// server refuses is committed nowhere, so it is split until only the invalid events remain.
	Quarantined []accessEvent
	// Rejected counts every event moved to Quarantined, including ones that no longer fit the list.
	Rejected int64
}

// accessStore keeps the log cursor and unsent batches in one file, replaced atomically, so an
// event is either still in the log ahead of the cursor or in exactly one pending batch.
type accessStore struct {
	mu     sync.Mutex
	data   accessStateData
	path   string
	lock   *os.File
	closed bool
}

func openAccessStore(path, nodeID, logPath string) (*accessStore, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(absolute), 0700); err != nil {
		return nil, err
	}
	lock, err := lockStateFile(absolute + ".lock")
	if err != nil {
		return nil, err
	}
	store := &accessStore{path: absolute, lock: lock, data: accessStateData{Version: accessStateVersion}}
	if info, err := os.Stat(absolute); err == nil && info.Size() > maxAccessStateBytes {
		_ = store.Close()
		return nil, errors.New("access state file exceeds size limit")
	}
	data, err := os.ReadFile(absolute)
	switch {
	case err == nil:
		if err := json.Unmarshal(data, &store.data); err != nil {
			_ = store.Close()
			return nil, errors.New("invalid access state file")
		}
		if store.data.Version != accessStateVersion || store.data.NodeID != nodeID {
			_ = store.Close()
			return nil, errors.New("access state version or node identity mismatch")
		}
		if err := validateAccessState(store.data); err != nil {
			_ = store.Close()
			return nil, err
		}
		if err := os.Chmod(absolute, 0600); err != nil {
			_ = store.Close()
			return nil, err
		}
	case !errors.Is(err, os.ErrNotExist):
		_ = store.Close()
		return nil, err
	}
	store.data.NodeID = nodeID
	// A different log file starts from its beginning; unsent batches still belong to this node.
	changed := store.data.LogPath != logPath
	if changed {
		store.data.LogPath = logPath
		store.data.Cursor = nil
	}
	// Verify durable storage before reading any log.
	if err := store.update(func(*accessStateData) error { return nil }); err != nil {
		_ = store.Close()
		return nil, err
	}
	return store, nil
}

func validateAccessState(data accessStateData) error {
	invalid := errors.New("invalid access state contents; refusing to reset the log cursor")
	if cursor := data.Cursor; cursor != nil && (cursor.Offset < 0 || cursor.PrefixLen < 0 || int64(cursor.PrefixLen) > cursor.Offset) {
		return invalid
	}
	if len(data.Done) > maxAccessDone || len(data.Quarantined) > maxAccessQuarantined || data.Rejected < 0 {
		return invalid
	}
	count := 0
	seen := make(map[string]struct{}, len(data.Pending))
	for _, batch := range data.Pending {
		if _, duplicate := seen[batch.ID]; duplicate || batch.ID == "" || len(batch.Events) == 0 {
			return invalid
		}
		seen[batch.ID] = struct{}{}
		count += len(batch.Events)
		if count > maxAccessPendingEvents {
			return invalid
		}
		for _, event := range batch.Events {
			if event.AcceptedAtUnixMillis <= 0 || event.BackendEmail == "" || event.Domain == "" {
				return invalid
			}
		}
	}
	return nil
}

func (s *accessStore) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	if s.lock != nil {
		err := s.lock.Close()
		s.lock = nil
		return err
	}
	return nil
}

// update applies change to a copy and commits it durably. In-memory state advances only when
// the new file is in place.
func (s *accessStore) update(change func(*accessStateData) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errors.New("access state is closed")
	}
	next := cloneAccessState(s.data)
	if err := change(&next); err != nil {
		return err
	}
	encoded, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if len(encoded) > maxAccessStateBytes {
		return errors.New("access state exceeds size limit")
	}
	committed, err := writeStateFile(s.path, encoded)
	if committed {
		s.data = next
	}
	return err
}

func (s *accessStore) pendingEvents() (batches, events int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, batch := range s.data.Pending {
		events += len(batch.Events)
	}
	return len(s.data.Pending), events
}

func cloneAccessState(data accessStateData) accessStateData {
	clone := data
	if data.Cursor != nil {
		cursor := *data.Cursor
		clone.Cursor = &cursor
	}
	clone.Done = append([]accessFileID(nil), data.Done...)
	clone.Quarantined = append([]accessEvent(nil), data.Quarantined...)
	clone.Pending = make([]accessBatch, len(data.Pending))
	for i, batch := range data.Pending {
		clone.Pending[i] = accessBatch{ID: batch.ID, Events: append([]accessEvent(nil), batch.Events...)}
	}
	return clone
}

// firstPending returns a copy of the oldest unsent batch.
func (s *accessStore) firstPending() (accessBatch, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.data.Pending) == 0 {
		return accessBatch{}, false
	}
	batch := s.data.Pending[0]
	return accessBatch{ID: batch.ID, Events: append([]accessEvent(nil), batch.Events...)}, true
}

// cursor returns a copy of the log cursor without copying the outbox.
func (s *accessStore) cursor() *accessCursor {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.data.Cursor == nil {
		return nil
	}
	cursor := *s.data.Cursor
	return &cursor
}

// isDone reports whether the file was already read to its end.
func (s *accessStore) isDone(id accessFileID) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Contains(s.data.Done, id)
}

// commitRead moves the cursor past lines that produced events and queues those events as one new
// batch, in a single write. A full outbox refuses the write, so the cursor never passes unsent events.
func (s *accessStore) commitRead(next *accessCursor, events []accessEvent, done *accessFileID) error {
	return s.update(func(data *accessStateData) error {
		if len(events) > 0 {
			pending := len(events)
			for _, batch := range data.Pending {
				pending += len(batch.Events)
			}
			if pending > maxAccessPendingEvents {
				return errors.New("access outbox is full; the log cursor has not advanced")
			}
			data.Pending = append(data.Pending, accessBatch{ID: uuid.NewString(), Events: events})
		}
		data.Cursor = next
		if done != nil {
			data.Done = append(data.Done, *done)
			if extra := len(data.Done) - maxAccessDone; extra > 0 {
				data.Done = data.Done[extra:]
			}
		}
		return nil
	})
}

// acknowledgeFirst removes the oldest batch once the server acknowledged it.
func (s *accessStore) acknowledgeFirst(id string) error {
	return s.update(func(data *accessStateData) error {
		if len(data.Pending) == 0 || data.Pending[0].ID != id {
			return errors.New("access outbox head changed")
		}
		data.Pending = data.Pending[1:]
		return nil
	})
}

// splitFirst replaces a batch the server refused with two smaller ones. The server commits whole
// batches or nothing, so none of its events were stored and regrouping them cannot double count.
func (s *accessStore) splitFirst(id string) error {
	return s.update(func(data *accessStateData) error {
		if len(data.Pending) == 0 || data.Pending[0].ID != id || len(data.Pending[0].Events) < 2 {
			return errors.New("access outbox head changed")
		}
		events := data.Pending[0].Events
		half := len(events) / 2
		pending := make([]accessBatch, 0, len(data.Pending)+1)
		pending = append(pending,
			accessBatch{ID: uuid.NewString(), Events: events[:half:half]},
			accessBatch{ID: uuid.NewString(), Events: events[half:]},
		)
		data.Pending = append(pending, data.Pending[1:]...)
		return nil
	})
}

// quarantineFirst moves a single refused event out of the outbox so it cannot block later batches.
func (s *accessStore) quarantineFirst(id string) error {
	return s.update(func(data *accessStateData) error {
		if len(data.Pending) == 0 || data.Pending[0].ID != id || len(data.Pending[0].Events) != 1 {
			return errors.New("access outbox head changed")
		}
		data.Quarantined = append(data.Quarantined, data.Pending[0].Events...)
		if extra := len(data.Quarantined) - maxAccessQuarantined; extra > 0 {
			data.Quarantined = data.Quarantined[extra:]
		}
		data.Rejected++
		data.Pending = data.Pending[1:]
		return nil
	})
}
