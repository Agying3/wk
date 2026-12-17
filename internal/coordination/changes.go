package coordination

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/stdlib"
)

// Notices are hints, never authority. Old writers and a disconnected listener
// can miss them; users must recheck the row and retain a bounded polling path.
type changeListener struct {
	cancel  context.CancelFunc
	done    chan struct{}
	ready   chan struct{}
	mu      sync.Mutex
	changed chan struct{}
	err     error
}

func changeChannel(domain string) string {
	sum := sha256.Sum256([]byte(domain))
	return "wb2api_" + hex.EncodeToString(sum[:24])
}

// Changes registers before a caller's authority read. A buffered edge is not
// enough for multiple waiters: closing the generation wakes every subscriber.
// The next call obtains a fresh generation, so a commit between read and wait
// cannot be lost. Only writers opting in with NotifyOnCommit send hints.
func (s *Store) Changes(ctx context.Context) (<-chan struct{}, error) {
	s.watchMu.Lock()
	if s.closed {
		s.watchMu.Unlock()
		return nil, sql.ErrConnDone
	}
	w := s.watcher
	if w != nil {
		select {
		case <-w.done:
			w = nil
		default:
		}
	}
	if w == nil {
		listenCtx, cancel := context.WithCancel(context.Background())
		w = &changeListener{cancel: cancel, done: make(chan struct{}), ready: make(chan struct{}), changed: make(chan struct{})}
		s.watcher = w
		go s.listenChanges(listenCtx, w)
	}
	s.watchMu.Unlock()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-w.ready:
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err != nil {
		return nil, w.err
	}
	return w.changed, nil
}

func (s *Store) listenChanges(ctx context.Context, w *changeListener) {
	ready := false
	var listenErr error
	defer func() {
		w.mu.Lock()
		w.err = listenErr
		close(w.changed)
		if !ready {
			close(w.ready)
		}
		w.mu.Unlock()
		close(w.done)
	}()
	setupCtx, cancelSetup := context.WithTimeout(ctx, 2*time.Second)
	defer cancelSetup()
	conn, err := s.db.Conn(setupCtx)
	if err != nil {
		listenErr = err
		return
	}
	defer conn.Close()
	// Raw owns this dedicated database connection until the listener exits;
	// no sql.DB transaction can concurrently use the underlying pgx connection.
	listenErr = conn.Raw(func(driverConn any) error {
		native, ok := driverConn.(*stdlib.Conn)
		if !ok {
			return errors.New("coordination listener requires pgx")
		}
		pg := native.Conn()
		// Even a failed LISTEN can have reached the server before its response
		// was lost. Never return this connection to the transaction pool.
		defer pg.Close(context.Background())
		if _, err := pg.Exec(setupCtx, "LISTEN "+changeChannel(s.domain)); err != nil {
			return err
		}
		cancelSetup()
		w.mu.Lock()
		ready = true
		close(w.ready)
		w.mu.Unlock()
		for {
			if _, err := pg.WaitForNotification(ctx); err != nil {
				// A listener connection must never reenter the transaction pool
				// with an active LISTEN subscription or a canceled protocol read.
				return err
			}
			w.mu.Lock()
			close(w.changed)
			w.changed = make(chan struct{})
			w.mu.Unlock()
		}
	})
}
