package pool

import (
	"encoding/json"
	"errors"
	"maps"

	"workbuddy2api/internal/coordination"
)

// V1 binaries rebuild the entire runtime row for lease writes. They cannot
// preserve fields introduced later. A companion in the same transaction keeps
// these observations until all V1 writers have drained. Policy enforcement
// and credential generations still require V2 and must never be downgraded.
const observationKey = "pool/account-observations"

type observation struct {
	Path     string
	Revision uint64
	Unknown  int
	Cause    string
}
type observations map[string]observation

func snapshotObservations(s sharedState) observations {
	result := observations{}
	if s.Version != 1 {
		return result
	}
	for uid, a := range s.Accounts {
		v := a.State
		if v.ChargeRevision != 0 || v.UnknownCharges != 0 || v.DisableCause != "" {
			result[uid] = observation{a.CredentialPath, v.ChargeRevision, v.UnknownCharges, v.DisableCause}
		}
	}
	return result
}

func restoreObservations(tx *coordination.Tx, s *sharedState) (observations, error) {
	if s.Version != 1 {
		return nil, nil
	}
	raw, err := tx.Related(observationKey)
	if err != nil || len(raw) == 0 {
		return nil, err
	}
	return decodeObservations(raw, s)
}

func decodeObservations(raw []byte, s *sharedState) (observations, error) {
	if s.Version != 1 || len(raw) == 0 {
		return nil, nil
	}
	var saved observations
	if err := json.Unmarshal(raw, &saved); err != nil || saved == nil {
		return nil, errors.New("invalid pool observation state")
	}
	for _, obs := range saved {
		if obs.Unknown < 0 {
			return nil, errors.New("invalid unknown charge count")
		}
	}
	applyObservations(s, saved)
	return saved, nil
}

func applyObservations(s *sharedState, saved observations) {
	if s.Version != 1 {
		return
	}
	for uid, obs := range saved {
		a, ok := s.Accounts[uid]
		if !ok || a.CredentialPath != obs.Path {
			continue
		}
		if a.State.ChargeRevision <= obs.Revision {
			a.State.ChargeRevision = obs.Revision
			a.State.UnknownCharges = obs.Unknown
		}
		if a.State.Disabled && a.State.DisableCause == "" {
			a.State.DisableCause = obs.Cause
		}
		s.Accounts[uid] = a
	}
}

func commitRuntime(tx *coordination.Tx, s sharedState, raw []byte, before observations) error {
	after := snapshotObservations(s)
	if !maps.Equal(before, after) {
		data, err := json.Marshal(after)
		if err == nil {
			err = tx.WriteRelated(observationKey, data)
		}
		if err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	return tx.Commit(raw)
}
