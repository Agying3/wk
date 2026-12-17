package inference

import (
	"sync"
	"testing"
)

func TestObservationStickyAcrossAttempts(t *testing.T) {
	var o Observation
	o.StartOutput()
	o.RecordAccounting(Unknown, Failed)
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			o.RecordOutput(Confirmed)
			o.RecordHistory(Confirmed)
			o.RecordAccounting(Confirmed, Confirmed)
			_ = o.Snapshot()
		}()
	}
	wg.Wait()
	if got := o.Snapshot(); got != (Completion{Confirmed, Confirmed, Unknown, Failed}) {
		t.Fatalf("lost receipt evidence: %+v", got)
	}
}
