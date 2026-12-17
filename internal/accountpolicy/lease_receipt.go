package accountpolicy

// LeaseAdmissionError is returned only after a lease was staged but the
// caller received no handle. A missing commit acknowledgement is not proof
// that no slot was taken. Never replay the mutation using this receipt.
type LeaseAdmissionError struct {
	Cause            error
	ReleaseConfirmed bool
}

func (e *LeaseAdmissionError) Error() string { return e.Cause.Error() }
func (e *LeaseAdmissionError) Unwrap() error { return e.Cause }
