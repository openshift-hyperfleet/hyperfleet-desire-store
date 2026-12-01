//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/openshift-hyperfleet/hyperfleet-desire-store/internal/auth"
	"github.com/openshift-hyperfleet/hyperfleet-desire-store/internal/server"
	"github.com/stretchr/testify/require"
)

func TestRequestWorkDeadlineLeavesTimeToWrite503(t *testing.T) {
	f := postgresFixture(t)
	f.migrate(t)
	// Use the maximum combined budget accepted by configuration.
	a := mountAPI(t, f.runtime(t, 2), time.Second, 24*time.Second)
	token := a.token(t, auth.ClassFleetScoped, adapter, partition)
	const name = "listener-budget"
	path := base + "/apply::configmaps:default:" + name
	expect(t, a.do(t.Context(), "PUT", path, token, applyBody(name)), http.StatusCreated, "")
	lock, err := f.owner(t).Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = lock.Rollback(context.Background()) }()
	_, err = lock.Exec(t.Context(), `SELECT name FROM desire_store.desires WHERE name = $1 FOR UPDATE`, []byte(name))
	require.NoError(t, err)

	headers := make(chan struct{})
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(headers)
		a.ServeHTTP(w, r)
	})
	addr := runRESTListener(t, handler, a.metrics.Handler())
	body, writer := io.Pipe()
	defer body.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
	defer cancel()
	update := `{"version":1,` + strings.TrimPrefix(applyBody(name), "{")
	go func() {
		defer writer.Close()
		select {
		case <-headers:
		case <-ctx.Done():
			return
		}
		// The body consumes part of the response window before checkout starts.
		timer := time.NewTimer(4 * time.Second)
		defer timer.Stop()
		select {
		case <-timer.C:
			_, _ = io.WriteString(writer, update)
		case <-ctx.Done():
		}
	}()
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, "http://"+addr+path, body)
	require.NoError(t, err)
	req.Header.Set(auth.HeaderWristband, token)
	req.Header.Set("Content-Type", "application/json")
	start := time.Now()
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusServiceUnavailable, res.StatusCode, string(data))
	require.Equal(t, "application/problem+json", res.Header.Get("Content-Type"))
	var problem map[string]any
	require.NoError(t, json.Unmarshal(data, &problem))
	require.Equal(t, unavailable, problem["code"])
	elapsed := time.Since(start)
	require.GreaterOrEqual(t, elapsed, 24*time.Second, "mutation should block until the work deadline")
	require.Less(t, elapsed, 28*time.Second, "database work must not get a fresh budget after body decoding")
	stored := expect(t, a.do(t.Context(), "GET", path, token, ""), http.StatusOK, "")
	require.Equal(t, float64(1), stored["version"])
}

func runRESTListener(t *testing.T, handler, metrics http.Handler) string {
	t.Helper()
	const localAddr = "127.0.0.1:0"
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", localAddr)
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	s := server.New(handler, metrics, server.Options{
		Addr: listener.Addr().String(), APIListener: listener, HealthAddr: localAddr, MetricsAddr: localAddr,
		ShutdownTimeout: 3 * time.Second,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		require.NoError(t, <-done)
	})
	return listener.Addr().String()
}
