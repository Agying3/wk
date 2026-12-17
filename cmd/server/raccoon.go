package main

import (
	"context"
	"errors"
	"log"
	"math"
	"net/http"
	"path/filepath"
	"sync"
	"time"
	"workbuddy2api/internal/codeartsruntime"
	"workbuddy2api/internal/collection"
	"workbuddy2api/internal/collectionservice"
	"workbuddy2api/internal/coordination"
	"workbuddy2api/internal/credentialstore"
	"workbuddy2api/internal/provider"
	rr "workbuddy2api/internal/raccoonruntime"
	"workbuddy2api/internal/reqproxy"
)

type RaccoonConfig struct {
	CollectBills       bool                 `json:"collect_bills,omitempty"`
	CollectClaim       bool                 `json:"collect_daily_claim,omitempty"`
	CheckSession       bool                 `json:"check_session,omitempty"`
	Rates              map[string][]float64 `json:"points_per_1k,omitempty"`
	Enabled            bool                 `json:"enabled"`
	CredentialBackend  string               `json:"credential_backend"`
	BackendIdentity    string               `json:"backend_identity"`
	PassDirectory      string               `json:"pass_directory,omitempty"`
	GNUPGHome          string               `json:"gnupg_home,omitempty"`
	MaxInFlight        int                  `json:"max_in_flight,omitempty"`
	CollectionInterval string               `json:"collection_interval,omitempty"`
	RenewBefore        string               `json:"renew_before,omitempty"`
	RecoveryInterval   string               `json:"recovery_interval,omitempty"`
}

func (c *RaccoonConfig) validate() error {
	if !c.Enabled {
		return nil
	}
	for name, rate := range c.Rates {
		m, err := provider.Parse("raccoon/" + name)
		if err != nil || m.Native != name || len(rate) != 3 {
			return errors.New("invalid raccoon.points_per_1k")
		}
		for _, v := range rate {
			if v < 0 || v > 1e9 || math.IsNaN(v) {
				return errors.New("invalid raccoon point rate")
			}
		}
	}
	if c.CollectionInterval != "" {
		d, e := time.ParseDuration(c.CollectionInterval)
		if e != nil || d < time.Minute || d > 24*time.Hour {
			return errors.New("invalid raccoon.collection_interval")
		}
	}
	if c.RenewBefore != "" && c.RenewBefore != "off" {
		d, err := time.ParseDuration(c.RenewBefore)
		if err != nil || d < time.Minute || d > 24*time.Hour {
			return errors.New("invalid raccoon.renew_before")
		}
	}
	if c.RecoveryInterval != "" && c.RecoveryInterval != "off" {
		d, err := time.ParseDuration(c.RecoveryInterval)
		if err != nil || d < time.Minute || d > 24*time.Hour {
			return errors.New("invalid raccoon.recovery_interval")
		}
	}
	shared := CodeArtsConfig{Enabled: true, CredentialBackend: c.CredentialBackend, BackendIdentity: c.BackendIdentity, PassDirectory: c.PassDirectory, GNUPGHome: c.GNUPGHome, MaxInFlight: c.MaxInFlight}
	if shared.validate() != nil {
		return errors.New("invalid raccoon secure backend or concurrency limit")
	}
	return nil
}
func openRaccoon(cfg *Config, shared *coordination.Store, manager *reqproxy.Manager) (*rr.Runtime, func(), error) {
	rt, closeChecked, err := openRaccoonChecked(cfg, shared, manager)
	return rt, func() { _ = closeChecked() }, err
}

