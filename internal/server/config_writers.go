package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"workbuddy2api/internal/settings"
)

// ConfigPersistenceError is safe to call from overlap/readiness without taking
// configMu. An uncertain mounted write is sticky for this process lifetime.
func (h *Handler) ConfigPersistenceError() error { return h.configMu.PersistenceError() }

func writeConfigPersistenceError(w http.ResponseWriter, err error) {
	state := settings.NotCommitted
	if settings.IsUncertain(err) {
		state = settings.Uncertain
	}
	writeJSON(w, http.StatusInternalServerError, map[string]any{
		"error": err.Error(), "persistence_state": state, "code": "config_" + string(state),
		"recovery_required": state == settings.Uncertain,
	})
}

func (h *Handler) HasPendingConfig() bool {
	return h.configDrainedUIDs.len() > 0
}

// FlushPendingConfig is called by the owner before retirement, never readiness.
// A reservation failure keeps pending removals and must block the handoff.
func (h *Handler) FlushPendingConfig() error {
	h.configMu.Lock()
	defer h.configMu.Unlock()
	if h.configDrainedUIDs.len() == 0 {
		return nil
	}
	_, doc, err := h.readConfigDocumentLocked()
	if err != nil {
		return err
	}
	return h.commitConfigDocumentLocked(doc)
}

// All writers use this base under the same read/prepare/commit/publish lock.
func (h *Handler) readConfigDocumentLocked() ([]byte, settings.Document, error) {
	if h.cfg.ConfigPath == "" {
		return nil, nil, errors.New("config 路径未配置（内存模式不支持持久化）")
	}
	raw, doc, err := h.configMu.Read(h.cfg.ConfigPath)
	if err == nil {
		h.filterDrainedUIDsLocked(doc)
	}
	return raw, doc, err
}
func (h *Handler) commitConfigDocumentLocked(doc settings.Document) error {
	h.filterDrainedUIDsLocked(doc)
	raw, err := doc.Bytes()
	if err != nil {
		return err
	}
	commit := func() error {
		err := h.configMu.Commit(h.cfg.ConfigPath, raw, 0600)
		if settings.IsUncertain(err) && h.cfg.OnConfigPersistenceUncertain != nil {
			h.cfg.OnConfigPersistenceUncertain(err)
		}
		return err
	}
	if h.cfg.WithConfigWrite != nil {
		err = h.cfg.WithConfigWrite(commit)
	} else {
		err = commit()
	}
	if err == nil {
		h.configDrainedUIDs.clear()
	}
	return err
}

func (h *Handler) persistWatchConfig(cfg WatchConfig) error {
	h.configMu.Lock()
	defer h.configMu.Unlock()
	return h.persistWatchConfigLocked(cfg)
}

func (h *Handler) persistAndApplyWatchConfig(cfg WatchConfig) error {
	h.configMu.Lock()
	defer h.configMu.Unlock()
	if err := h.persistWatchConfigLocked(cfg); err != nil {
		return err
	}
	// Reconfigure never invokes configured/prepare while holding watcher.mu.
	// Keep persistence and publication serialized; read Status after returning.
	h.cfg.UIDWatcher.Reconfigure(cfg)
	return nil
}
func (h *Handler) persistWatchConfigLocked(cfg WatchConfig) error {
	_, doc, err := h.readConfigDocumentLocked()
	if err != nil {
		return err
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	var watch map[string]any
	if err := json.Unmarshal(raw, &watch); err != nil {
		return err
	}
	if watch["projects"] == nil {
		watch["projects"] = []any{}
	}
	if watch["groups"] == nil {
		watch["groups"] = []any{}
	}
	doc.Section("autoenroll")["watch"] = watch
	return h.commitConfigDocumentLocked(doc)
}

// Retain tombstones after a rejected/failed write. Every subsequent writer
// merges them both before preparation and at commit, so stale panel input
// cannot resurrect consumed UIDs. Owner retirement flushes these explicitly.
func (h *Handler) persistDrainedUIDs(uids []string) error {
	h.configMu.Lock()
	defer h.configMu.Unlock()
	if h.cfg.ConfigPath == "" || len(uids) == 0 {
		return nil
	}
	h.configDrainedUIDs.add(uids)
	_, doc, err := h.readConfigDocumentLocked()
	if err != nil {
		return err
	}
	return h.commitConfigDocumentLocked(doc)
}
func (h *Handler) filterDrainedUIDsLocked(doc settings.Document) {
	drained := h.configDrainedUIDs.snapshot()
	if len(drained) == 0 {
		return
	}
	sms, _ := doc["sms"].(map[string]any)
	if sms == nil {
		return
	}
	hz, _ := sms["haozhuma"].(map[string]any)
	if hz == nil {
		return
	}
	var current []string
	switch values := hz["uids"].(type) {
	case []any:
		for _, value := range values {
			if uid, ok := value.(string); ok {
				current = append(current, uid)
			}
		}
	case []string:
		current = values
	default:
		return
	}
	next := []string{}
	for _, uid := range current {
		if !drained[uid] {
			next = append(next, uid)
		}
	}
	hz["uids"] = next
}

func (h *Handler) promoteMixedRegionIfNeeded(loginRegion string) error {
	h.configMu.Lock()
	defer h.configMu.Unlock()
	configured := strings.ToLower(strings.TrimSpace(h.cfg.Region))
	if configured == "all" || configured == loginRegion {
		return nil
	}
	return h.promoteMixedRegionLocked()
}
func (h *Handler) promoteMixedRegion() error {
	h.configMu.Lock()
	defer h.configMu.Unlock()
	return h.promoteMixedRegionLocked()
}
func (h *Handler) promoteMixedRegionLocked() error {
	if strings.EqualFold(strings.TrimSpace(h.cfg.Region), "all") {
		return nil
	}
	if h.cfg.ConfigPath == "" {
		h.cfg.Region = "all"
		return nil
	}
	_, doc, err := h.readConfigDocumentLocked()
	if err != nil {
		return err
	}
	doc["region"] = "all"
	if err := h.commitConfigDocumentLocked(doc); err != nil {
		return err
	}
	h.cfg.Region = "all"
	return nil
}

// pendingUIDRemovals has one fact source. Control status reads do not wait for
// long configuration preparation or authority transactions.
type pendingUIDRemovals struct {
	mu   sync.RWMutex
	uids map[string]bool
}

func (p *pendingUIDRemovals) len() int { p.mu.RLock(); defer p.mu.RUnlock(); return len(p.uids) }
func (p *pendingUIDRemovals) add(uids []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.uids == nil {
		p.uids = map[string]bool{}
	}
	for _, uid := range uids {
		p.uids[uid] = true
	}
}
func (p *pendingUIDRemovals) clear() { p.mu.Lock(); p.uids = nil; p.mu.Unlock() }
func (p *pendingUIDRemovals) snapshot() map[string]bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make(map[string]bool, len(p.uids))
	for uid := range p.uids {
		out[uid] = true
	}
	return out
}
