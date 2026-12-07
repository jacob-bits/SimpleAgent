package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

const (
	// defaultHealthcheckAddr is the server's default listen address. The probe
	// uses it when -addr is not given.
	defaultHealthcheckAddr = "127.0.0.1:8080"
	// healthcheckTimeout stays below Compose's default health-check timeout so
	// the probe reports its own failure before Docker kills it.
	healthcheckTimeout = 2 * time.Second
)

// runHealthcheck probes /readyz once and returns the process exit code: 0 for
// 200, 1 for anything else (non-200, connection error, invalid address). It
// intentionally does not load the configuration or require API keys: a health
// check must keep working while the configuration is broken.
func runHealthcheck(ctx context.Context, addr string, stderr io.Writer) int {
	target, err := healthcheckTarget(addr)
	if err != nil {
		printError(stderr, err)
		return exitRun
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+target+"/readyz", nil)
	if err != nil {
		printError(stderr, fmt.Errorf("healthcheck: %w", err))
		return exitRun
	}

	// A loopback probe must never go through HTTP_PROXY: inside a container
	// with a proxy configured, the default transport would try to forward
	// 127.0.0.1 and the probe would fail for the wrong reason.
	client := &http.Client{
		Timeout:   healthcheckTimeout,
		Transport: &http.Transport{Proxy: nil},
	}
	resp, err := client.Do(req)
	if err != nil {
		printError(stderr, fmt.Errorf("healthcheck: %w", err))
		return exitRun
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))

	if resp.StatusCode != http.StatusOK {
		printError(stderr, fmt.Errorf("healthcheck: /readyz returned %s", resp.Status))
		return exitRun
	}
	return exitOK
}

// healthcheckTarget turns the listen address into a loopback target. A
// container listens on a wildcard address, but a probe must connect to a
// concrete one; "::" and "0.0.0.0" are not routable from inside the same
// network namespace on every platform.
func healthcheckTarget(addr string) (string, error) {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return defaultHealthcheckAddr, nil
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "", fmt.Errorf("healthcheck addr %q: %w", addr, err)
	}
	switch host {
	case "", "0.0.0.0":
		host = "127.0.0.1"
	case "::":
		host = "::1"
	}
	return net.JoinHostPort(host, port), nil
}
