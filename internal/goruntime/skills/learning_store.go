// Defines how learned skills are stored and opens the store that a project configured.
package skills

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/store"
	features "harnest.dev/harnest/internal/nativefeatures"
)

// LearningOwner says whose skills a record holds. An empty User means everyone who uses the agent.
type LearningOwner struct {
	Agent string
	User  string
}

// LearningRecord is what a store holds for one owner.
type LearningRecord struct {
	Catalog []byte
	Version int64
	// Withheld is the flag of each skill as it is stored now. People may change it outside Harnest.
	Withheld map[string]bool
}

// LearningChange replaces an owner's catalog.
type LearningChange struct {
	Catalog []byte
	// Version is the one that was read. Create is set when there was none.
	Version int64
	Create  bool
	Skills  []SkillCandidate
}

// LearningPersistence stores learned skills by owner.
type LearningPersistence interface {
	Load(ctx context.Context, owner LearningOwner) (record LearningRecord, found bool, err error)
	// Save reports false when another process changed the catalog first.
	Save(ctx context.Context, owner LearningOwner, change LearningChange) (written bool, err error)
	Owners(ctx context.Context) ([]LearningOwner, error)
}

// OpenLearningBackend connects to a remote database.
type OpenLearningBackend func(ctx context.Context, dsn string) (LearningPersistence, error)

// Remote databases register only in builds that contain their driver. The map is created on first use,
// because code that runs at startup would keep this package in every slim agent.
var learningBackends map[string]OpenLearningBackend

// RegisterLearningBackend adds a remote database for learned skills.
func RegisterLearningBackend(kind string, open OpenLearningBackend) {
	if learningBackends == nil {
		learningBackends = map[string]OpenLearningBackend{}
	}
	learningBackends[strings.ToLower(strings.TrimSpace(kind))] = open
}

// StoreFor returns where a project keeps its learned skills: its own setting, or else the database of its sessions.
func StoreFor(storage agentir.StorageRuntimeSpec) (spec *agentir.StorageBackendSpec, shared bool) {
	if storage.Skills != nil {
		return storage.Skills, false
	}
	return storage.Sessions, true
}

// OpenLearningPersistence opens a project's store. Relative SQLite paths start at dir.
func OpenLearningPersistence(ctx context.Context, storage agentir.StorageRuntimeSpec, dir string) (LearningPersistence, error) {
	spec, shared := StoreFor(storage)
	if spec == nil {
		return NewMemoryLearningPersistence(), nil
	}
	kind := strings.ToLower(strings.TrimSpace(spec.Kind))
	switch kind {
	case "", "memory":
		return NewMemoryLearningPersistence(), nil
	case "sqlite":
		if !features.SQLite {
			return nil, fmt.Errorf("SQLite driver not linked")
		}
		// Sharing the sessions' setting must also mean sharing their file.
		if shared {
			return NewSQLiteLearningPersistence(ctx, store.SessionsPath(spec))
		}
		return NewSQLiteLearningPersistence(ctx, store.PathIn(dir, spec, DefaultSkillsPath))
	}
	open, ok := learningBackends[kind]
	if !ok {
		return nil, unavailableBackend(kind)
	}
	dsn, err := store.RequiredURL(kind, spec.URLEnv)
	if err != nil {
		return nil, err
	}
	return open(ctx, dsn)
}

// unavailableBackend explains what to do about a database that this program cannot open.
func unavailableBackend(kind string) error {
	switch kind {
	case "postgres", "postgresql", "redis":
		return fmt.Errorf("this harnest build has no %s driver for learned skills; compiled agents include it "+
			"(harnest compile --format executable), or rebuild with -tags harnest_%s", kind, strings.TrimSuffix(kind, "ql"))
	default:
		return fmt.Errorf("learned skills cannot be kept in %q; set spec.storage.skills to sqlite, postgres or redis", kind)
	}
}

// DefaultSkillsPath is where SQLite keeps learned skills when the project names no path.
const DefaultSkillsPath = ".harnest/skills.db"

// MemoryLearningPersistence keeps learned skills until the process ends.
type MemoryLearningPersistence struct {
	mu      sync.Mutex
	records map[LearningOwner]LearningRecord
	status  map[memorySkill]string
}

// memorySkill identifies one skill of one owner.
type memorySkill struct {
	owner   LearningOwner
	version string
}

// NewMemoryLearningPersistence creates an empty store.
func NewMemoryLearningPersistence() *MemoryLearningPersistence {
	return &MemoryLearningPersistence{records: map[LearningOwner]LearningRecord{}, status: map[memorySkill]string{}}
}

// Load returns a copy of the owner's record.
func (m *MemoryLearningPersistence) Load(_ context.Context, owner LearningOwner) (LearningRecord, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	record, ok := m.records[owner]
	record.Withheld = maps.Clone(record.Withheld)
	return record, ok, nil
}

// Save replaces the record when nobody changed it since it was read.
func (m *MemoryLearningPersistence) Save(_ context.Context, owner LearningOwner, change LearningChange) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	record, exists := m.records[owner]
	if exists == change.Create || record.Version != change.Version {
		return false, nil
	}
	if record.Withheld == nil {
		record.Withheld = map[string]bool{}
	}
	for _, item := range change.Skills {
		key := memorySkill{owner, item.Version}
		// The same rule as in the databases: the flag follows the status and otherwise stays as it is.
		if m.status[key] != item.Status {
			m.status[key], record.Withheld[item.Version] = item.Status, item.Withheld
		}
	}
	record.Catalog, record.Version = json.RawMessage(append([]byte(nil), change.Catalog...)), record.Version+1
	m.records[owner] = record
	return true, nil
}

// Owners lists the agents and users that have learned skills.
func (m *MemoryLearningPersistence) Owners(context.Context) ([]LearningOwner, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return sortOwners(slices.Collect(maps.Keys(m.records))), nil
}

// sortOwners orders owners by agent and user, and drops repeated ones.
func sortOwners(owners []LearningOwner) []LearningOwner {
	slices.SortFunc(owners, func(a, b LearningOwner) int {
		return cmp.Or(strings.Compare(a.Agent, b.Agent), strings.Compare(a.User, b.User))
	})
	return slices.Compact(owners)
}
