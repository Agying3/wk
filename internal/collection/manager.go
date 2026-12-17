package collection

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"workbuddy2api/internal/lifecycle"
)

const historyLimit = 100

type work struct {
	key         string
	task        *taskWork
	upgradeDone func()
	target      Target
	subscribers map[string]*Item
	running     bool
	scheduled   bool
	generation  string
	manual      bool
	allow       bool
	version     uint64
	previous    *work
	finished    bool
}
type Manager struct {
	mu           sync.Mutex
	opt          Options
	settings     Settings
	jobs         map[string]*Job
	snapshots    map[string]Snapshot
	works        map[string]*work
	versions     map[string]uint64
	queue        []*work
	running      int
	accounts     map[string]bool
	wake         chan struct{}
	ctx          context.Context
	cancel       context.CancelFunc
	wg           sync.WaitGroup
	closed       bool
	active       bool
	storageError string
	rateMu       sync.Mutex
	nextRequest  time.Time
}

func New(opt Options) (*Manager, error) {
	if opt.Store == nil || opt.Run == nil {
		return nil, fmt.Errorf("采集需要持久化存储和采集器")
	}
	ctx, cancel := context.WithCancel(context.Background())
	m := &Manager{opt: opt, settings: DefaultSettings(), jobs: map[string]*Job{}, snapshots: map[string]Snapshot{}, works: map[string]*work{}, versions: map[string]uint64{}, accounts: map[string]bool{}, wake: make(chan struct{}, 1), ctx: ctx, cancel: cancel}
	if err := m.loadLocked(!opt.StartPaused); err != nil {
		cancel()
		return nil, err
	}
	if !opt.StartPaused {
		m.active = true
		m.wg.Add(1)
		go m.loop()
	}
	return m, nil
}

// ActivateBackground reloads the previous owner's final state before recovering
// unfinished work. Merely constructing a relay never interrupts live jobs.
func (m *Manager) ActivateBackground() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return fmt.Errorf("采集器已停止")
	}
	if m.active {
		return nil
	}
	if err := m.loadLocked(true); err != nil {
		return err
	}
	m.active = true
	m.wg.Add(1)
	go m.loop()
	return nil
}

