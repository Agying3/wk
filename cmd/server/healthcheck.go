package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
)

func processFlag(args []string, name, fallback string) string {
	value := fallback
	for i := 1; i < len(args); i++ {
		arg := args[i]
		if arg == "--" || arg == "-" || !strings.HasPrefix(arg, "-") {
			break
		}
		key, current, equals := strings.Cut(strings.TrimLeft(arg, "-"), "=")
		boolean := key == "healthcheck" || key == "preflight"
		if !equals {
			if boolean {
				current = "true"
			} else if i+1 < len(args) {
				i++
				current = args[i]
			} else {
				break
			}
		}
		if key == name {
			value = current
		}
	}
	return value
}

// Container health checks share the server's PID namespace, even when its
// network namespace belongs to an ingress container. Locate our own executable
// (also behind init/tini), then use its actual config and immutable release.
// Never fall back to an assumed network port or another instance's response.
func containerHealthcheck() error {
	return checkContainerProcessHealth(osHealthProcessFS{}, "/proc", os.Getpid())
}

func probeApplicationHealth(listen, release string) error {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return errors.New("invalid application health listen address")
	}
	switch host {
	case "", "0.0.0.0":
		host = "127.0.0.1"
	case "::":
		host = "::1"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+net.JoinHostPort(host, port)+"/readyz", nil)
	if err != nil {
		return errors.New("invalid application health target")
	}
	transport := &http.Transport{Proxy: nil}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(req)
	if err != nil {
		return errors.New("application readiness request failed")
	}
	defer response.Body.Close()
	var state struct {
		Ready   bool   `json:"ready"`
		Release string `json:"release"`
	}
	if response.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(response.Body, 4096)).Decode(&state) != nil || !state.Ready || state.Release != release || response.Header.Get("X-WorkBuddy-Release") != release {
		return errors.New("application readiness identity mismatch or not ready")
	}
	// Preserve the image's previous account-health requirement as well as the
	// stronger readiness/identity check. Both endpoints are local observations.
	_ = response.Body.Close()
	req.URL.Path = "/healthz"
	health, err := client.Do(req)
	if err != nil {
		return errors.New("application account health request failed")
	}
	defer health.Body.Close()
	if health.StatusCode != http.StatusOK || health.Header.Get("X-WorkBuddy-Release") != release {
		return errors.New("application account health unavailable or identity mismatch")
	}
	return nil
}
