package inference

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"

	"workbuddy2api/internal/accountpolicy"
)

func TestExecutionReplayEvidence(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		delivery               accountpolicy.Delivery
		allows, output, cancel bool
		settlement, release    Outcome
		want                   bool
	}{
		{"local", accountpolicy.NotSent, true, false, false, NotApplicable, Confirmed, true},
		{"refusal", accountpolicy.Refused, true, false, false, NotApplicable, Confirmed, true},
		{"unknown delivery", accountpolicy.Uncertain, true, false, false, Confirmed, Confirmed, false},
		{"accepted", accountpolicy.Started, true, false, false, Confirmed, Confirmed, false},
		{"restriction", accountpolicy.Refused, false, false, false, NotApplicable, Confirmed, false},
		{"output", accountpolicy.Refused, true, true, false, NotApplicable, Confirmed, false},
		{"cancel", accountpolicy.Refused, true, false, true, NotApplicable, Confirmed, false},
		{"commit reply lost", accountpolicy.Refused, true, false, false, Unknown, Unknown, false},
		{"release reply lost", accountpolicy.NotSent, true, false, false, NotApplicable, Unknown, false},
		{"charge failed", accountpolicy.Refused, true, false, false, Failed, Confirmed, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			observation := &Observation{}
			request := NewRequest(context.Background(), 3, observation, 0)
			defer request.Close()
			attempt, err := request.Begin()
			if err != nil {
				t.Fatal(err)
			}
			attempt.Complete(tc.delivery, tc.allows)
			if attempt.CanRetry() {
				t.Fatal("retried before lease finalization")
			}
			attempt.Finish(func() (Outcome, Outcome) { return tc.settlement, tc.release })
			if tc.output {
				observation.StartOutput()
			}
			if tc.cancel {
				request.Close()
			}
			if got := attempt.CanRetry(); got != tc.want {
				t.Fatalf("CanRetry=%t want=%t", got, tc.want)
			}
			_, err = request.Begin()
			if (err == nil) != tc.want {
				t.Fatalf("next admission=%v want retry=%t", err, tc.want)
			}
		})
	}
}

func TestExecutionSyntheticTranscriptAndBudget(t *testing.T) {
	request := NewRequest(context.Background(), 3, &Observation{}, 0)
	defer request.Close()
	var transcript []string
	for i := 0; i < 3; i++ {
		attempt, err := request.Begin()
		if err != nil {
			t.Fatal(err)
		}
		err = attempt.Dispatch(func() error { transcript = append(transcript, "admission"); return nil }, func() error {
			transcript = append(transcript, "send")
			return errors.New("explicit refusal")
		})
		if err == nil || attempt.Sends() != 1 {
			t.Fatalf("send=%d err=%v", attempt.Sends(), err)
		}
		attempt.Complete(accountpolicy.Refused, true)
		attempt.Finish(func() (Outcome, Outcome) {
			transcript = append(transcript, "settle", "release")
			return NotApplicable, Confirmed
		})
	}
	if _, err := request.Begin(); !errors.Is(err, ErrReplayStopped) {
		t.Fatalf("budget stacked: %v", err)
	}
	want := []string{"admission", "send", "settle", "release", "admission", "send", "settle", "release", "admission", "send", "settle", "release"}
	if !reflect.DeepEqual(transcript, want) {
		t.Fatalf("transcript=%v", transcript)
	}
}

func TestExecutionRechecksCancellationAfterAdmission(t *testing.T) {
	request := NewRequest(context.Background(), 2, nil, 0)
	defer request.Close()
	attempt, err := request.Begin()
	if err != nil {
		t.Fatal(err)
	}
	sends := 0
	err = attempt.Dispatch(func() error { request.Close(); return nil }, func() error { sends++; return nil })
	if !errors.Is(err, context.Canceled) || sends != 0 || attempt.Sends() != 0 {
		t.Fatalf("err=%v sends=%d", err, sends)
	}
}

func TestExecutionRechecksOutputAfterAdmission(t *testing.T) {
	observation := &Observation{}
	request := NewRequest(context.Background(), 2, observation, 0)
	defer request.Close()
	attempt, err := request.Begin()
	if err != nil {
		t.Fatal(err)
	}
	sends := 0
	err = attempt.Dispatch(func() error { observation.StartOutput(); return nil }, func() error { sends++; return nil })
	if !errors.Is(err, ErrReplayStopped) || sends != 0 {
		t.Fatalf("output gate err=%v sends=%d", err, sends)
	}
}

func TestExecutionAuthorizationRevokedBeforeEverySend(t *testing.T) {
	request := NewRequest(context.Background(), 1, nil, 0)
	defer request.Close()
	attempt, err := request.Begin()
	if err != nil {
		t.Fatal(err)
	}
	revoked := errors.New("scope revoked")
	sends := 0
	allowed := true
	check := func() error {
		if !allowed {
			return revoked
		}
		return nil
	}
	if err := attempt.Dispatch(check, func() error { sends++; return nil }); err != nil {
		t.Fatal(err)
	}
	allowed = false
	if err := attempt.Dispatch(check, func() error { sends++; return nil }); !errors.Is(err, revoked) {
		t.Fatal(err)
	}
	if sends != 1 {
		t.Fatalf("sent after revoke: %d", sends)
	}
}

func TestExecutionFinalizerRetainsUnknownAndDoesNotRepeat(t *testing.T) {
	observation := &Observation{}
	request := NewRequest(context.Background(), 3, observation, 0)
	defer request.Close()
	attempt, err := request.Begin()
	if err != nil {
		t.Fatal(err)
	}
	var commits atomic.Int64
	var workers sync.WaitGroup
	for i := 0; i < 20; i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			attempt.Finish(func() (Outcome, Outcome) { commits.Add(1); return Unknown, Confirmed })
		}()
	}
	workers.Wait()
	if commits.Load() != 1 {
		t.Fatalf("terminal writes=%d", commits.Load())
	}
	observation.RecordOutput(Confirmed)
	observation.RecordHistory(Failed)
	observation.RecordAccounting(Confirmed, Confirmed)
	if got := observation.Snapshot(); got != (Completion{Output: Confirmed, History: Failed, Settlement: Unknown, Release: Confirmed}) {
		t.Fatalf("completion=%+v", got)
	}
}

func TestExecutionCannotDowngradeAcceptedStream(t *testing.T) {
	request := NewRequest(context.Background(), 3, nil, 0)
	defer request.Close()
	attempt, err := request.Begin()
	if err != nil {
		t.Fatal(err)
	}
	attempt.Complete(accountpolicy.Started, false)
	attempt.Complete(accountpolicy.Refused, true)
	attempt.Finish(func() (Outcome, Outcome) { return Confirmed, Confirmed })
	if attempt.CanRetry() {
		t.Fatal("accepted stream downgraded to rejection")
	}
}

func TestExecutionAttemptCannotDispatchTwice(t *testing.T) {
	request := NewRequest(context.Background(), 3, nil, 0)
	defer request.Close()
	attempt, err := request.Begin()
	if err != nil {
		t.Fatal(err)
	}
	sends := 0
	for i := 0; i < 2; i++ {
		err = attempt.Dispatch(nil, func() error { sends++; return errors.New("result unknown") })
	}
	if !errors.Is(err, ErrReplayStopped) || sends != 1 {
		t.Fatalf("same attempt replayed: sends=%d err=%v", sends, err)
	}
}
