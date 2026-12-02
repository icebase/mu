package app

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
)

const (
	accessStateVersion = 1
	// maxAccessPendingEvents bounds the durable outbox. At capacity the collector stops reading, so
	// the log cursor stops advancing instead of dropping events.
	maxAccessPendingEvents = 100000
	maxAccessStateBytes    = 64 << 20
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
	// Rejected counts batches the server permanently refused as invalid. They are dropped so a
	// single bad batch cannot block every later one.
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

func (s *accessStore) snapshot() accessStateData {
	s.mu.Lock()
	defer s.mu.Unlock()
	return cloneAccessState(s.data)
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

// finishFirst removes the oldest batch once the server acknowledged it, or permanently rejected it.
func (s *accessStore) finishFirst(id string, rejected bool) error {
	return s.update(func(data *accessStateData) error {
		if len(data.Pending) == 0 || data.Pending[0].ID != id {
			return errors.New("access outbox head changed")
		}
		data.Pending = data.Pending[1:]
		if rejected {
			data.Rejected++
		}
		return nil
	})
}
