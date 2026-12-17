// Package collectionservice adapts account-scoped upstream APIs to the shared
// collection executor. No collector signs in, claims rewards, or creates chats.
package collectionservice

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"time"
	"weak"
	"workbuddy2api/internal/accountpolicy"
	rr "workbuddy2api/internal/raccoonruntime"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/collection"
	"workbuddy2api/internal/metricsstore"
	"workbuddy2api/internal/pool"
	"workbuddy2api/internal/upstream"
)

type Service struct {
	Manager  *collection.Manager
	Raccoon  *rr.Runtime
	Pool     *pool.Pool
	Upstream *upstream.Client
	Metrics  metricsstore.Backend
	// Shared with account import/delete: stale HTTP responses cannot recreate
	// deleted credential files or overwrite replacement accounts.
	AccountLock *sync.Mutex
	// Lineage entries retain only a digest and a weak account identity. They
	// never keep deleted credential objects alive or expose token-derived IDs.
	wbMu           sync.Mutex
	wbLineages     map[string]workBuddyLineage
	wbNext         uint64
	wbObservations uint32
}

func New(store collection.Store, p *pool.Pool, up *upstream.Client, metrics metricsstore.Backend, lock *sync.Mutex) (*Service, error) {
	return NewWithOptions(store, p, up, metrics, lock, false)
}

