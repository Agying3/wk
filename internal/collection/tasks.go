package collection

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"workbuddy2api/internal/lifecycle"
)

// TaskRequest describes one account operation. Run owns its retry and recovery
// policy. The manager never retries or coalesces tasks. UID includes provider.
// Admitted is only for children of an operation already admitted by lifecycle.
type TaskRequest struct {
	UID      string
	Kind     string
	Manual   bool
	Timeout  time.Duration
	Admitted bool
	Run      func(context.Context) error
}

type taskWork struct {
	ctx     context.Context
	cancel  context.CancelFunc
	stop    func() bool
	run     func(context.Context) error
	done    chan struct{}
	err     error
	started bool
	jobID   string
}

type admittedKey struct{}

// TaskAdmitted reports the admission inherited by a task callback.
func TaskAdmitted(ctx context.Context) bool { v, _ := ctx.Value(admittedKey{}).(bool); return v }

func taskAdmission(ctx context.Context) (func(), bool) {
	if TaskAdmitted(ctx) {
		return lifecycle.Default.Track(), true
	}
	return lifecycle.Default.Enter()
}

// EnqueueTask records a bounded, non-replayed operation and returns immediately.
// No credentials, callback output or raw upstream error is persisted.
func (m *Manager) EnqueueTask(ctx context.Context, req TaskRequest) (Job, error) {
	j, _, err := m.enqueueTask(ctx, req)
	return j, err
}

// RunTask retains the original synchronous result. Cancellation prevents a
// queued callback from starting. Once started it waits for the callback's real
// completion, including any durable commit that must outlive cancellation.
func (m *Manager) RunTask(ctx context.Context, req TaskRequest) error {
	_, w, err := m.enqueueTask(ctx, req)
	if err != nil {
		return err
	}
	select {
	case <-w.task.done:
		return w.task.err
	case <-ctx.Done():
		m.mu.Lock()
		w.task.cancel()
		started := w.task.started
		m.mu.Unlock()
		m.poke()
		if !started {
			m.mu.Lock()
			m.cancelQueuedTaskLocked(w, ctx.Err())
			m.mu.Unlock()
			return ctx.Err()
		}
		<-w.task.done
		return w.task.err
	}
}

