package reqproxy

// KernelError exposes only stable operation/code metadata. Xray errors may quote
// raw UUIDs, passwords, private keys and arbitrary nested configuration values.
// Never retain or unwrap the original error at this boundary: callers can safely
// pass this error through events, jobs, subscription diagnostics and HTTP errors.
type KernelError struct {
	Operation string
	Code      string
}

func (e *KernelError) Error() string {
	return "request proxy kernel: " + e.Operation + ": " + e.Code
}

// Arguments are literal metadata at each call site, never node/config values.
func kernelFailure(operation, code string) error {
	return &KernelError{Operation: operation, Code: code}
}
