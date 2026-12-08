package sessions

import (
	"strconv"
	"strings"
)

func (s *Store) acceptCursor(eventID string) bool {
	if eventID == "" {
		return true
	}
	if !cursorGreater(eventID, s.lastEventID) {
		return false
	}
	s.lastEventID = eventID
	return true
}

func (s *Store) advanceCursor(eventID string) {
	if eventID == "" {
		return
	}
	if s.lastEventID == "" || cursorGreater(eventID, s.lastEventID) {
		s.lastEventID = eventID
	}
}

type cursorPos struct {
	seq int64
	id  string
	ok  bool
}

func parseCursor(raw string) cursorPos {
	raw = strings.TrimSpace(raw)
	seqStr, id, ok := strings.Cut(raw, ":")
	if !ok || seqStr == "" || id == "" {
		return cursorPos{}
	}
	seq, err := strconv.ParseInt(seqStr, 10, 64)
	if err != nil || seq < 0 {
		return cursorPos{}
	}
	return cursorPos{seq: seq, id: id, ok: true}
}

func cursorGreater(a, b string) bool {
	if b == "" {
		return a != ""
	}
	ca, cb := parseCursor(a), parseCursor(b)
	if ca.ok && cb.ok {
		if ca.seq != cb.seq {
			return ca.seq > cb.seq
		}
		return ca.id > cb.id
	}
	return a != b
}
