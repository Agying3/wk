package groups

import (
	"context"
	"encoding/json"
	"slices"
	"time"
)

// writeFresh holds the same authority transaction while loading, validating,
// changing and persisting state. A caller must express its operation against
// current; copying a previously loaded field into current would lose peer edits.
// The working copy is published only after the operation succeeds.
func (s *Store) writeFresh(change func(current *Store) error) error {
	if err := s.prepareWrite(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.readOnly {
		return ErrReadOnly
	}
	var current *Store
	apply := func() error {
		if err := s.recoverRename(true); err != nil {
			return err
		}
		if err := s.ensureDefaultDefinitionLocked(); err != nil {
			return err
		}
		if s.shared != nil {
			current = s.fresh()
			if err := current.loadAll(); err != nil {
				return err
			}
		} else {
			current = s.copyStateLocked()
		}
		return change(current)
	}
	var err error
	if s.shared == nil {
		err = apply()
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		err = s.shared.Update(ctx, s.sharedKey, func(raw json.RawMessage) (json.RawMessage, error) {
			if err := apply(); err != nil {
				return nil, err
			}
			return json.RawMessage(`{"version":1}`), nil
		})
	}
	if err == nil {
		s.install(current)
	}
	return err
}

func (s *Store) mutate(change func(current *Store) (bool, error)) error {
	return s.writeFresh(func(current *Store) error {
		changed, err := change(current)
		if err != nil || !changed {
			return err
		}
		return current.persistFilesLocked()
	})
}

// Serial mode has no overlap peers, but still needs a separate working copy so
// validation or filesystem errors do not publish a half-applied mutation.
func (s *Store) copyStateLocked() *Store {
	current := s.fresh()
	current.groups = slices.Clone(s.groups)
	for uid, names := range s.accountOf {
		current.accountOf[uid] = slices.Clone(names)
	}
	current.keys = slices.Clone(s.keys)
	for i := range current.keys {
		current.keys[i].Providers = slices.Clone(current.keys[i].Providers)
	}
	for name, region := range s.regions {
		current.regions[name] = region
	}
	for name, ids := range s.pgBindings {
		current.pgBindings[name] = slices.Clone(ids)
	}
	current.dirtyAcc, current.dirtyKeys = s.dirtyAcc, s.dirtyKeys
	current.dirtyReg, current.dirtyBind = s.dirtyReg, s.dirtyBind
	return current
}