func NewWithOptions(store collection.Store, p *pool.Pool, up *upstream.Client, metrics metricsstore.Backend, lock *sync.Mutex, startPaused bool, runtimes ...*rr.Runtime) (*Service, error) {
	if lock == nil {
		lock = &sync.Mutex{}
	}
	s := &Service{Pool: p, Upstream: up, Metrics: metrics, AccountLock: lock}
	if len(runtimes) > 0 {
		s.Raccoon = runtimes[0]
	}
	m, err := collection.New(collection.Options{StartPaused: startPaused, Store: store, Run: s.run, Generation: s.generation, UIDs: func() []string {
		out := []string{}
		for _, st := range p.List() {
			out = append(out, st.UID)
		}
		return out
	}, Eligible: func(uid string, allow bool) bool {
		if id, ok := strings.CutPrefix(uid, "raccoon/"); ok {
			if s.Raccoon == nil {
				return false
			}
			ctx, stop := context.WithTimeout(context.Background(), 3*time.Second)
			defer stop()
			a, e := s.Raccoon.Get(ctx, id)
			return e == nil && !a.Deleted && (allow || a.Enabled)
		}
		return p.CollectionEligible(uid, allow)
	}})
	if err != nil {
		return nil, err
	}
	s.Manager = m
	return s, nil
}
func frozen(c auth.Credentials) *auth.Auth {
	return &auth.Auth{UID: c.UID, AccessToken: c.AccessToken, RefreshToken: c.RefreshToken, ExpiresAt: c.ExpiresAt, Domain: c.Domain, EnterpriseID: c.EnterpriseID, Nickname: c.Nickname, FilePath: c.FilePath, DeviceID: c.DeviceID, DeviceProfile: c.DeviceProfile, Authority: c.Authority}
}
func same(a, b auth.Credentials) bool {
	return a.UID == b.UID && a.EnterpriseID == b.EnterpriseID && a.Domain == b.Domain && a.AccessToken == b.AccessToken && a.RefreshToken == b.RefreshToken && a.ExpiresAt == b.ExpiresAt && a.Authority == b.Authority
}
func obsolete() error {
	return &collection.Failure{Kind: "superseded", Message: "账号已删除或凭证已更新，丢弃旧响应", Skip: true}
}
func marshal(v any) (json.RawMessage, error) { b, e := json.Marshal(v); return b, e }
func (s *Service) readAccount(ctx context.Context, a *auth.Auth, before auth.Credentials, fn func() error) error {
	if err := s.Manager.WaitRequest(ctx); err != nil {
		return err
	}
	// Rate limiting can outlive deletion or credential replacement.
	if !s.Pool.CollectionEligible(before.UID, collection.IncludesDisabled(ctx)) || !s.workBuddyCurrent(ctx, a, before) {
		return obsolete()
	}
	return fn()
}
func (s *Service) refresh(ctx context.Context, a *auth.Auth, rejectedToken string) error {
	before := a.Snapshot()
	a.Lock()
	defer a.Unlock()
	// A concurrent urgent recovery may already have replaced this token bundle.
	if current := a.Snapshot(); !same(before, current) {
		if !s.workBuddyCurrent(ctx, a, current) {
			return obsolete()
		}
		return nil
	}
	if !s.workBuddyCurrent(ctx, a, before) {
		return obsolete()
	}
	if rejectedToken != "" && before.AccessToken != rejectedToken {
		return nil
	}
	if rejectedToken == "" && !a.NeedsRefresh(accountpolicy.DefaultRenewBefore) {
		return nil
	}
	if before.RefreshToken == "" {
		return &collection.Failure{Kind: "credentials", Message: "缺少 refresh token"}
	}
	copy := frozen(before)
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := s.Manager.WaitRequest(ctx); err != nil {
		return err
	}
	if s.Pool.IsDisabled(before.UID) || !s.workBuddyCurrent(ctx, a, before) {
		return obsolete()
	}
	if err := s.Upstream.RefreshTokenContext(ctx, copy); err != nil {
		return classify(err)
	}
	s.AccountLock.Lock()
	defer s.AccountLock.Unlock()
	after := copy.Snapshot()
	if !s.applyWorkBuddyRefresh(ctx, a, before, after) {
		return obsolete()
	}
	if a.FilePath != "" {
		if err := a.SaveAtomic(); err != nil {
			return &collection.Failure{Kind: "persistence", Message: "凭证已更新，但授权文件保存失败"}
		}
	}
	return nil
}
func (s *Service) run(ctx context.Context, t collection.Target, previous collection.Snapshot) (json.RawMessage, error) {
	if id, ok := strings.CutPrefix(t.UID, "raccoon/"); ok {
		if s.Raccoon == nil {
			return nil, obsolete()
		}
		a, err := s.Raccoon.Get(ctx, id)
		if err != nil {
			return nil, obsolete()
		}
		if expected := collection.Generation(ctx); expected != "" && expected != raccoonGeneration(a) {
			return nil, obsolete()
		}

		if collection.Scheduled(ctx) {
			settings := s.Manager.Settings()
			now := time.Now()
			checked := *a
			if collection.Attempt(ctx) > 1 {
				checked.ResourceAttempts = map[string]int64{t.Resource: 0}
			}
			if !raccoonResourceDue(s.Raccoon, settings, &checked, t.Resource, now) {
				return nil, &collection.Failure{Kind: "not_due", Message: "自动采集已暂停或资源无需刷新", Skip: true}
			}
		}
		read, e := s.Raccoon.RefreshQueued(ctx, a, t.Resource, collection.IncludesDisabled(ctx), s.Manager.WaitRequest)
		if read.SuccessorRef != "" {
			collection.ConfirmRotation(ctx, fmt.Sprintf("%s/%d", read.SuccessorRef, read.SuccessorVersion))
		}
		if e != nil {
			f := rr.Failure(e)
			return nil, &collection.Failure{Kind: f.Code, Message: f.Code, Retryable: read.Ordinary && (f.Code == "account_busy" || f.Code == "raccoon_network_error" || f.Code == "raccoon_upstream_error" || f.Code == "proxy_unavailable")}
		}
		a, e = s.Raccoon.Get(ctx, id)
		if e != nil {
			return nil, obsolete()
		}
		switch t.Resource {
		case "tasks":
			return marshal(a.Claim)
		case "usage":
			return marshal(map[string]any{"pages": 1, "records": len(a.Bills), "items": a.Bills, "updated_at": a.BillsAt})
		case "models":
			return marshal(a.Models)
		case "balance":
			return marshal(map[string]any{"available_points": a.Balance, "updated_at": a.BalanceAt})
		default:
			return marshal(map[string]any{"expires_at": a.Expires, "verified": !a.AuthFailed})
		}
	}
	a := s.Pool.AuthByUID(t.UID)
	if a == nil {
		return nil, obsolete()
	}
	initial := a.Snapshot()
	expected := collection.Generation(ctx)
	if expected == "" {
		expected = s.workBuddyGeneration(t.UID)
	}
	ctx = context.WithValue(ctx, workBuddyLineageKey{}, expected)
	if !s.workBuddyCurrent(ctx, a, initial) {
		return nil, obsolete()
	}
	data, err := s.runOnce(ctx, t, previous)
	var f *collection.Failure
	if errors.As(err, &f) && f.Kind == "unauthorized" && !s.Pool.IsDisabled(t.UID) {
		if recovery := s.refresh(ctx, a, initial.AccessToken); recovery != nil {
			return nil, recovery
		}
		return s.runOnce(ctx, t, previous)
	}
	return data, err
}
func (s *Service) runOnce(ctx context.Context, t collection.Target, previous collection.Snapshot) (json.RawMessage, error) {
	a := s.Pool.AuthByUID(t.UID)
	if a == nil || !s.workBuddyCurrent(ctx, a, a.Snapshot()) {
		return nil, obsolete()
	}
	if t.Resource == "credential" {
		if !s.Pool.IsDisabled(t.UID) && a.NeedsRefresh(accountpolicy.DefaultRenewBefore) {
			if err := s.refresh(ctx, a, ""); err != nil {
				return nil, err
			}
		}
		c := a.Snapshot()
		if !s.workBuddyCurrent(ctx, a, c) {
			return nil, obsolete()
		}
		return marshal(map[string]any{"expires_at": c.ExpiresAt, "has_access_token": c.AccessToken != "", "has_refresh_token": c.RefreshToken != "", "expired": c.ExpiresAt > 0 && c.ExpiresAt <= time.Now().Unix(), "inspection_only": s.Pool.IsDisabled(t.UID)})
	}
	if t.Resource == "tasks" && a.Region() == auth.RegionGlobal {
		return nil, &collection.Failure{Kind: "unsupported", Message: "海外版无此成长任务体系", Skip: true}
	}
	if a.NeedsRefresh(accountpolicy.DefaultRenewBefore) && !s.Pool.IsDisabled(t.UID) {
		if err := s.refresh(ctx, a, ""); err != nil {
			return nil, err
		}
	}
	initial := a.Snapshot()
	if initial.AccessToken == "" {
		return nil, &collection.Failure{Kind: "credentials", Message: "缺少 access token"}
	}
	copy := frozen(initial)
	var value any
	var err error
	switch t.Resource {
	case "balance":
		read, ok := s.Pool.BeginBalance(a)
		if !ok {
			return nil, &collection.Failure{Kind: "account_busy", Message: "账号正在结算，请稍后重试", Retryable: true}
		}
		var v upstream.ResourceUsage
		err = s.readAccount(ctx, a, initial, func() error { var e error; v, e = s.Upstream.UserResourceDetailsContext(ctx, copy); return e })
		value = v
		if err == nil {
			a.Lock()
			s.AccountLock.Lock()
			if !s.workBuddyCurrent(ctx, a, initial) {
				err = obsolete()
			} else {
				if !s.Pool.CommitBalance(read, pool.CreditDetail{Remaining: v.Remaining, CapacitySize: v.CapacitySize, CapacityRemain: v.CapacityRemain, CapacityUsed: v.CapacityUsed, CycleCapacitySize: v.CycleCapacitySize, CycleCapacityRemain: v.CycleCapacityRemain, CycleCapacityUsed: v.CycleCapacityUsed}) {
					err = &collection.Failure{Kind: "account_busy", Message: "余额采集与消费重叠，请重新采集", Retryable: true}
				}
			}
			s.AccountLock.Unlock()
			a.Unlock()
		}
	case "models":
		err = s.readAccount(ctx, a, initial, func() error {
			var v []upstream.ModelInfo
			var e error
			v, e = s.Upstream.FetchModelsContext(ctx, copy)
			value = v
			return e
		})
	case "tasks":
		err = s.readAccount(ctx, a, initial, func() error {
			var v []upstream.Task
			var e error
			v, e = s.Upstream.ListTasksContext(ctx, copy)
			value = v
			return e
		})
	case "usage":
		value, err = s.usage(ctx, a, copy, initial, previous)
	default:
		return nil, &collection.Failure{Kind: "unsupported", Message: "不支持的资源"}
	}
	if err != nil {
		return nil, classify(err)
	}
	if !s.workBuddyCurrent(ctx, a, initial) {
		return nil, obsolete()
	}
	return marshal(value)
}