func openRaccoonChecked(cfg *Config, shared *coordination.Store, manager *reqproxy.Manager) (*rr.Runtime, func() error, error) {
	noop := func() error { return nil }
	c := cfg.Raccoon
	if c == nil || !c.Enabled {
		return nil, noop, nil
	}
	if err := c.validate(); err != nil {
		return nil, noop, err
	}
	var secrets credentialstore.Store
	var err error
	if c.CredentialBackend == "pass" {
		secrets, err = credentialstore.NewPass(credentialstore.PassOptions{Identity: c.BackendIdentity, Directory: c.PassDirectory, GNUPGHome: c.GNUPGHome})
	} else {
		secrets, err = credentialstore.NewWindows(c.BackendIdentity)
	}
	if err != nil {
		return nil, noop, err
	}
	var store rr.Authority = shared
	closeStore := noop
	if shared == nil {
		path, e := filepath.Abs(filepath.Join(filepath.Dir(cfg.StateFile), "raccoon", "runtime.json"))
		if e != nil {
			return nil, noop, e
		}
		file, e := codeartsruntime.NewNamedFileAuthority(path, rr.StateKey)
		if e != nil {
			return nil, noop, e
		}
		store = file
		closeStore = file.Close
	}
	network := &standardCodeArtsTransport{manager: manager}
	interval, _ := time.ParseDuration(c.CollectionInterval)
	renewBefore, _ := time.ParseDuration(c.RenewBefore)
	if c.RenewBefore == "off" {
		renewBefore = -1
	}
	recovery, _ := time.ParseDuration(c.RecoveryInterval)
	if c.RecoveryInterval == "off" {
		recovery = -1
	}
	maxInFlight := c.MaxInFlight
	if maxInFlight == 0 {
		maxInFlight = cfg.Pool.MaxInFlight
	}
	rt := &rr.Runtime{CollectBills: c.CollectBills, CollectClaim: c.CollectClaim, CheckSession: c.CheckSession, Rates: c.Rates, BreakerThreshold: cfg.Pool.BreakerThreshold, BreakerCooldown: cfg.BreakerCooldownDur, BreakerMax: cfg.BreakerCooldownMaxD, BindingTTL: cfg.SessionTTL, BindingsDisabled: !cfg.SessionSticky.Enabled, BindingMaxEntries: cfg.SessionSticky.MaxEntries,
		IdlePerHour: cfg.Pool.IdleWeightPerHour, IdleMax: cfg.Pool.IdleWeightMax, Authority: store, Secrets: secrets, AutoInterval: interval, RenewBefore: renewBefore, RecoveryInterval: recovery, MaxInFlight: maxInFlight, Transport: func(ctx context.Context, id, purpose string) (*http.Client, error) {
			return network.accountClient(ctx, id, purpose, true)
		}}
	var once sync.Once
	var closeErr error
	return rt, func() error {
		once.Do(func() { network.Close(); closeErr = closeStore() })
		return closeErr
	}, nil
}
func runRaccoonRefresh(ctx context.Context, rt *rr.Runtime, manager *collection.Manager) {
	if rt == nil {
		return
	}
	if manager == nil {
		var err error
		manager, err = collectionservice.NewMaintenanceExecutor(rt, false)
		if err != nil {
			return
		}
		defer manager.Close()
	}
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			all, err := rt.List(ctx)
			if err != nil {
				continue
			}
			deferred := 0
			for _, a := range all {
				// Local credential maintenance is independent of online collection.
				// Retry even for disabled accounts and interrupted deletions.
				if len(a.PendingCleanup) != 0 {
					id := a.ID
					_, err := manager.EnqueueTask(ctx, collection.TaskRequest{UID: "raccoon/" + id, Kind: "cleanup", Timeout: 10 * time.Second, Run: func(work context.Context) error { return rt.RetryCleanup(work, id) }})
					if err != nil {
						deferred++
					}
				}
				if err := collectionservice.EnqueueRaccoon(ctx, rt, manager, a); err != nil {
					if ctx.Err() != nil {
						return
					}
					deferred++
				}
			}
			if deferred > 0 {
				log.Printf("[raccoon] scheduled collection deferred for %d accounts until next tick", deferred)
			}
		}
	}
}
