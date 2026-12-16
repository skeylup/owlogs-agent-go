package owlogs

import (
	linked "container/list"
	"sync"
	"time"
)

const (
	// maxAttempts bounds the queued attempts the agent remembers, running or
	// ended: the oldest is forgotten first.
	maxAttempts = 1024
	// attemptTTL forgets an attempt no worker event ever ended: the queue
	// could not delete or release its job.
	attemptTTL = time.Hour
)

// attemptState is what the agent remembers of a queued job's latest attempt.
type attemptState struct {
	id string
	// unit is nil once the attempt ended.
	unit *unit
	// ids are known with TracerProvider only.
	ids    attemptIDs
	hasIDs bool
	// ended is the number of the attempt that ended, 0 while one runs.
	ended int
	since time.Time
}

// attemptStore holds the attempts by job ID, the oldest first.
type attemptStore struct {
	mu    sync.Mutex
	byID  map[string]*linked.Element
	order linked.List
}

// put remembers state in place of what was known of its job.
func (s *attemptStore) put(state attemptState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.putLocked(state)
}

func (s *attemptStore) putLocked(state attemptState) {
	if s.byID == nil {
		s.byID = map[string]*linked.Element{}
	}
	if old, ok := s.byID[state.id]; ok {
		s.order.Remove(old)
	}
	state.since = time.Now()
	s.byID[state.id] = s.order.PushBack(&state)
	for front := s.order.Front(); front != nil; front = s.order.Front() {
		oldest := front.Value.(*attemptState)
		if s.order.Len() <= maxAttempts && time.Since(oldest.since) < attemptTTL {
			break
		}
		s.order.Remove(front)
		delete(s.byID, oldest.id)
	}
}

// get is what is known of a job, false for nothing or too long ago.
func (s *attemptStore) get(id string) (attemptState, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.getLocked(id)
}

func (s *attemptStore) getLocked(id string) (attemptState, bool) {
	element, ok := s.byID[id]
	if !ok {
		return attemptState{}, false
	}
	state := element.Value.(*attemptState)
	if time.Since(state.since) >= attemptTTL {
		s.order.Remove(element)
		delete(s.byID, id)

		return attemptState{}, false
	}

	return *state, true
}

// begin is the unit of the attempt running, made of fresh when it has none.
// detached tells a context that never ends, which may outlive its attempt: it
// begins nothing for an attempt known to have ended.
func (s *attemptStore) begin(id string, number int, detached bool, fresh *unit) *unit {
	s.mu.Lock()
	defer s.mu.Unlock()
	state, ok := s.getLocked(id)
	switch {
	case state.unit != nil:
		return state.unit
	case ok && detached && number <= state.ended:
		return nil
	}
	s.putLocked(attemptState{id: id, unit: fresh})

	return fresh
}

// end forgets the unit of an attempt, and remembers that it ran.
func (s *attemptStore) end(id string, number int) {
	s.put(attemptState{id: id, ended: number})
}