type usageResult struct {
	Watermark int64 `json:"watermark"`
	From      int64 `json:"from"`
	Pages     int   `json:"pages"`
	Records   int   `json:"records"`
}

func (s *Service) usage(ctx context.Context, a, copy *auth.Auth, c auth.Credentials, prev collection.Snapshot) (usageResult, error) {
	if s.Metrics == nil {
		return usageResult{}, &collection.Failure{Kind: "storage", Message: "请求账单存储不可用"}
	}
	var old usageResult
	_ = json.Unmarshal(prev.Data, &old)
	end := time.Now()
	start := end.Add(-48 * time.Hour)
	// Overlap absorbs delayed billing and clock skew; watermark advances only
	// after every page was read and reconciled successfully.
	if old.Watermark > 0 {
		candidate := time.Unix(old.Watermark, 0).Add(-2 * time.Hour)
		if candidate.After(start) {
			start = candidate
		}
	}
	out := usageResult{Watermark: end.Unix(), From: start.Unix()}
	seen := map[string]bool{}
	for page := 1; page <= 500; page++ {
		var rows []upstream.RequestUsage
		var total int
		err := s.readAccount(ctx, a, c, func() error {
			var e error
			rows, total, e = s.Upstream.UserRequestUsageContext(ctx, copy, start, end, page, 200)
			return e
		})
		if err != nil {
			return out, err
		}
		out.Pages = page
		if !s.workBuddyCurrent(ctx, a, c) {
			return out, obsolete()
		}
		newRows := 0
		for _, r := range rows {
			if r.RequestID == "" || seen[r.RequestID] {
				continue
			}
			seen[r.RequestID] = true
			newRows++
			if err = s.Metrics.ReconcileRequestCredit(r.RequestID, r.Credit); err != nil {
				return out, &collection.Failure{Kind: "storage", Message: "账单写入失败，未推进水位"}
			}
			out.Records++
		}
		if page*200 >= total && len(rows) < 200 || total > 0 && page*200 >= total {
			return out, nil
		}
		if len(rows) == 0 || newRows == 0 {
			return out, &collection.Failure{Kind: "pagination", Message: "上游分页未前进，未推进水位"}
		}
	}
	return out, &collection.Failure{Kind: "pagination", Message: "分页超过安全上限 500 页，未推进水位"}
}
func classify(err error) error {
	var f *collection.Failure
	if errors.As(err, &f) {
		return f
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return &collection.Failure{Kind: "timeout", Message: "上游查询超时", Retryable: !errors.Is(err, context.Canceled)}
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return &collection.Failure{Kind: "network", Message: "上游连接提前关闭", Retryable: true}
	}
	var ue *upstream.Error
	if errors.As(err, &ue) {
		kind := ue.Kind.String()
		msg := fmt.Sprintf("上游 %s（HTTP %d）", kind, ue.Status)
		retry := ue.Kind == upstream.ErrSoftRate || ue.Kind == upstream.ErrServer || ue.Kind == upstream.ErrNotFound
		switch ue.Kind {
		case upstream.ErrUnauthorized:
			msg = "上游鉴权失败，请采集凭证或重新授权"
		case upstream.ErrSessionDead, upstream.ErrAccountDisabled:
			msg = "上游明确拒绝账号或登录会话，请重新授权/检查账号"
		}
		return &collection.Failure{Kind: kind, Message: msg, Retryable: retry, After: ue.RetryAfter}
	}
	var ne net.Error
	if errors.As(err, &ne) {
		return &collection.Failure{Kind: "network", Message: "上游网络连接失败", Retryable: true}
	}
	if errors.Is(err, upstream.ErrNoProxyNode) {
		return &collection.Failure{Kind: "proxy", Message: "没有可用请求代理", Retryable: true}
	}
	// Raw upstream bodies may contain sensitive fields. Persist only categories.
	return &collection.Failure{Kind: "invalid_response", Message: "上游响应无效或读取失败"}
}