func (m *Manager) loadLocked(recover bool) error {
	records, err := m.opt.Store.CollectionLoad()
	if err != nil {
		return err
	}
	m.settings = DefaultSettings()
	m.jobs = map[string]*Job{}
	m.snapshots = map[string]Snapshot{}
	changed := map[string][]byte{}
	for key, raw := range records {
		switch {
		case key == "settings":
			if json.Unmarshal(raw, &m.settings) != nil || m.settings.Validate() != nil {
				return fmt.Errorf("invalid persisted collection settings")
			}
		case strings.HasPrefix(key, "job/"):
			var j Job
			if err = json.Unmarshal(raw, &j); err != nil {
				return err
			}
			m.jobs[j.ID] = &j
		case strings.HasPrefix(key, "snapshot/"):
			var s Snapshot
			if err = json.Unmarshal(raw, &s); err != nil {
				return err
			}
			m.snapshots[s.Target.key()] = s
		}
	}
	for key, raw := range records {
		if strings.HasPrefix(key, "item/") {
			var i Item
			if err = json.Unmarshal(raw, &i); err != nil {
				return err
			}
			id := strings.Split(key, "/")[1]
			if j := m.jobs[id]; j != nil {
				j.Items = append(j.Items, &i)
			}
		}
	}
	if !recover {
		return nil
	}
	for _, j := range m.jobs {
		if j.Status == "queued" || j.Status == "running" || j.Status == "cancelling" {
			for _, i := range j.Items {
				if !terminal(i.Status) {
					i.Status = "interrupted"
					i.Error = "服务重启，未自动重放"
					i.FinishedAt = time.Now().Unix()
					changed[itemKey(j.ID, i.Target)] = encode(i)
				}
			}
			m.count(j)
			j.Status = "interrupted"
			j.FinishedAt = time.Now().Unix()
			changed["job/"+j.ID] = jobJSON(j)
		}
	}
	for k, s := range m.snapshots {
		if s.State == "queued" || s.State == "running" || s.State == "backoff" {
			s.State = "interrupted"
			s.Error = "上次采集被服务重启中断"
			s.NextRetryAt = 0
			m.snapshots[k] = s
			changed["snapshot/"+k] = encode(s)
		}
	}
	if len(changed) > 0 {
		if err = m.opt.Store.CollectionSave(changed, nil); err != nil {
			return err
		}
	}
	return nil
}
func encode(v any) []byte                { b, _ := json.Marshal(v); return b }
func jobJSON(j *Job) []byte              { c := *j; c.Items = nil; return encode(c) }
func itemKey(id string, t Target) string { return "item/" + id + "/" + t.key() }
func terminal(s string) bool {
	return s == "success" || s == "failed" || s == "skipped" || s == "cancelled" || s == "interrupted"
}
func (m *Manager) poke() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}
func (m *Manager) save(rows map[string][]byte, deletes []string) error {
	if !m.active {
		return fmt.Errorf("采集后台尚未接管")
	}
	err := m.opt.Store.CollectionSave(rows, deletes)
	if err != nil {
		m.storageError = "采集记录写入失败，请检查数据库"
		return fmt.Errorf("%s", m.storageError)
	} else {
		m.storageError = ""
	}
	return err
}
func (m *Manager) count(j *Job) {
	j.Total = len(j.Items)
	j.Done = 0
	j.Running = 0
	j.Success = 0
	j.Failed = 0
	j.Skipped = 0
	j.Cancelled = 0
	for _, i := range j.Items {
		switch i.Status {
		case "success":
			j.Success++
		case "failed", "interrupted":
			j.Failed++
		case "skipped":
			j.Skipped++
		case "cancelled":
			j.Cancelled++
		case "running", "backoff":
			j.Running++
		}
		if terminal(i.Status) {
			j.Done++
		}
	}
	if j.Done == j.Total {
		if j.Status == "cancelling" {
			j.Status = "cancelled"
		} else if j.Failed > 0 {
			j.Status = "failed"
		} else {
			j.Status = "completed"
		}
		j.FinishedAt = time.Now().Unix()
	} else if j.Running > 0 {
		if j.Status != "cancelling" {
			j.Status = "running"
		}
	}
}

// submitReadyLocked checks admission against the current queue and lifecycle.
// Callers must hold m.mu, including after any external account callbacks.
func (m *Manager) submitReadyLocked() error {
	if m.closed {
		return fmt.Errorf("采集器已停止")
	}
	if !m.active {
		return fmt.Errorf("采集后台尚未接管")
	}
	if len(m.works) > 10000 {
		return fmt.Errorf("采集队列已满")
	}
	active := 0
	for _, j := range m.jobs {
		if !terminalJob(j.Status) && (len(j.Items) == 0 || !strings.HasPrefix(j.Items[0].Resource, "task:")) {
			active++
		}
	}
	if active >= 20 {
		return fmt.Errorf("最多允许 20 个进行中的采集任务")
	}
	return nil
}

func (m *Manager) Submit(req Request) (Job, error) {
	return m.SubmitContext(context.Background(), req)
}