func (m *Manager) enqueueTask(ctx context.Context, req TaskRequest) (Job, *work, error) {
	if err := ctx.Err(); err != nil {
		return Job{}, nil, err
	}
	if req.Run == nil || !validTaskUID(req.UID) || req.Timeout < 0 || req.Kind == "" || len(req.Kind) > 64 || strings.TrimSpace(req.Kind) != req.Kind || strings.ContainsAny(req.Kind, "/\\\x00\r\n\t") {
		return Job{}, nil, fmt.Errorf("无效账号任务")
	}
	admission := ctx
	if req.Admitted {
		admission = context.WithValue(ctx, admittedKey{}, true)
	}
	done, ok := taskAdmission(admission)
	if !ok {
		return Job{}, nil, fmt.Errorf("服务正在排空")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || !m.active {
		done()
		return Job{}, nil, fmt.Errorf("采集后台尚未接管或已停止")
	}
	if err := ctx.Err(); err != nil {
		done()
		return Job{}, nil, err
	}
	if len(m.queue)+m.running >= 10000 {
		done()
		return Job{}, nil, fmt.Errorf("采集队列已满")
	}
	buf := make([]byte, 12)
	if _, err := rand.Read(buf); err != nil {
		done()
		return Job{}, nil, err
	}
	id := hex.EncodeToString(buf)
	target := Target{UID: req.UID, Resource: "task:" + req.Kind}
	i := &Item{Target: target, Status: "queued"}
	source := "scheduled"
	if req.Manual {
		source = "manual"
	}
	j := &Job{ID: id, Source: source, Status: "queued", CreatedAt: time.Now().Unix(), Total: 1, Items: []*Item{i}}
	if err := m.save(map[string][]byte{"job/" + id: jobJSON(j), itemKey(id, target): encode(i)}, nil); err != nil {
		done()
		return Job{}, nil, err
	}
	worker, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(m.ctx, cancel)
	w := &work{key: "task/" + id, target: target, manual: req.Manual, upgradeDone: done, subscribers: map[string]*Item{id: i}}
	w.task = &taskWork{ctx: worker, cancel: cancel, stop: stop, done: make(chan struct{}), jobID: id}
	w.task.run = func(c context.Context) error {
		if req.Timeout > 0 {
			var finish context.CancelFunc
			c, finish = context.WithTimeout(c, req.Timeout)
			defer finish()
		}
		if err := c.Err(); err != nil {
			return err
		}
		return req.Run(context.WithValue(c, admittedKey{}, true))
	}
	m.jobs[id] = j
	m.works[w.key] = w
	m.queue = append(m.queue, w)
	m.prune()
	m.poke()
	return cloneJob(j, false), w, nil
}

func (m *Manager) executeTask(w *work) {
	defer m.wg.Done()
	t := w.task
	m.mu.Lock()
	err := t.ctx.Err()
	if err == nil {
		t.started = true
		j := m.jobs[t.jobID]
		j.Status = "running"
		j.Items[0].Status = "running"
		j.Items[0].StartedAt = time.Now().Unix()
		j.Items[0].Attempts = 1
		err = m.save(map[string][]byte{"job/" + j.ID: jobJSON(j), itemKey(j.ID, w.target): encode(j.Items[0])}, nil)
	}
	m.mu.Unlock()
	if err == nil {
		func() {
			defer func() {
				if recover() != nil {
					err = fmt.Errorf("账号任务内部错误")
				}
			}()
			err = t.run(t.ctx)
		}()
	}
	m.mu.Lock()
	m.running--
	delete(m.accounts, w.target.UID)
	m.finishTaskLocked(w, err)
	m.mu.Unlock()
	m.poke()
}

func (m *Manager) finishTaskLocked(w *work, err error) {
	if w.finished {
		return
	}
	w.finished = true
	delete(m.works, w.key)
	t := w.task
	t.stop()
	wasCancelled := t.ctx.Err() != nil
	t.cancel()
	t.err = err
	j := m.jobs[t.jobID]
	i := j.Items[0]
	i.Status = "success"
	if err != nil {
		i.Status, i.ErrorKind, i.Error = "failed", "task_failed", "账号任务失败，请从原入口查看或重试"
		if errors.Is(err, context.DeadlineExceeded) {
			i.ErrorKind, i.Error = "timeout", "账号任务已超时"
		}
		if wasCancelled || errors.Is(err, context.Canceled) {
			i.Status, i.ErrorKind, i.Error = "cancelled", "cancelled", "账号任务已取消"
		}
		if m.ctx.Err() != nil {
			i.Status, i.ErrorKind, i.Error = "interrupted", "interrupted", "服务停止，未自动重放"
		}
	}
	i.FinishedAt = time.Now().Unix()
	j.Status = "running"
	if i.Status == "cancelled" {
		j.Status = "cancelling"
	}
	m.count(j)
	if i.Status == "interrupted" {
		j.Status = "interrupted"
	}
	saveErr := m.save(map[string][]byte{"job/" + j.ID: jobJSON(j), itemKey(j.ID, w.target): encode(i)}, nil)
	if saveErr != nil && err == nil {
		t.err = saveErr
		i.Status, i.ErrorKind, i.Error = "failed", "persistence", "任务执行完成，但回执保存失败"
		m.count(j)
	}
	if w.upgradeDone != nil {
		w.upgradeDone()
		w.upgradeDone = nil
	}
	close(t.done)
}

func (m *Manager) cancelQueuedTaskLocked(w *work, err error) {
	if w.running || w.finished {
		return
	}
	for n, queued := range m.queue {
		if queued == w {
			m.queue = append(m.queue[:n], m.queue[n+1:]...)
			break
		}
	}
	m.finishTaskLocked(w, err)
}

func validTaskUID(uid string) bool {
	if uid == "" || len(uid) > 512 || strings.TrimSpace(uid) != uid || strings.ContainsAny(uid, "\\\x00\r\n\t") {
		return false
	}
	parts := strings.Split(uid, "/")
	if len(parts) > 2 {
		return false
	}
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}
