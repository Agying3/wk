package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"workbuddy2api/internal/codeartsruntime"
	"workbuddy2api/internal/groups"
	"workbuddy2api/internal/handoff"
	"workbuddy2api/internal/lifecycle"
	"workbuddy2api/internal/pool"
)

type overlapRuntime struct {
	member                *lifecycle.Membership
	store                 deploymentStore
	owner                 atomic.Bool
	configPath            string
	configFromEnvironment bool         // immutable after startup; missing files were allowed by main
	fingerprint           atomic.Value // string, published only after a confirmed commit
	managementUncertain   atomic.Bool
	managementMu          sync.Mutex
	managementSequence    uint64
}

type deploymentStore interface {
	Update(context.Context, string, func(json.RawMessage) (json.RawMessage, error)) error
}
type overlapMembers struct {
	Version     int      `json:"version"`
	Fingerprint string   `json:"fingerprint"`
	Members     []string `json:"members"`
}

func migrateOwnerGroups(g *groups.Store, p *pool.Pool, owner bool) int {
	if !owner {
		return 0
	}
	var eligible []string
	for _, uid := range p.UIDs() {
		st, ok := p.Status(uid)
		if !ok || st.Deleting || len(st.PendingGroups) > 0 {
			continue
		}
		eligible = append(eligible, uid)
	}
	if p.SharedError() != nil {
		return 0
	}
	return g.MigrateUnregistered(eligible, func(uid string) string {
		if a := p.AuthByUID(uid); a != nil {
			return a.Region()
		}
		return ""
	})
}

func overlapFingerprint(cfg *Config) (string, error) {
	raw, err := json.Marshal(cfg)
	if err != nil {
		return "", err
	}
	var fields map[string]json.RawMessage
	if err = json.Unmarshal(raw, &fields); err != nil {
		return "", err
	}
	// The relay address and static assets differ by release. Every state path,
	// credential, salt, upstream and mutable behavior must otherwise agree.
	delete(fields, "listen")
	delete(fields, "frontend_dir")
	delete(fields, "pprof")
	// Protocol 1 hashed nested struct JSON in declaration order. Re-encoding
	// this object as a map sorts its keys and breaks existing members even
	// when every effective value agrees.
	if rawUpstream, ok := fields["upstream"]; ok {
		fields["upstream"], err = overlapUpstreamJSON(cfg, rawUpstream)
		if err != nil {
			return "", err
		}
	}
	for key, path := range map[string]string{"shared_auth_directory": cfg.AuthDir, "shared_state_directory": filepath.Dir(cfg.StateFile)} {
		identity, err := lifecycle.DirectoryIdentity(path)
		if err != nil {
			return "", err
		}
		fields[key], _ = json.Marshal(identity)
	}
	raw, err = json.Marshal(fields)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

func overlapUpstreamJSON(cfg *Config, raw json.RawMessage) (json.RawMessage, error) {
	// New process-local controls may use their release defaults during the
	// overlap. Any non-default override remains in the fingerprint.
	omit := map[string]bool{
		"conn_pool_per_credential": cfg.Upstream.ConnPoolPerCredential,
		"conn_pool_max_identities": cfg.Upstream.ConnPoolMaxIdentities == 512,
		"conn_pool_idle_seconds":   cfg.Upstream.ConnPoolIdleSeconds == 300,
		"restriction_hold_seconds": cfg.Upstream.RestrictionHoldSeconds == 1800,
	}
	legacyVersions := map[string]string{
		"client_version_cn": "5.9.3", "client_version_global": "5.9.4", "cli_version": "2.165.0",
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if _, err := decoder.Token(); err != nil {
		return nil, err
	}
	var out bytes.Buffer
	out.WriteByte('{')
	first := true
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return nil, err
		}
		key := token.(string)
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, err
		}
		if omit[key] {
			continue
		}
		if implicit, ok := cfg.overlapImplicitVersions[key]; ok {
			var current string
			if json.Unmarshal(value, &current) == nil && current == implicit {
				value, _ = json.Marshal(legacyVersions[key])
			}
		}
		if !first {
			out.WriteByte(',')
		}
		first = false
		name, _ := json.Marshal(key)
		out.Write(name)
		out.WriteByte(':')
		out.Write(value)
	}
	if _, err := decoder.Token(); err != nil {
		return nil, err
	}
	out.WriteByte('}')
	return out.Bytes(), nil
}

