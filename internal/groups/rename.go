package groups

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"time"
)

var ErrRenamePending = errors.New("group rename recovery requires the management owner")
var ErrRenameConflict = errors.New("group rename recovery conflicts with later file changes; preserve files and repair before continuing")

func syncGroupDir(path string) error {
	if runtime.GOOS == "windows" {
		return nil // Windows does not expose directory fsync through os.File.
	}
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

// The five legacy files remain authoritative. This undo journal is removed
// after commit and is never a second source of current group configuration.
// Every forward/reverse prefix preserves each existing key's account set,
// including for old binaries that do not understand the journal.
type renameStep struct {
	File int    `json:"file"`
	Data []byte `json:"data"`
}
type renameJournal struct {
	Version int          `json:"version"`
	Before  [][]byte     `json:"before"`
	Steps   []renameStep `json:"steps"`
}

func (s *Store) renamePaths() []string {
	return []string{s.fp, s.accFp, s.keysFp, s.regionFp, s.pgFp}
}
func (s *Store) renameJournalPath() string {
	return filepath.Join(filepath.Dir(s.fp), ".groups-rename.json")
}
func (s *Store) fresh() *Store {
	return &Store{fp: s.fp, accFp: s.accFp, keysFp: s.keysFp, regionFp: s.regionFp, pgFp: s.pgFp,
		accountOf: map[string][]string{}, regions: map[string]string{}, pgBindings: map[string][]string{}}
}
func (s *Store) install(fresh *Store) {
	s.groups, s.accountOf, s.keys = fresh.groups, fresh.accountOf, fresh.keys
	s.regions, s.pgBindings = fresh.regions, fresh.pgBindings
	s.dirtyAcc, s.dirtyKeys, s.dirtyReg, s.dirtyBind = false, false, false, false
}
func (s *Store) readRenameJournal() (*renameJournal, error) {
	raw, err := os.ReadFile(s.renameJournalPath())
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var j renameJournal
	if json.Unmarshal(raw, &j) != nil || j.Version != 1 || len(j.Before) != 5 || len(j.Steps) > 16 {
		return nil, ErrRenameConflict
	}
	for _, raw := range j.Before {
		if !json.Valid(raw) {
			return nil, ErrRenameConflict
		}
	}
	for _, step := range j.Steps {
		if step.File < 0 || step.File >= 5 || !json.Valid(step.Data) {
			return nil, ErrRenameConflict
		}
	}
	return &j, nil
}

// Match the complete byte vector, rather than accepting each file separately.
// An old writer may have made a legitimate later change after a crash. Unknown
// combinations must never be overwritten with the journal's older preimage.
func (s *Store) renamePrefix(j *renameJournal) (int, error) {
	actual := make([][]byte, 5)
	for i, path := range s.renamePaths() {
		raw, err := os.ReadFile(path)
		if err != nil {
			return 0, ErrRenameConflict
		}
		actual[i] = raw
	}
	expected := slices.Clone(j.Before)
	match := func() bool {
		for i := range expected {
			if !bytes.Equal(actual[i], expected[i]) {
				return false
			}
		}
		return true
	}
	prefix := -1
	if match() {
		prefix = 0
	}
	for i, step := range j.Steps {
		expected[step.File] = step.Data
		if match() {
			prefix = i + 1
		}
	}
	if prefix < 0 {
		return 0, ErrRenameConflict
	}
	return prefix, nil
}

// Called inside the existing shared-authority lock, or by the sole serial
// owner. A candidate never repairs files. Its pending/conflict error prevents
// readiness and authorization until the owner has recovered them.
func (s *Store) recoverRename(writable bool) error {
	j, err := s.readRenameJournal()
	if err != nil || j == nil {
		return err
	}
	prefix, err := s.renamePrefix(j)
	if err != nil {
		return err
	}
	if !writable {
		return ErrRenamePending
	}
	paths := s.renamePaths()
	for i := prefix - 1; i >= 0; i-- {
		step := j.Steps[i]
		previous := j.Before[step.File]
		for n := i - 1; n >= 0; n-- {
			if j.Steps[n].File == step.File {
				previous = j.Steps[n].Data
				break
			}
		}
		if err := writeFileAtomic(paths[step.File], previous); err != nil {
			return fmt.Errorf("group rename rollback incomplete: %w", err)
		}
	}
	if err := os.Remove(s.renameJournalPath()); err != nil {
		return err
	}
	return syncGroupDir(filepath.Dir(s.fp))
}

func (s *Store) renameLocked(oldName, newName string) error {
	run := func() error {
		if err := s.recoverRename(true); err != nil {
			return err
		}
		fresh := s.fresh()
		if err := fresh.loadAll(); err != nil {
			return err
		}
		if !fresh.hasGroupLocked(oldName) {
			return ErrNotFound
		}
		if err := fresh.checkNewGroupNameLocked(newName); err != nil {
			return err
		}
		j := renameJournal{Version: 1, Before: make([][]byte, 5)}
		paths := s.renamePaths()
		legacyValues := []any{fresh.groups, fresh.accountOf, fresh.keys, fresh.regions, fresh.pgBindings}
		for i, path := range paths {
			raw, err := os.ReadFile(path)
			if os.IsNotExist(err) {
				// Older layouts legitimately omit optional files. Materializing
				// their existing empty/default meaning changes no permissions and
				// gives the undo journal a complete, reproducible preimage.
				raw, err = json.MarshalIndent(legacyValues[i], "", "  ")
				if err == nil {
					raw = append(raw, '\n')
					err = writeFileAtomic(path, raw)
				}
			}
			if err != nil {
				return err
			}
			j.Before[i] = raw
		}
		add := func(file int, value any) {
			raw, _ := json.MarshalIndent(value, "", "  ")
			j.Steps = append(j.Steps, renameStep{File: file, Data: append(raw, '\n')})
		}
		// Prepare metadata before any key can refer to the new group.
		fresh.regions[newName] = fresh.RegionOf(oldName)
		if ids, exists := fresh.pgBindings[oldName]; exists {
			fresh.pgBindings[newName] = slices.Clone(ids)
		}
		add(3, fresh.regions)
		add(4, fresh.pgBindings)
		fresh.groups = append(fresh.groups, newName)
		add(0, fresh.groups)
		for uid, gs := range fresh.accountOf {
			if slices.Contains(gs, oldName) {
				gs = append(gs, newName)
				sort.Strings(gs)
				fresh.accountOf[uid] = gs
			}
		}
		add(1, fresh.accountOf)
		for i := range fresh.keys {
			if fresh.keys[i].Group == oldName {
				fresh.keys[i].Group = newName
			}
		}
		add(2, fresh.keys)
		// Keys now refer to newName with exactly the original member set.
		for uid, gs := range fresh.accountOf {
			fresh.accountOf[uid] = slices.DeleteFunc(gs, func(g string) bool { return g == oldName })
		}
		add(1, fresh.accountOf)
		delete(fresh.regions, oldName)
		delete(fresh.pgBindings, oldName)
		add(3, fresh.regions)
		add(4, fresh.pgBindings)
		fresh.groups = slices.DeleteFunc(fresh.groups, func(g string) bool { return g == oldName })
		add(0, fresh.groups)
		raw, _ := json.Marshal(j)
		if err := writeFileAtomic(s.renameJournalPath(), raw); err != nil {
			return err
		}
		var commitErr error
		for i, step := range j.Steps {
			if s.renameWrite != nil {
				commitErr = s.renameWrite(i, paths[step.File], step.Data)
			} else {
				commitErr = writeFileAtomic(paths[step.File], step.Data)
			}
			if commitErr != nil {
				break
			}
		}
		if commitErr == nil {
			commitErr = os.Remove(s.renameJournalPath())
		}
		if commitErr != nil {
			if rollbackErr := s.recoverRename(true); rollbackErr != nil {
				return fmt.Errorf("group rename not committed; %w", rollbackErr)
			}
			previous := s.fresh()
			if err := previous.loadAll(); err != nil {
				return err
			}
			s.install(previous)
			return fmt.Errorf("group rename rolled back: %w", commitErr)
		}
		s.install(fresh)
		if err := syncGroupDir(filepath.Dir(s.fp)); err != nil {
			return fmt.Errorf("group rename installed; commit durability unconfirmed: %w", err)
		}
		return nil
	}
	if s.shared == nil {
		return run()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return s.shared.Update(ctx, s.sharedKey, func(raw json.RawMessage) (json.RawMessage, error) {
		if err := run(); err != nil {
			return nil, err
		}
		return json.RawMessage(`{"version":1}`), nil
	})
}