func raccoonGeneration(a *rr.Account) string { return fmt.Sprintf("%s/%d", a.Ref, a.Version) }
func (s *Service) generation(uid string) string {
	id, ok := strings.CutPrefix(uid, "raccoon/")
	if !ok {
		return s.workBuddyGeneration(uid)
	}
	if s.Raccoon == nil {
		return ""
	}
	ctx, stop := context.WithTimeout(context.Background(), 3*time.Second)
	defer stop()
	a, err := s.Raccoon.Get(ctx, id)
	if err != nil {
		return "missing"
	}
	return raccoonGeneration(a)
}

type workBuddyLineageKey struct{}
type workBuddyLineage struct {
	account weak.Pointer[auth.Auth]
	digest  [sha256.Size]byte
	id      string
}

func workBuddyDigest(c auth.Credentials) [sha256.Size]byte {
	// Match auth.credentialDigest: device/label persistence may normalize local
	// metadata during an ordinary save without installing another grant.
	raw, _ := json.Marshal([]any{c.UID, c.EnterpriseID, c.Domain, c.AccessToken, c.RefreshToken, c.ExpiresAt, c.Authority})
	return sha256.Sum256(raw)
}

// wbMu is held only for short local observation/CAS sections. It is never
// held around pacing, upstream I/O, account-file saves or AccountLock waits.
func (s *Service) workBuddyLineageLocked(a *auth.Auth, c auth.Credentials) workBuddyLineage {
	if s.wbLineages == nil {
		s.wbLineages = map[string]workBuddyLineage{}
	}
	digest := workBuddyDigest(c)
	entry := s.wbLineages[c.UID]
	if entry.account.Value() != a || entry.digest != digest {
		s.wbNext++
		entry = workBuddyLineage{account: weak.Make(a), digest: digest, id: fmt.Sprintf("workbuddy/%d", s.wbNext)}
		s.wbLineages[c.UID] = entry
	}
	return entry
}