// SubmitContext registers child resource work without readmitting its tracked parent.
func (m *Manager) SubmitContext(ctx context.Context, req Request) (Job, error) {
	if err := ctx.Err(); err != nil {
		return Job{}, err
	}
	done, admitted := taskAdmission(ctx)
	if !admitted {
		return Job{}, fmt.Errorf("服务正在排空")
	}
	defer done()
	m.mu.Lock()
	err := m.submitReadyLocked()
	m.mu.Unlock()
	if err != nil {
		return Job{}, err
	}
	// Account callbacks can acquire the shared PostgreSQL pool lock. Keep them
	// outside m.mu so snapshot readers, cancellation and shutdown can proceed.
	if req.Source == "" {
		req.Source = "manual"
	}
	targets := req.Targets
	if targets == nil {
		if len(req.UIDs) == 0 && m.opt.UIDs != nil {
			req.UIDs = m.opt.UIDs()
		}
		for _, uid := range req.UIDs {
			for _, r := range req.Resources {
				targets = append(targets, Target{uid, r})
			}
		}
	}
	if len(targets) == 0 || len(targets) > 10000 {
		return Job{}, fmt.Errorf("请选择账号和资源，每次最多 10000 项")
	}
	seen := map[string]bool{}
	unique := []Target{}
	for _, t := range targets {
		valid := false
		for _, r := range Resources {
			if t.Resource == r {
				valid = true
			}
		}
		uid := t.UID
		if strings.HasPrefix(uid, "raccoon/rc_") {
			uid = strings.TrimPrefix(uid, "raccoon/")
			valid = valid && (t.Resource == "models" || t.Resource == "balance" || t.Resource == "credential" || t.Resource == "usage" || t.Resource == "tasks")
		}
		if !valid || uid == "" || strings.ContainsAny(uid, "/\\\x00") {
			return Job{}, fmt.Errorf("无效账号或资源")
		}
		if !seen[t.key()] {
			unique = append(unique, t)
			seen[t.key()] = true
		}
	}
	generations := map[string]string{}
	if m.opt.Generation != nil {
		for _, t := range unique {
			if _, ok := generations[t.UID]; !ok {
				generations[t.UID] = m.opt.Generation(t.UID)
			}
		}
	}
	eligible := map[string]bool{}
	if m.opt.Eligible != nil {
		for _, t := range unique {
			if _, checked := eligible[t.UID]; !checked {
				eligible[t.UID] = m.opt.Eligible(t.UID, req.IncludeDisabled)
			}
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	// Preparation is not a reservation: another submit, cancellation or Close
	// may have changed the queue while callbacks were running.
	if err := m.submitReadyLocked(); err != nil {
		return Job{}, err
	}
	additional := 0
	for _, t := range unique {
		w := m.works[resourceKey(t, req.IncludeDisabled, req.Source)]
		if w == nil || w.version != m.versions[t.key()] || w.generation != generations[t.UID] {
			additional++
		}
	}
	if len(m.queue)+m.running+additional > 10000 {
		return Job{}, fmt.Errorf("采集队列已满，请稍后重试")
	}
	buf := make([]byte, 12)
	if _, err := rand.Read(buf); err != nil {
		return Job{}, err
	}
	j := &Job{ID: hex.EncodeToString(buf), Source: req.Source, Status: "queued", CreatedAt: time.Now().Unix(), IncludeDisabled: req.IncludeDisabled}
	rows := map[string][]byte{}
	for _, t := range unique {
		i := &Item{Target: t, Status: "queued"}
		j.Items = append(j.Items, i)
		if m.opt.Eligible != nil && !eligible[t.UID] {
			i.Status = "skipped"
			i.Error = "账号不存在、已禁用或不适用"
			i.FinishedAt = time.Now().Unix()
		}
		rows[itemKey(j.ID, t)] = encode(i)
	}
	m.count(j)
	rows["job/"+j.ID] = jobJSON(j)
	if err := m.save(rows, nil); err != nil {
		return Job{}, err
	}
	m.jobs[j.ID] = j
	for _, i := range j.Items {
		if terminal(i.Status) {
			continue
		}
		key := i.Target.key()
		workKey := resourceKey(i.Target, req.IncludeDisabled, req.Source)
		w := m.works[workKey]
		if w == nil || w.version != m.versions[key] || w.generation != generations[i.Target.UID] {
			previous := w
			w = &work{key: workKey, upgradeDone: lifecycle.Default.Track(), previous: previous, target: i.Target, subscribers: map[string]*Item{}, manual: req.Source == "manual", scheduled: req.Source == "scheduled" || req.Source == "startup", allow: req.IncludeDisabled, version: m.versions[key], generation: generations[i.Target.UID]}
			m.works[workKey] = w
			m.queue = append(m.queue, w)
		}
		w.subscribers[j.ID] = i

		if w.running {
			i.Status = "running"
		}
		s := m.snapshots[key]
		s.Target = i.Target
		if !w.running {
			s.State = "queued"
		}
		m.snapshots[key] = s
	}
	m.count(j)
	updates := map[string][]byte{"job/" + j.ID: jobJSON(j)}
	for _, i := range j.Items {
		updates[itemKey(j.ID, i.Target)] = encode(i)
		if s, ok := m.snapshots[i.Target.key()]; ok {
			updates["snapshot/"+i.Target.key()] = encode(s)
		}
	}
	_ = m.save(updates, nil)
	m.prune()
	m.poke()
	return cloneJob(j, false), nil
}
func terminalJob(s string) bool { return s != "queued" && s != "running" && s != "cancelling" }
func (m *Manager) prune() {
	jobs := m.list()
	rows := map[string][]byte{}
	del := []string{}
	for n, j := range jobs {
		if n < historyLimit || !terminalJob(j.Status) {
			continue
		}
		del = append(del, "job/"+j.ID)
		for _, i := range m.jobs[j.ID].Items {
			del = append(del, itemKey(j.ID, i.Target))
		}
		delete(m.jobs, j.ID)
	}
	if len(del) > 0 {
		_ = m.save(rows, del)
	}
}
func cloneJob(j *Job, detail bool) Job {
	c := *j
	c.Items = nil
	if detail {
		for _, i := range j.Items {
			v := *i
			c.Items = append(c.Items, &v)
		}
	}
	return c
}
func (m *Manager) list() []Job {
	out := []Job{}
	for _, j := range m.jobs {
		out = append(out, cloneJob(j, false))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt == out[j].CreatedAt {
			return out[i].ID > out[j].ID
		}
		return out[i].CreatedAt > out[j].CreatedAt
	})
	return out
}
func (m *Manager) List() ([]Job, string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.refreshRelayLocked()
	return m.list(), m.storageError
}
func (m *Manager) Job(id string) (Job, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.refreshRelayLocked()
	j, ok := m.jobs[id]
	if !ok {
		return Job{}, false
	}
	return cloneJob(j, true), true
}
func (m *Manager) Snapshot(uid, r string) Snapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.refreshRelayLocked()
	s := m.snapshotLocked(uid, r, time.Now().Unix())
	s.Data = append(json.RawMessage(nil), s.Data...)
	return s
}

