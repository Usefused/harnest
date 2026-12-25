// Keeps results of frequent internal jobs from filling the scheduler's memory.
package work

import "strings"

// PruneResults removes the oldest finished results of tasks with the prefix, and keeps the newest ones.
func (s *Scheduler) PruneResults(prefix string, keep int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	finished := 0
	for _, id := range s.order {
		if s.prunable(id, prefix) {
			finished++
		}
	}
	excess := finished - keep
	// Rewriting the list only pays off once something has to go.
	if excess <= 0 {
		return
	}
	kept := make([]string, 0, len(s.order)-excess)
	for _, id := range s.order {
		if excess > 0 && s.prunable(id, prefix) {
			delete(s.results, id)
			delete(s.canceledJobs, id)
			excess--
			continue
		}
		kept = append(kept, id)
	}
	s.order = kept
}

// prunable reports whether a result belongs to the prefix and will not change any more. Caller must hold s.mu.
func (s *Scheduler) prunable(id, prefix string) bool {
	result := s.results[id]
	return strings.HasPrefix(result.Task, prefix) && isTerminalTaskStatus(result.Status)
}