func (s *Service) workBuddyGeneration(uid string) string {
	if s.Pool == nil {
		return ""
	}
	// A shared pool lookup is a PostgreSQL transaction. Sweep all weak
	// identities from one list, never one transaction per remembered account.
	s.wbMu.Lock()
	s.wbObservations++
	sweep, seen := s.wbObservations%128 == 0 && len(s.wbLineages) > 0, s.wbNext
	s.wbMu.Unlock()
	if sweep {
		live := make(map[string]bool)
		for _, st := range s.Pool.List() {
			live[st.UID] = true
		}
		if s.Pool.SharedError() == nil {
			s.wbMu.Lock()
			if s.wbNext == seen {
				for key, entry := range s.wbLineages {
					if entry.account.Value() == nil || !live[key] {
						delete(s.wbLineages, key)
					}
				}
			}
			s.wbMu.Unlock()
		}
	}
	a := s.Pool.AuthByUID(uid)
	s.wbMu.Lock()
	defer s.wbMu.Unlock()
	if a == nil {
		delete(s.wbLineages, uid)
		return "workbuddy/missing"
	}
	return s.workBuddyLineageLocked(a, a.Snapshot()).id
}

func workBuddyExpected(ctx context.Context) string {
	if expected, _ := ctx.Value(workBuddyLineageKey{}).(string); expected != "" {
		return expected
	}
	return collection.Generation(ctx)
}

func (s *Service) workBuddyCurrent(ctx context.Context, a *auth.Auth, before auth.Credentials) bool {
	if s.Pool == nil {
		return false
	}
	if s.Pool.AuthByUID(before.UID) != a {
		return false
	}
	s.wbMu.Lock()
	defer s.wbMu.Unlock()
	current := a.Snapshot()
	entry := s.workBuddyLineageLocked(a, current)
	expected := workBuddyExpected(ctx)
	return (expected == "" || expected == entry.id) && same(current, before)
}

func (s *Service) applyWorkBuddyRefresh(ctx context.Context, a *auth.Auth, before, after auth.Credentials) bool {
	if s.Pool.AuthByUID(before.UID) != a {
		return false
	}
	s.wbMu.Lock()
	defer s.wbMu.Unlock()
	current := a.Snapshot()
	entry := s.workBuddyLineageLocked(a, current)
	if expected := workBuddyExpected(ctx); expected != "" && expected != entry.id {
		return false
	}
	if !same(current, before) || !a.ApplyRefreshIfCurrent(before, after) {
		return false
	}
	// This operation owns this transition. Keep its lineage for the final
	// receipt and for sibling resources already queued under the same grant.
	entry.digest = workBuddyDigest(after)
	s.wbLineages[before.UID] = entry
	return true
}