// SnapshotMetadata refreshes a relay once per list. Do not expose the
// collection payload or its backing storage to the status endpoint.
func (m *Manager) SnapshotMetadata(uids []string, resource string) map[string]Snapshot {
	out := make(map[string]Snapshot, len(uids))
	if len(uids) == 0 {
		return out
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.refreshRelayLocked()
	now := time.Now().Unix()
	for _, uid := range uids {
		s := m.snapshotLocked(uid, resource, now)
		s.Data = nil
		out[uid] = s
	}
	return out
}

func (m *Manager) snapshotLocked(uid, r string, now int64) Snapshot {
	s := m.snapshots[(Target{uid, r}).key()]
	s.Target = Target{uid, r}
	if s.State == "" {
		s.State = "unknown"
	}
	s.Stale = s.Invalidated || s.LastSuccess == 0 || now-s.LastSuccess >= int64(m.settings.Intervals[r])
	return s
}

// SnapshotData reads a resource for a list in one relay refresh. Returned
// buffers are independent of later writes and can be decoded outside the lock.
func (m *Manager) SnapshotData(uids []string, resource string) map[string]json.RawMessage {
	data := make(map[string]json.RawMessage, len(uids))
	if len(uids) == 0 {
		return data
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.refreshRelayLocked()
	for _, uid := range uids {
		if s, ok := m.snapshots[(Target{uid, resource}).key()]; ok {
			data[uid] = append(json.RawMessage(nil), s.Data...)
		}
	}
	return data
}

func (m *Manager) Settings() Settings {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.refreshRelayLocked()
	s := m.settings
	s.Intervals = map[string]int{}
	for k, v := range m.settings.Intervals {
		s.Intervals[k] = v
	}
	return s
}

func (m *Manager) refreshRelayLocked() {
	if !m.active && !m.closed {
		if err := m.loadLocked(false); err != nil {
			m.storageError = "采集记录读取失败，请检查数据库"
		}
	}
}

// Forget invalidates all snapshots on credential replacement/deletion. Any
// response already in flight belongs to the previous account generation.
func (m *Manager) Forget(uid string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.active {
		return errors.New("采集后台尚未接管")
	}

	del := []string{}
	for _, r := range Resources {
		k := (Target{uid, r}).key()
		m.versions[k]++
		delete(m.snapshots, k)
		del = append(del, "snapshot/"+k)
	}
	return m.save(nil, del)
}

func (m *Manager) Invalidate(uid string, resources []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.active {
		return
	}
	rows := map[string][]byte{}
	for _, r := range resources {
		t := Target{uid, r}
		key := t.key()
		m.versions[key]++
		snap := m.snapshots[key]
		snap.Target = t
		snap.Invalidated = true
		m.snapshots[key] = snap
		rows["snapshot/"+key] = encode(snap)
	}
	_ = m.save(rows, nil)
}
func (m *Manager) Configure(s Settings) error {
	if err := s.Validate(); err != nil {
		return err
	}
	intervals := map[string]int{}
	for k, v := range s.Intervals {
		intervals[k] = v
	}
	s.Intervals = intervals
	m.mu.Lock()
	defer m.mu.Unlock()
	if s.RaccoonMode == "" {
		s.RaccoonMode = m.settings.RaccoonMode
	}
	if err := m.save(map[string][]byte{"settings": encode(s)}, nil); err != nil {
		return err
	}
	m.settings = s
	m.poke()
	return nil
}

// WaitRequest throttles every actual HTTP call, including usage pages and retries.
func (m *Manager) WaitRequest(ctx context.Context) error {
	m.mu.Lock()
	rate := m.settings.RequestsPerSecond
	m.mu.Unlock()
	m.rateMu.Lock()
	now := time.Now()
	at := m.nextRequest
	if at.Before(now) {
		at = now
	}
	m.nextRequest = at.Add(time.Second / time.Duration(rate))
	m.rateMu.Unlock()
	t := time.NewTimer(time.Until(at))
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
func (m *Manager) Cancel(id string) (Job, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.active {
		return Job{}, fmt.Errorf("采集后台尚未接管")
	}
	j := m.jobs[id]
	if j == nil {
		return Job{}, fmt.Errorf("任务不存在")
	}
	if terminalJob(j.Status) {
		return cloneJob(j, false), nil
	}
	rows := map[string][]byte{}
	j.Status = "cancelling"
	for _, w := range m.works {
		if w.task != nil && w.task.jobID == id {
			w.task.cancel()
			if !w.running {
				m.cancelQueuedTaskLocked(w, context.Canceled)
			} else {
				_ = m.save(map[string][]byte{"job/" + id: jobJSON(j)}, nil)
			}
			m.poke()
			if m.storageError != "" {
				return cloneJob(j, false), fmt.Errorf("%s", m.storageError)
			}
			return cloneJob(j, false), nil
		}
	}
	for _, i := range j.Items {
		if i.Status != "queued" {
			continue
		}
		i.Status = "cancelled"
		i.FinishedAt = time.Now().Unix()
		rows[itemKey(id, i.Target)] = encode(i)
	}
	// A job can own running and queued resources simultaneously. Detach only
	// queued subscribers, including older generations no longer in m.works.
	for _, w := range m.queue {
		delete(w.subscribers, id)
	}
	m.count(j)
	rows["job/"+id] = jobJSON(j)
	err := m.save(rows, nil)
	m.poke()
	return cloneJob(j, false), err
}
func (m *Manager) Retry(id string) (Job, error) {
	j, ok := m.Job(id)
	if !ok {
		return Job{}, fmt.Errorf("任务不存在")
	}
	if !terminalJob(j.Status) {
		return Job{}, fmt.Errorf("请等待任务结束")
	}
	req := Request{Source: "manual", IncludeDisabled: j.IncludeDisabled, Targets: []Target{}}
	for _, i := range j.Items {
		if strings.HasPrefix(i.Resource, "task:") {
			return Job{}, fmt.Errorf("该任务由原入口或运行时恢复，不能作为资源重试")
		}
		if i.Status == "failed" || i.Status == "interrupted" {
			req.Targets = append(req.Targets, i.Target)
		}
	}
	return m.Submit(req)
}
func (m *Manager) Close() {
	m.mu.Lock()
	if !m.closed {
		m.closed = true
		m.cancel()
	}
	m.mu.Unlock()
	m.wg.Wait()
	m.mu.Lock()
	for _, w := range m.queue {
		if w.task != nil {
			m.finishTaskLocked(w, context.Canceled)
			continue
		}
		if w.upgradeDone != nil {
			w.upgradeDone()
		}
	}
	m.mu.Unlock()
}
func (m *Manager) loop() {
	defer m.wg.Done()
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-m.ctx.Done():
			return
		case <-ticker.C:
			m.Schedule("scheduled")
		case <-m.wake:
		}
		m.mu.Lock()
		for !m.closed && m.running < m.settings.Concurrency {
			index := -1
			seenAccounts := map[string]bool{}
			for n, w := range m.queue {
				if seenAccounts[w.target.UID] {
					continue
				}
				seenAccounts[w.target.UID] = true
				if m.accounts[w.target.UID] || w.previous != nil && !w.previous.finished {
					continue
				}
				if index < 0 || w.manual && !m.queue[index].manual {
					index = n
				}
			}
			if index < 0 {
				break
			}
			w := m.queue[index]
			m.queue = append(m.queue[:index], m.queue[index+1:]...)
			if w.task != nil {
				w.running = true
				m.accounts[w.target.UID] = true
				m.running++
				m.wg.Add(1)
				go m.executeTask(w)
				continue
			}
			if len(w.subscribers) == 0 {
				if w.upgradeDone != nil {
					w.upgradeDone()
				}
				w.finished = true
				if m.works[w.key] == w {
					delete(m.works, w.key)
				}
				if w.version == m.versions[w.target.key()] {
					s := m.snapshots[w.target.key()]
					s.State = "cancelled"
					m.snapshots[w.target.key()] = s
					_ = m.save(map[string][]byte{"snapshot/" + w.target.key(): encode(s)}, nil)
				}
				continue
			}
			w.running = true
			m.accounts[w.target.UID] = true
			w.previous = nil
			for _, i := range w.subscribers {
				i.Status = "running"
			}
			m.running++
			m.wg.Add(1)
			go m.execute(w)
		}
		m.mu.Unlock()
	}
}
func (m *Manager) update(w *work, state string, attempt int, f *Failure) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rows := map[string][]byte{}
	now := time.Now().Unix()
	s := m.snapshots[w.target.key()]
	s.State = state
	s.LastAttempt = now
	s.NextRetryAt = 0
	s.Error = ""
	s.ErrorKind = ""
	if f != nil {
		s.Error = f.Message
		s.ErrorKind = f.Kind
		if state == "backoff" {
			s.NextRetryAt = time.Now().Add(f.After).Unix()
		}
	}
	if w.version == m.versions[w.target.key()] {
		m.snapshots[w.target.key()] = s
		rows["snapshot/"+w.target.key()] = encode(s)
	}
	for id, i := range w.subscribers {
		i.Status = state
		i.Error = s.Error
		i.ErrorKind = s.ErrorKind
		i.Attempts = attempt
		i.NextRetryAt = s.NextRetryAt
		if i.StartedAt == 0 {
			i.StartedAt = now
		}
		rows[itemKey(id, i.Target)] = encode(i)
		m.count(m.jobs[id])
		rows["job/"+id] = jobJSON(m.jobs[id])
	}
	_ = m.save(rows, nil)
}
func (m *Manager) execute(w *work) {
	if w.upgradeDone != nil {
		defer w.upgradeDone()
	}
	defer m.wg.Done()
	var data json.RawMessage
	var err error
	attempt := 0
	ctx, cancel := context.WithTimeout(m.ctx, 2*time.Minute)
	defer cancel()
	for attempt < 3 {
		attempt++
		m.mu.Lock()
		valid := w.version == m.versions[w.target.key()]
		m.mu.Unlock()
		if m.opt.Generation != nil && w.generation != m.opt.Generation(w.target.UID) {
			valid = false
		}
		if !valid {
			err = &Failure{Kind: "superseded", Message: "账号凭证已替换，旧任务未执行", Skip: true}
			break
		}
		if m.opt.Eligible != nil && !m.opt.Eligible(w.target.UID, w.allow) {
			err = &Failure{Kind: "ineligible", Message: "账号已删除或禁用，未查询", Skip: true}
			break
		}
		m.update(w, "running", attempt, nil)
		generation := &generationReceipt{initial: w.generation}
		attemptCtx := context.WithValue(context.WithValue(ctx, attemptKey{}, attempt), generationKey{}, generation)
		data, err = m.run(context.WithValue(context.WithValue(attemptCtx, includeDisabledKey{}, w.allow), scheduledKey{}, w.scheduled), w.target)
		if generation.successor != "" {
			// No other work for this account can be executing. Only follow the
			// actual committed exchange, never a fresh lookup of arbitrary state.
			m.mu.Lock()
			w.generation = generation.successor
			for _, q := range m.queue {
				if q.task == nil && q.target.UID == w.target.UID && q.generation == generation.initial && q.version == m.versions[q.target.key()] {
					q.generation = generation.successor
				}
			}
			m.mu.Unlock()
		}
		if err == nil {
			break
		}
		var f *Failure
		if !errors.As(err, &f) || !f.Retryable || attempt == 3 {
			break
		}
		if f.After <= 0 {
			f.After = time.Duration(1<<attempt) * time.Second
		}
		m.update(w, "backoff", attempt, f)
		t := time.NewTimer(f.After)
		select {
		case <-ctx.Done():
			err = ctx.Err()
		case <-t.C:
		}
		t.Stop()
		if ctx.Err() != nil {
			break
		}
	}
	generationValid := m.opt.Generation == nil || w.generation == m.opt.Generation(w.target.UID)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.running--
	delete(m.accounts, w.target.UID)
	w.finished = true
	currentWork := m.works[w.key] == w
	if currentWork {
		delete(m.works, w.key)
	}
	rows := map[string][]byte{}
	if !generationValid && currentWork && w.version == m.versions[w.target.key()] {
		// A credential rotation without a Forget callback must not strand the
		// old running snapshot or publish data from the retired generation.
		m.snapshots[w.target.key()] = Snapshot{Target: w.target, State: "skipped", Invalidated: true, ErrorKind: "superseded"}
		rows["snapshot/"+w.target.key()] = encode(m.snapshots[w.target.key()])
	}
	s := m.snapshots[w.target.key()]
	s.NextRetryAt = 0
	s.Error = ""
	s.ErrorKind = ""
	s.State = "success"
	if w.version != m.versions[w.target.key()] || !generationValid {
		err = &Failure{Kind: "superseded", Message: "账号已删除或凭证已替换，丢弃旧结果", Skip: true}
	}
	if err == nil {
		s.Invalidated = false
		s.Data = data
		s.LastSuccess = time.Now().Unix()
	} else {
		s.State = "failed"
		s.Error = "采集失败"
		s.ErrorKind = "internal"
		var f *Failure
		if errors.As(err, &f) {
			s.Error = f.Message
			s.ErrorKind = f.Kind
			if f.Skip {
				s.State = "skipped"
			}
		}
		if ctx.Err() != nil {
			s.ErrorKind = "timeout"
			s.Error = "采集超时或服务停止"
		}
		if m.ctx.Err() != nil {
			s.State = "interrupted"
		}
	}
	if w.version == m.versions[w.target.key()] && generationValid {
		m.snapshots[w.target.key()] = s
		rows["snapshot/"+w.target.key()] = encode(s)
	}
	for id, i := range w.subscribers {
		i.Status = s.State
		i.Error = s.Error
		i.ErrorKind = s.ErrorKind
		i.NextRetryAt = 0
		i.FinishedAt = time.Now().Unix()
		rows[itemKey(id, i.Target)] = encode(i)
		j := m.jobs[id]
		m.count(j)
		rows["job/"+id] = jobJSON(j)
	}
	_ = m.save(rows, nil)
	m.poke()
}

