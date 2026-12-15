package reqproxy

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

// These exact invalid UUID/reality key values reached Xray Build and leaked via
// Manager events in Xray v1.260327.0. This test never sends a network request.
func TestKernelInvalidCredentialsHaveSafeDiagnostics(t *testing.T) {
	const canary = "synthetic-sensitive-canary-synthetic-sensitive-canary"
	links := map[string]string{
		"uuid":        "vless://" + canary + "@127.0.0.1:443?encryption=none#fixture",
		"reality-key": "vless://11111111-1111-4111-8111-111111111111@127.0.0.1:443?security=reality&pbk=" + canary + "&sni=localhost&fp=chrome#fixture",
	}
	for name, link := range links {
		t.Run(name, func(t *testing.T) {
			node, err := ParseLink(link)
			if err != nil || node == nil {
				t.Fatal("synthetic fixture must reach kernel validation")
			}
			node.ID = "safe-fixture"
			k, err := NewKernel()
			if err != nil {
				t.Fatal(err)
			}
			defer k.Close()
			assertSafe := func(err error) {
				t.Helper()
				if err == nil {
					t.Fatal("invalid fixture did not exercise kernel error boundary")
				}
				if strings.Contains(fmt.Sprintf("%+v", err), canary) {
					t.Fatal("kernel diagnostic exposed raw credential")
				}
				var diagnostic *KernelError
				if !errors.As(err, &diagnostic) || diagnostic.Operation != "outbound.build" || diagnostic.Code != "invalid_config" {
					t.Fatal("kernel error lost stable operation/code")
				}
				if errors.Unwrap(err) != nil {
					t.Fatal("kernel error retained third-party error")
				}
			}
			direct := k.AddNodeOutbound(*node)
			assertSafe(direct)
			m := &Manager{kernel: k}
			m.applyNodeDiff(NodeDiff{Added: []NodeSpec{*node}})
			events := m.EventsSince(0)
			if len(events) != 1 {
				t.Fatal("kernel validation event was not emitted")
			}
			if strings.Contains(events[0].Msg, canary) || !strings.Contains(events[0].Msg, "outbound.build: invalid_config") {
				t.Fatal("event leaked credential or lost safe operation/code")
			}
			// TempPort returns AddSlot's failure directly to probes/callers. Failed
			// creation must also roll back its local inbound and reserved port.
			pool := newTestPool(t)
			defer pool.store.Close()
			m.store, m.pool = pool.store, pool
			_, release, err := m.TempPort(*node, "cn")
			if release != nil {
				defer release()
			}
			assertSafe(err)
			if len(k.rules) != 0 || len(pool.probePorts) != 0 {
				t.Fatal("failed temporary channel leaked resources")
			}
			// Existing job propagation receives only the safe kernel error.
			job := StartJob(newID("kernel-error-test"), "kernel validation")
			FinishJob(job, "", direct.Error())
			for _, j := range RecentJobs(1000) {
				if j.ID == job && (j.State != "error" || strings.Contains(j.Note, canary)) {
					t.Fatal("job diagnostic exposed credential")
				}
			}
		})
	}
}

type credentialMarshalFailure struct{}

func (credentialMarshalFailure) MarshalJSON() ([]byte, error) {
	return nil, errors.New("synthetic-json-secret")
}

func TestKernelConfigurationErrorsDoNotRetainRawValues(t *testing.T) {
	k, err := NewKernel()
	if err != nil {
		t.Fatal(err)
	}
	defer k.Close()
	for name, node := range map[string]NodeSpec{
		"encode":   {ID: "fixture", Protocol: "trojan", Spec: map[string]any{"password": credentialMarshalFailure{}}},
		"decode":   {ID: "fixture", Protocol: "vless", Spec: map[string]any{"host": "127.0.0.1", "port": "synthetic-port-secret", "uuid": "11111111-1111-4111-8111-111111111111"}},
		"protocol": {ID: "fixture", Protocol: "synthetic-protocol-secret"},
	} {
		t.Run(name, func(t *testing.T) {
			for i, call := range []func() error{
				func() error { _, err := buildOutboundJSON("fixture", node); return err },
				func() error { return k.AddNodeOutbound(node) },
			} {
				err := call()
				// A string port can serialize, but the kernel's decode must reject it.
				if err == nil && name == "decode" && i == 0 {
					continue
				}
				var diagnostic *KernelError
				if err == nil || !errors.As(err, &diagnostic) || errors.Unwrap(err) != nil {
					t.Fatal("unsafe kernel configuration error")
				}
				if strings.Contains(fmt.Sprintf("%+v", err), "synthetic-") {
					t.Fatal("raw configuration value escaped kernel boundary")
				}
			}
		})
	}
}