func (o *overlapRuntime) members(raw json.RawMessage) (overlapMembers, error) {
	s := overlapMembers{Version: 1}
	if len(raw) > 0 && string(raw) != "null" {
		if err := json.Unmarshal(raw, &s); err != nil {
			return s, err
		}
		if s.Version != 1 {
			return s, errors.New("incompatible overlap members")
		}
	}
	alive := s.Members[:0]
	for _, id := range s.Members {
		ok, err := o.member.Alive(id)
		if err != nil {
			return s, err
		}
		if ok {
			alive = append(alive, id)
		}
	}
	s.Members = alive
	return s, nil
}

func (o *overlapRuntime) register(ctx context.Context, cfg *Config) error {
	_, configErr := os.Stat(o.configPath)
	o.configFromEnvironment = os.IsNotExist(configErr)
	fp, err := overlapFingerprint(cfg)
	if err != nil {
		return err
	}
	err = o.store.Update(ctx, "deployment/members", func(raw json.RawMessage) (json.RawMessage, error) {
		s, err := o.members(raw)
		if err != nil {
			return nil, err
		}
		if len(s.Members) > 0 && s.Fingerprint != fp {
			return nil, errors.New("overlap configurations differ; reload the shared configuration before starting the candidate")
		}
		s.Fingerprint = fp
		for _, id := range s.Members {
			if id == o.member.ID {
				return json.Marshal(s)
			}
		}
		s.Members = append(s.Members, o.member.ID)
		return json.Marshal(s)
	})
	if err == nil {
		o.fingerprint.Store(fp)
	}
	return err
}

func (o *overlapRuntime) checkConfiguration() error {
	cfg, err := o.loadCurrentConfiguration()
	if err != nil {
		return err
	}
	fp, err := overlapFingerprint(cfg)
	if err != nil {
		return err
	}
	if fp != o.fingerprint.Load() {
		return errors.New("shared configuration changed after candidate initialization; restart candidate before promotion")
	}
	return nil
}

func (o *overlapRuntime) loadCurrentConfiguration() (*Config, error) {
	cfg, err := Load(o.configPath)
	if o.configFromEnvironment && os.IsNotExist(err) {
		return Load("")
	}
	return cfg, err
}

func (o *overlapRuntime) manage(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handoff.IsRelayPath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		if !o.owner.Load() {
			http.Error(w, "management belongs to the active owner", http.StatusServiceUnavailable)
			return
		}
		if r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions || r.URL.Path == "/admin/unlock" {
			next.ServeHTTP(w, r)
			return
		}
		o.managementMu.Lock()
		defer o.managementMu.Unlock()
		if r.Context().Err() != nil {
			w.Header().Set(managementCommitHeader, "not_started")
			http.Error(w, "management request canceled before admission", http.StatusRequestTimeout)
			return
		}
		o.managementSequence++
		marker := "pending/" + o.member.ID + "/" + strconv.FormatUint(o.managementSequence, 10)
		// A committed non-fingerprint fences candidate registration, including
		// older protocol-1 binaries. Unlike a row lock tied to a request context,
		// this survives cancellation, database timeouts and process failure.
		err := o.updateMembers(r.Context(), func(raw json.RawMessage) (json.RawMessage, error) {
			s, err := o.members(raw)
			if err != nil {
				return nil, err
			}
			if len(s.Members) > 1 {
				return nil, errors.New("management writes are paused during an overlapping upgrade")
			}
			if len(s.Members) != 1 || s.Members[0] != o.member.ID {
				return nil, errors.New("management membership is not authoritative")
			}
			s.Fingerprint = marker
			return json.Marshal(s)
		})
		if err != nil {
			// No business handler ran. A lost reservation reply can leave a fence;
			// clear only our marker, never a subsequent owner's state.
			if o.finishManagement(r.Context(), marker) != nil {
				o.managementUncertain.Store(true)
			}
			w.Header().Set(managementCommitHeader, "not_started")
			http.Error(w, "management writes unavailable during upgrade", http.StatusServiceUnavailable)
			return
		}
		response := newManagementResponse(w)
		resolved := false
		defer func() {
			if !resolved {
				o.managementUncertain.Store(true)
			}
		}()
		// The unique management reservation and mutex cover the entire handler.
		// Handoff recovery may use this scope to prove that prior receiver HTTP
		// work has drained; a copied context loses that proof when we return.
		quiescent, releaseQuiescence := codeartsruntime.BeginHandoffQuiescence(r.Context())
		defer releaseQuiescence()
		next.ServeHTTP(response, r.WithContext(quiescent))
		state := "committed"
		if err = o.finishManagement(r.Context(), marker); err != nil {
			// Commit errors may be ambiguous. Re-read and reconcile under a fresh,
			// bounded transaction before reporting success; never replay a handler.
			state = "reconciled"
			if err = o.finishManagement(r.Context(), marker); err != nil {
				state = "unknown"
				o.managementUncertain.Store(true)
				log.Print("management configuration commit unresolved; deployment remains fenced")
			}
		}
		resolved = state != "unknown"
		response.finish(state)
	})
}