type scheduledKey struct{}

func Scheduled(ctx context.Context) bool { v, _ := ctx.Value(scheduledKey{}).(bool); return v }

func resourceKey(t Target, allow bool, source string) string {
	return fmt.Sprintf("%s/%t/%s", t.key(), allow, source)
}

type includeDisabledKey struct{}

func IncludesDisabled(ctx context.Context) bool {
	v, _ := ctx.Value(includeDisabledKey{}).(bool)
	return v
}
func (m *Manager) run(ctx context.Context, t Target) (data json.RawMessage, err error) {
	defer func() {
		if recover() != nil {
			err = &Failure{Kind: "internal", Message: "采集器内部错误"}
		}
	}()
	data, err = m.opt.Run(ctx, t, m.Snapshot(t.UID, t.Resource))
	if err == nil && len(data) > 0 && !json.Valid(data) {
		err = &Failure{Kind: "invalid_response", Message: "采集器返回无效快照"}
	}
	return
}

// CanSchedule prevents both provider schedulers from resubmitting work
// already queued, running or waiting for a retry. Resource freshness stays
// provider-specific because some account clocks live outside the manager.
func (s Snapshot) CanSchedule() bool {
	switch s.State {
	case "queued", "running", "backoff":
		return false
	}
	return true
}

func (m *Manager) Schedule(source string) {
	s := m.Settings()
	if !s.Automatic || m.opt.UIDs == nil {
		return
	}
	req := Request{Source: source, Targets: []Target{}}
	for _, uid := range m.opt.UIDs() {
		if m.opt.Eligible != nil && !m.opt.Eligible(uid, false) {
			continue
		}
		for _, r := range Resources {
			snap := m.Snapshot(uid, r)
			if snap.Stale && snap.CanSchedule() && time.Now().Unix()-snap.LastAttempt >= int64(s.Intervals[r]) {
				req.Targets = append(req.Targets, Target{uid, r})
			}
		}
	}
	// Older/unknown snapshots are serviced first; new activity cannot starve them.
	sort.SliceStable(req.Targets, func(i, j int) bool {
		return m.Snapshot(req.Targets[i].UID, req.Targets[i].Resource).LastSuccess < m.Snapshot(req.Targets[j].UID, req.Targets[j].Resource).LastSuccess
	})
	if len(req.Targets) > 0 {
		if len(req.Targets) > 10000 {
			req.Targets = req.Targets[:10000]
		}
		_, _ = m.Submit(req)
	}
}

type attemptKey struct{}
type generationKey struct{}

func Attempt(ctx context.Context) int { v, _ := ctx.Value(attemptKey{}).(int); return v }

type generationReceipt struct{ initial, successor string }

func Generation(ctx context.Context) string {
	if v, _ := ctx.Value(generationKey{}).(*generationReceipt); v != nil {
		return v.initial
	}
	return ""
}

// ConfirmRotation is for the synchronous resource runner only. It records
// a durable rotation performed by this call, never an observed replacement.
func ConfirmRotation(ctx context.Context, successor string) {
	if v, _ := ctx.Value(generationKey{}).(*generationReceipt); v != nil && v.initial != "" {
		v.successor = successor
	}
}
