// File store.go defines TaskStore and a JSON-file persistent backend so queued tasks, results, delayed timers, and dynamic crons survive restarts.
package work

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// PersistedDelayedJob captures a pending delayed task scheduled to fire at RunAt (UTC).
type PersistedDelayedJob struct {
	ID            string                   `json:"id"`
	Effect        contract.DeferTaskEffect `json:"effect"`
	MaxRetries    int                      `json:"max_retries,omitempty"`
	TimeoutNanos  int64                    `json:"timeout_nanos,omitempty"`
	DynamicCronID string                   `json:"dynamic_cron_id,omitempty"`
	RunAt         time.Time                `json:"run_at"`
}

// SchedulerSnapshot holds serializable task results, order, delayed jobs, and dynamic cron states.
type SchedulerSnapshot struct {
	Order        []string                       `json:"order,omitempty"`
	Results      map[string]contract.TaskResult `json:"results,omitempty"`
	Delayed      []PersistedDelayedJob          `json:"delayed,omitempty"`
	DynamicTasks []DynamicTask                  `json:"dynamic_tasks,omitempty"`
	DynamicCrons []DynamicCronState             `json:"dynamic_crons,omitempty"`
}

// TaskStore persists and restores SchedulerSnapshot state across process restarts.
type TaskStore interface {
	Load() (SchedulerSnapshot, error)
	Save(snap SchedulerSnapshot) error
}

// JSONFileTaskStore implements TaskStore using atomic temp-file writes to a single JSON file.
type JSONFileTaskStore struct {
	mu   sync.Mutex
	path string
}

// NewJSONFileTaskStore creates a JSONFileTaskStore rooted at path.
func NewJSONFileTaskStore(path string) (*JSONFileTaskStore, error) {
	clean := filepath.Clean(path)
	if clean == "" || clean == "." {
		return nil, fmt.Errorf("task store path must be non-empty")
	}
	return &JSONFileTaskStore{path: clean}, nil
}

// Load reads and decodes the persisted SchedulerSnapshot, returning an empty snapshot if the file does not exist yet.
func (s *JSONFileTaskStore) Load() (SchedulerSnapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	raw, err := os.ReadFile(s.path)
	if os.IsNotExist(err) {
		return SchedulerSnapshot{}, nil
	}
	if err != nil {
		return SchedulerSnapshot{}, fmt.Errorf("read task store %q: %w", s.path, err)
	}
	if len(raw) == 0 {
		return SchedulerSnapshot{}, nil
	}
	var snap SchedulerSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return SchedulerSnapshot{}, fmt.Errorf("decode task store %q: %w", s.path, err)
	}
	return snap, nil
}

// Save writes snap atomically to disk via a sibling temporary file and rename.
func (s *JSONFileTaskStore) Save(snap SchedulerSnapshot) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return fmt.Errorf("create task store dir: %w", err)
	}
	raw, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return fmt.Errorf("encode task store: %w", err)
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return fmt.Errorf("write task store temp file: %w", err)
	}
	if err := os.Rename(tmp, s.path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("commit task store %q: %w", s.path, err)
	}
	return nil
}