const managementCommitHeader = "X-WorkBuddy-Management-Commit"

func (o *overlapRuntime) updateMembers(parent context.Context, fn func(json.RawMessage) (json.RawMessage, error)) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 10*time.Second)
	defer cancel()
	return o.store.Update(ctx, "deployment/members", fn)
}

func (o *overlapRuntime) finishManagement(parent context.Context, marker string) error {
	var fingerprint string
	err := o.updateMembers(parent, func(raw json.RawMessage) (json.RawMessage, error) {
		s, err := o.members(raw)
		if err != nil {
			return nil, err
		}
		cfg, err := o.loadCurrentConfiguration()
		if err != nil {
			return nil, err
		}
		fingerprint, err = overlapFingerprint(cfg)
		if err != nil {
			return nil, err
		}
		if s.Fingerprint == fingerprint {
			return raw, nil
		} // prior commit succeeded
		if s.Fingerprint != marker || len(s.Members) != 1 || s.Members[0] != o.member.ID {
			return nil, errors.New("management commit ownership changed")
		}
		s.Fingerprint = fingerprint
		return json.Marshal(s)
	})
	if err == nil {
		o.fingerprint.Store(fingerprint)
		o.managementUncertain.Store(false)
	}
	return err
}

// Small management replies are withheld until authority commit is known. Flush
// (playground SSE) and large exports stream normally and report the outcome in
// a declared trailer. Buffering is bounded and never replays a business action.
type managementResponse struct {
	out      http.ResponseWriter
	header   http.Header
	status   int
	body     bytes.Buffer
	streamed bool
}

func newManagementResponse(w http.ResponseWriter) *managementResponse {
	return &managementResponse{out: w, header: w.Header().Clone()}
}
func (w *managementResponse) Header() http.Header { return w.header }
func (w *managementResponse) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}
func (w *managementResponse) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if !w.streamed && w.body.Len()+len(b) <= 1<<20 {
		return w.body.Write(b)
	}
	w.startStream()
	return w.out.Write(b)
}
func (w *managementResponse) startStream() {
	if w.streamed {
		return
	}
	w.streamed = true
	for key, values := range w.header {
		w.out.Header()[key] = append([]string(nil), values...)
	}
	w.out.Header().Del("Content-Length")
	w.out.Header().Add("Trailer", managementCommitHeader)
	if w.status == 0 {
		w.status = http.StatusOK
	}
	w.out.WriteHeader(w.status)
	_, _ = w.out.Write(w.body.Bytes())
	w.body.Reset()
}
func (w *managementResponse) Flush() {
	w.startStream()
	if f, ok := w.out.(http.Flusher); ok {
		f.Flush()
	}
}
func (w *managementResponse) finish(state string) {
	if w.streamed {
		w.out.Header().Set(managementCommitHeader, state)
		return
	}
	if state == "unknown" {
		w.out.Header().Del("Content-Length")
		w.out.Header().Set(managementCommitHeader, state)
		http.Error(w.out, "management outcome unknown; do not replay the action; inspect state before retrying", http.StatusServiceUnavailable)
		return
	}
	for key, values := range w.header {
		w.out.Header()[key] = append([]string(nil), values...)
	}
	w.out.Header().Set(managementCommitHeader, state)
	if w.status == 0 {
		w.status = http.StatusOK
	}
	w.out.WriteHeader(w.status)
	_, _ = w.out.Write(w.body.Bytes())
}
