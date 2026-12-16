package owlogs

// TrackedAttempts counts the queued attempts the agent holds a unit of work
// for.
func TrackedAttempts() int {
	a := registered.Load()
	a.attempts.mu.Lock()
	defer a.attempts.mu.Unlock()
	count := 0
	for _, element := range a.attempts.byID {
		if element.Value.(*attemptState).unit != nil {
			count++
		}
	}

	return count
}
