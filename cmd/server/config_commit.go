package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"strconv"
	"strings"
)

var errConfigurationUnconfirmed = errors.New("configuration persistence is unconfirmed; verify the durable document before handoff")

// A nil runtime is the historical serial mode. The settings store independently
// blocks further writes on disk faults in either mode. Do not call back into
// the handler here: the writer already holds its configuration lock.
func (o *overlapRuntime) notePersistenceFailure(_ error) {
	if o != nil {
		o.persistenceUncertain.Store(true)
		o.managementUncertain.Store(true)
	}
}

// reserveLocked installs a durable, protocol-1-compatible fence. fileMu protects
// the transition to/from an active reservation, not the whole HTTP request.
func (o *overlapRuntime) reserveLocked(ctx context.Context) (string, error) {
	if !o.owner.Load() || o.persistenceUncertain.Load() {
		return "", errConfigurationUnconfirmed
	}
	o.managementSequence++
	prefix := "pending/" + o.member.ID + "/"
	marker := prefix + strconv.FormatUint(o.managementSequence, 10)
	attempted := false
	err := o.updateMembers(ctx, func(raw json.RawMessage) (json.RawMessage, error) {
		s, err := o.members(raw)
		if err != nil {
			return nil, err
		}
		if len(s.Members) != 1 || s.Members[0] != o.member.ID {
			return nil, errors.New("management requires the sole active member")
		}
		if strings.HasPrefix(s.Fingerprint, "pending/") && !strings.HasPrefix(s.Fingerprint, prefix) {
			return nil, errors.New("foreign management reservation")
		}
		s.Fingerprint = marker
		attempted = true
		return json.Marshal(s)
	})
	if err != nil {
		// The reservation may have committed despite a lost reply. No handler
		// ran. Only reconcile our own marker, never replace a foreign one.
		if attempted && o.finishManagement(ctx, marker) != nil {
			o.managementUncertain.Store(true)
		}
		return "", err
	}
	return marker, nil
}

func (o *overlapRuntime) beginManagement(ctx context.Context) (string, error) {
	o.fileMu.Lock()
	defer o.fileMu.Unlock()
	marker, err := o.reserveLocked(ctx)
	if err == nil {
		o.activeReservation = marker
	}
	return marker, err
}

func (o *overlapRuntime) abandonReservation(marker string) {
	o.fileMu.Lock()
	defer o.fileMu.Unlock()
	if o.activeReservation == marker {
		o.activeReservation = ""
		o.managementUncertain.Store(true)
	}
}

func (o *overlapRuntime) endManagement(ctx context.Context, marker string) string {
	o.fileMu.Lock()
	defer o.fileMu.Unlock()
	if marker == "" || marker != o.activeReservation {
		o.managementUncertain.Store(true)
		return "unknown"
	}
	o.activeReservation = ""
	return o.reconcileLocked(ctx, marker)
}

func (o *overlapRuntime) reconcileLocked(ctx context.Context, marker string) string {
	if !o.persistenceUncertain.Load() {
		if o.finishManagement(ctx, marker) == nil {
			return "committed"
		}
		// Only the membership transaction is retried. Never repeat business I/O.
		if o.finishManagement(ctx, marker) == nil {
			return "reconciled"
		}
	}
	o.managementUncertain.Store(true)
	log.Print("management configuration commit unresolved; deployment remains fenced")
	return "unknown"
}

// withConfigWrite covers background writers such as consumed-UID removal and
// mixed-region promotion as well as management requests. The outer configMu
// serializes the document read/modify/write. fileMu prevents the deployment
// fingerprint being confirmed while a write is in progress. When HTTP already
// has a reservation, the write joins it without trying to re-enter managementMu.
func (o *overlapRuntime) withConfigWrite(write func() error) error {
	if o == nil {
		return write()
	}
	o.fileMu.Lock()
	defer o.fileMu.Unlock()
	if o.persistenceUncertain.Load() || !o.owner.Load() {
		return errConfigurationUnconfirmed
	}
	if o.activeReservation != "" {
		return write()
	}
	ctx := context.Background()
	marker, err := o.reserveLocked(ctx)
	if err != nil {
		return err
	}
	finished := false
	defer func() {
		if !finished {
			o.managementUncertain.Store(true)
		}
	}()
	err = write()
	o.reconcileLocked(ctx, marker)
	finished = true
	// Once the file was saved, local callbacks must publish its effective
	// settings even when the independent PG confirmation was inconclusive.
	return err
}
