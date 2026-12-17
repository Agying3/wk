package pool

import (
	"testing"
	"testing/synctest"

	"workbuddy2api/internal/auth"
)

type blockedPeriodicWrite struct {
	*fakePersister
	entered, release chan struct{}
}

func (s *blockedPeriodicWrite) UpsertPoolAccounts(rows map[string][]byte) error {
	select {
	case <-s.entered:
	default:
		close(s.entered)
		<-s.release
	}
	return s.fakePersister.UpsertPoolAccounts(rows)
}

func TestPoolStopFlusherJoinsPeriodicWriteBeforeFinalFlush(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		New("").StopFlusher()
		db := &blockedPeriodicWrite{newFakePersister(), make(chan struct{}), make(chan struct{})}
		p := New("", db)
		p.Add(&auth.Auth{UID: "a"})
		p.SetCredits("a", 10)
		p.startFlusher()
		<-db.entered
		done := make(chan struct{})
		go func() { p.StopFlusher(); close(done) }()
		synctest.Wait()
		select {
		case <-done:
			t.Fatal("did not join the active write")
		default:
		}
		close(db.release)
		<-done
		p.StopFlusher()
		p.SetCredits("a", 20)
		if err := p.FlushChecked(); err != nil {
			t.Fatal(err)
		}
		if len(db.rows) != 1 || len(db.lastUpsertUIDs) != 2 {
			t.Fatal("final write missing")
		}
	})
}
