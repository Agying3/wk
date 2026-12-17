package collectionservice

import (
	"sync"

	"workbuddy2api/internal/collection"
	rr "workbuddy2api/internal/raccoonruntime"
)

// NewMaintenanceExecutor keeps the legacy host without a durable collection manager
// bounded too. Its receipts are process-local. Runtime intents remain durable.
func NewMaintenanceExecutor(rt *rr.Runtime, startPaused bool) (*collection.Manager, error) {
	s := &Service{Raccoon: rt}
	manager, err := collection.New(collection.Options{StartPaused: startPaused, Generation: s.generation, Store: &transientCollectionStore{}, Run: s.run})
	if err != nil {
		return nil, err
	}
	s.Manager = manager
	return manager, nil
}

type transientCollectionStore struct {
	mu   sync.Mutex
	rows map[string][]byte
}

func (s *transientCollectionStore) CollectionLoad() (map[string][]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string][]byte{}
	for k, v := range s.rows {
		out[k] = append([]byte(nil), v...)
	}
	return out, nil
}

func (s *transientCollectionStore) CollectionSave(rows map[string][]byte, deletes []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rows == nil {
		s.rows = map[string][]byte{}
	}
	for k, v := range rows {
		s.rows[k] = append([]byte(nil), v...)
	}
	for _, k := range deletes {
		delete(s.rows, k)
	}
	return nil
}
