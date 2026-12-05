//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/openshift-hyperfleet/hyperfleet-desire-store/internal/auth"
	"github.com/openshift-hyperfleet/hyperfleet-desire-store/internal/auth/authtest"
	"github.com/openshift-hyperfleet/hyperfleet-desire-store/internal/config"
	"github.com/openshift-hyperfleet/hyperfleet-desire-store/internal/metrics"
	"github.com/openshift-hyperfleet/hyperfleet-desire-store/internal/server"
	"github.com/stretchr/testify/require"
)

const (
	partition    = "mc-one"
	base         = "/api/hyperfleet/desire-store/v1/partitions/" + partition + "/desires"
	adapter      = "system:serviceaccount:hyperfleet:adapter"
	otherAdapter = "system:serviceaccount:hyperfleet:other-adapter"
	applier      = "system:serviceaccount:hyperfleet:applier"
	deleteBody   = `{"resource_id":"origin"}`
	unavailable  = "HYPERFLEET-SVC-002"
)

func applyBody(name string) string {
	return fmt.Sprintf(`{"resource_id":"origin","kubeContent":{"apiVersion":"v1","kind":"ConfigMap",`+
		`"metadata":{"name":%q,"namespace":"default"},"data":{"key":"value"}}}`, name)
}

type testAPI struct {
	http.Handler
	signer  *authtest.Signer
	metrics *metrics.Metrics
}

type mountOptions struct {
	logger *slog.Logger
}

func withMountLogger(logger *slog.Logger) func(*mountOptions) {
	return func(o *mountOptions) { o.logger = logger }
}

func mountAPI(t *testing.T, pool *pgxpool.Pool, acquire, operation time.Duration, opts ...func(*mountOptions)) testAPI {
	t.Helper()
	options := mountOptions{logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	for _, opt := range opts {
		opt(&options)
	}
	signer := authtest.NewSigner(t)
	jwt := signer.Options()
	cfg := config.Default()
	cfg.PartitionClaim, cfg.WristbandIssuer, cfg.WristbandAudience = jwt.PartitionClaim, jwt.Issuer, jwt.Audience
	cfg.WristbandJWKSURL, cfg.WristbandJWKSCAFile, cfg.WristbandAlgorithms = jwt.JWKSURL, jwt.JWKSCAFile, jwt.Algorithms
	cfg.SweeperIdentity, cfg.DBAcquireTimeout, cfg.DBOperationTimeout = authtest.SweeperID, acquire, operation
	m := metrics.New("test", "test")
	handler, closeValidator, err := server.NewAPI(t.Context(), cfg, pool, m, options.logger)
	require.NoError(t, err)
	t.Cleanup(closeValidator)
	return testAPI{Handler: handler, signer: signer, metrics: m}
}

func (a testAPI) token(t *testing.T, class auth.CallerClass, identity, boundPartition string) string {
	t.Helper()
	return a.signer.Sign(t, authtest.Claims(string(class), identity, boundPartition))
}

func (a testAPI) do(ctx context.Context, method, path, token, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set(auth.HeaderWristband, token)
	}
	r := httptest.NewRecorder()
	a.ServeHTTP(r, req)
	return r
}

// doHeaders also sets client-supplied headers, for requests that must not
// change the outcome: the service authenticates only from the Wristband.
func (a testAPI) doHeaders(ctx context.Context, method, path, token, body string, header http.Header,
) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for name, values := range header {
		req.Header[name] = values
	}
	if token != "" {
		req.Header.Set(auth.HeaderWristband, token)
	}
	r := httptest.NewRecorder()
	a.ServeHTTP(r, req)
	return r
}

func expect(t *testing.T, r *httptest.ResponseRecorder, status int, code string) map[string]any {
	t.Helper()
	require.Equal(t, status, r.Code, r.Body.String())
	if status == http.StatusNoContent {
		return nil
	}
	var doc map[string]any
	require.NoError(t, json.Unmarshal(r.Body.Bytes(), &doc))
	if code != "" {
		require.Equal(t, "application/problem+json", r.Header().Get("Content-Type"))
		require.Equal(t, code, doc["code"])
	}
	return doc
}

func TestMountedREST(t *testing.T) {
	f := postgresFixture(t)
	f.migrate(t)
	a := mountAPI(t, f.runtime(t, 2), time.Second, 5*time.Second)
	adapterToken := a.token(t, auth.ClassFleetScoped, adapter, partition)
	otherToken := a.token(t, auth.ClassFleetScoped, otherAdapter, partition)
	applierToken := a.token(t, auth.ClassRemoteApplier, applier, partition)
	sweeperToken := a.token(t, auth.ClassFleetScoped, authtest.SweeperID, partition)
	apply := base + "/apply::configmaps:default:demo"
	read := base + "/read::configmaps:default:demo"
	del := base + "/delete::configmaps:default:demo"
	do := func(method, path, token, body string) *httptest.ResponseRecorder {
		return a.do(t.Context(), method, path, token, body)
	}
	get := func(path string) map[string]any {
		t.Helper()
		return expect(t, do("GET", path, adapterToken, ""), 200, "")
	}
	expect(t, do("GET", strings.Replace(base, partition, "mc-other", 1), applierToken, ""), 403, "HYPERFLEET-AUZ-002")
	expect(t, do("PUT", apply, adapterToken, applyBody("demo")), 201, "")
	expect(t, do("PUT", apply, adapterToken, applyBody("demo")), 409, "HYPERFLEET-CNF-001")
	before := get(apply)
	status := `{"version":1,"status":{"conditions":[{"type":"Successful","status":"True",` +
		`"reason":"Applied","message":"applied","lastTransitionTime":"2026-11-30T00:00:00Z","observedGeneration":1}]}}`
	spec := `{"version":1,` + strings.TrimPrefix(strings.ReplaceAll(applyBody("demo"), `"value"`, `"changed"`), "{")
	expect(t, do("PUT", apply+"/status", adapterToken, status), 403, "HYPERFLEET-AUZ-001")
	require.Equal(t, before, get(apply))
	expect(t, do("PUT", apply, applierToken, spec), 403, "HYPERFLEET-AUZ-001")
	require.Equal(t, before, get(apply))
	// Forged client headers must not upgrade the caller or move its partition:
	// the Wristband alone decides the class, identity, and partition (ISO-3).
	forged := http.Header{}
	forged.Set("Authorization", "Bearer "+applierToken)
	forged.Set("X-Hf-Caller-Class", "remote-applier")
	forged.Set("X-Hf-Identity", applier)
	forged.Set("X-Hf-Partition", "mc-other")
	expect(t, a.doHeaders(t.Context(), "PUT", apply+"/status", adapterToken, status, forged), 403, "HYPERFLEET-AUZ-001")
	require.Equal(t, before, get(apply))
	expect(t, a.doHeaders(t.Context(), "GET", strings.Replace(apply, partition, "mc-other", 1),
		adapterToken, "", forged), 403, "HYPERFLEET-AUZ-002")
	expect(t, a.doHeaders(t.Context(), "GET", apply, "", "", forged), 401, "HYPERFLEET-AUT-001")
	expect(t, do("PUT", apply, otherToken, spec), 409, "HYPERFLEET-CNF-004")
	require.Equal(t, before, get(apply))
	expect(t, do("PUT", apply+"/status", applierToken, status), 204, "")
	after := get(apply)
	require.Equal(t, float64(2), after["version"])
	require.Equal(t, before["generation"], after["generation"])
	var submitted map[string]any
	require.NoError(t, json.Unmarshal([]byte(status), &submitted))
	require.Equal(t, submitted["status"], after["status"])
	problem := expect(t, do("PUT", apply+"/status", applierToken, status), 409, "HYPERFLEET-CNF-002")
	require.Equal(t, float64(1), problem["expected_version"])
	require.Equal(t, float64(2), problem["actual_version"])
	require.Equal(t, after, get(apply))
	expect(t, do("PUT", read, adapterToken, `{"resource_id":"origin","target_version":"v1"}`), 201, "")
	page1 := get(base + "?limit=1")
	cursor, ok := page1["next_cursor"].(string)
	require.True(t, ok)
	page2 := get(base + "?limit=1&cursor=" + url.QueryEscape(cursor))
	var items []map[string]any
	encoded, err := json.Marshal(page2["items"])
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(encoded, &items))
	require.Len(t, items, 1)
	require.Equal(t, "read", items[0]["type"])
	require.Equal(t, "v1", items[0]["target_version"])
	require.NotContains(t, items[0], "status")
	require.NotContains(t, items[0], "kubeContent")
	expect(t, do("DELETE", apply+"?version=2", sweeperToken, ""), 409, "HYPERFLEET-CNF-004")
	expect(t, do("PUT", del, sweeperToken, deleteBody), 201, "")
	expect(t, do("PUT", apply+"/status", applierToken, status), 404, "HYPERFLEET-NTF-001")
	require.Equal(t, adapter, get(read)["owner"])
	expect(t, do("DELETE", read+"?version=2", sweeperToken, ""), 409, "HYPERFLEET-CNF-002")
	expect(t, do("DELETE", read+"?version=1", sweeperToken, ""), 204, "")
	expect(t, do("DELETE", del+"?version=1", sweeperToken, ""), 204, "")
	// A DeleteDesire create supersedes the caller's ApplyDesire atomically.
	// An ApplyDesire create is refused while the delete is unconfirmed, and
	// recreates the desire once the Applier confirms it, retiring the
	// confirmed delete.
	pendingDel := base + "/delete::configmaps:default:pending"
	pendingApply := base + "/apply::configmaps:default:pending"
	expect(t, do("PUT", pendingApply, adapterToken, applyBody("pending")), 201, "")
	expect(t, do("PUT", pendingDel, adapterToken, deleteBody), 201, "")
	expect(t, do("PUT", pendingApply, adapterToken, applyBody("pending")), 409, "HYPERFLEET-CNF-003")
	confirmed := `{"version":1,"status":{"conditions":[{"type":"Successful","status":"True",` +
		`"reason":"Deleted","message":"deleted","lastTransitionTime":"2026-11-30T00:00:00Z","observedGeneration":1}]}}`
	expect(t, do("PUT", pendingDel+"/status", applierToken, confirmed), 204, "")
	expect(t, do("PUT", pendingApply, adapterToken, applyBody("pending")), 201, "")
	expect(t, do("GET", pendingDel, adapterToken, ""), 404, "HYPERFLEET-NTF-001")
	scrape := httptest.NewRecorder()
	a.metrics.Handler().ServeHTTP(scrape, httptest.NewRequest("GET", "/metrics", nil))
	require.Contains(t, scrape.Body.String(), "hyperfleet_desire_store_requests_total{")
	require.Contains(t, scrape.Body.String(), `status_code="409"`)
}

func TestListUsesExclusiveCursorWithinType(t *testing.T) {
	f := postgresFixture(t)
	f.migrate(t)
	a := mountAPI(t, f.runtime(t, 2), time.Second, time.Second)
	token := a.token(t, auth.ClassFleetScoped, adapter, partition)
	for _, name := range []string{"zebra", "ant", "moth"} {
		path := base + "/apply::configmaps:default:" + name
		expect(t, a.do(t.Context(), "PUT", path, token, applyBody(name)), http.StatusCreated, "")
	}
	ref := func(name string) map[string]any {
		return map[string]any{
			"type": "apply", "group": "", "resource": "configmaps", "namespace": "default",
			"name": name, "version": float64(1),
		}
	}
	path := base + "?limit=2&type=apply"
	first := expect(t, a.do(t.Context(), "GET", path, token, ""), http.StatusOK, "")
	require.Equal(t, []any{ref("ant"), ref("moth")}, first["items"])
	cursor, ok := first["next_cursor"].(string)
	require.True(t, ok)
	last := expect(t, a.do(t.Context(), "GET", path+"&cursor="+url.QueryEscape(cursor), token, ""), http.StatusOK, "")
	require.Equal(t, []any{ref("zebra")}, last["items"])
	require.NotContains(t, last, "next_cursor")
}

func TestDatabaseCapacity(t *testing.T) {
	f := postgresFixture(t)
	f.migrate(t)
	const (
		poolSize         = 2
		acquireTimeout   = 250 * time.Millisecond
		operationTimeout = 10 * time.Second
	)
	t.Run("pool saturation", func(t *testing.T) {
		a := mountAPI(t, f.runtime(t, poolSize), acquireTimeout, operationTimeout)
		first := a.token(t, auth.ClassFleetScoped, adapter, partition)
		second := a.token(t, auth.ClassFleetScoped, otherAdapter, partition)
		third := a.token(t, auth.ClassFleetScoped, "system:serviceaccount:hyperfleet:third", partition)
		blocked := startBlockedWrites(t, f, a, capacityWrite{"lock-aggregate-0", first},
			capacityWrite{"lock-aggregate-1", second})

		start := time.Now()
		expect(t, a.do(t.Context(), "GET", base, third, ""), http.StatusServiceUnavailable, unavailable)
		require.Less(t, time.Since(start), time.Second)
		waitForBlocked(t, blocked.observer, poolSize, blockedUpdateQuery)
		require.NoError(t, blocked.lock.Rollback(t.Context()))
		for range poolSize {
			expect(t, <-blocked.results, http.StatusOK, "")
		}
	})
	t.Run("per-caller fairness", func(t *testing.T) {
		a := mountAPI(t, f.runtime(t, poolSize), acquireTimeout, operationTimeout)
		first := a.token(t, auth.ClassFleetScoped, adapter, partition)
		second := a.token(t, auth.ClassFleetScoped, otherAdapter, partition)
		otherPartition := a.token(t, auth.ClassFleetScoped, adapter, "mc-other")
		otherPath := strings.Replace(base, partition, "mc-other", 1)
		blocked := startBlockedWrites(t, f, a, capacityWrite{"lock-fairness-0", first})

		expect(t, a.do(t.Context(), "GET", otherPath, otherPartition, ""), http.StatusServiceUnavailable, unavailable)
		expect(t, a.do(t.Context(), "GET", base, second, ""), http.StatusOK, "")
		require.NoError(t, blocked.lock.Rollback(t.Context()))
		expect(t, <-blocked.results, http.StatusOK, "")
	})
	t.Run("operation timeout", func(t *testing.T) {
		pool := f.runtime(t, poolSize)
		a := mountAPI(t, pool, acquireTimeout, time.Second)
		write := capacityWrite{"lock-operation-deadline-0", a.token(t, auth.ClassFleetScoped, adapter, partition)}
		blocked := startBlockedWrites(t, f, a, write)

		select {
		case r := <-blocked.results:
			expect(t, r, http.StatusServiceUnavailable, unavailable)
		case <-time.After(3 * time.Second):
			t.Fatal("operation did not return within its deadline and cleanup budget")
		}
		// pgx can spend up to 15 seconds discarding a canceled connection asynchronously.
		const poolRecoveryTimeout = 20 * time.Second
		require.Eventually(t, func() bool { return pool.Stat().AcquiredConns() == 0 },
			poolRecoveryTimeout, 50*time.Millisecond, "the timed-out write must release its connection")
		expect(t, a.do(t.Context(), "GET", write.path(), write.token, ""), http.StatusOK, "")
	})
}

const blockedUpdateQuery = `UPDATE desire_store.desires%`

type capacityWrite struct{ name, token string }

func (w capacityWrite) path() string { return base + "/apply::configmaps:default:" + w.name }

type blockedWrites struct {
	lock     pgx.Tx
	observer *pgx.Conn
	results  <-chan *httptest.ResponseRecorder
}

func startBlockedWrites(t *testing.T, f fixture, a testAPI, writes ...capacityWrite) blockedWrites {
	t.Helper()
	ctx := t.Context()
	names := make([][]byte, 0, len(writes))
	for _, write := range writes {
		expect(t, a.do(ctx, "PUT", write.path(), write.token, applyBody(write.name)), http.StatusCreated, "")
		names = append(names, []byte(write.name))
	}
	owner := f.owner(t)
	observer := f.connect(t, "postgres", adminPassword)
	lock, err := owner.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() {
		// Bounded and independent of test cancellation, so the fixture lock
		// still rolls back when the test context is already gone. A subtest
		// that rolled back itself reports ErrTxClosed; anything else is real.
		rollbackCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if rollbackErr := lock.Rollback(rollbackCtx); rollbackErr != nil && !errors.Is(rollbackErr, pgx.ErrTxClosed) {
			t.Errorf("fixture rollback failed: %v", rollbackErr)
		}
	})
	const lockRows = `SELECT name FROM desire_store.desires WHERE name = ANY($1::bytea[]) FOR UPDATE`
	_, err = lock.Exec(ctx, lockRows, names)
	require.NoError(t, err)
	results := make(chan *httptest.ResponseRecorder, len(writes))
	for _, write := range writes {
		update := `{"version":1,` + strings.TrimPrefix(applyBody(write.name), "{")
		go func() { results <- a.do(ctx, "PUT", write.path(), write.token, update) }()
	}
	waitForBlocked(t, observer, len(writes), blockedUpdateQuery)
	return blockedWrites{lock: lock, observer: observer, results: results}
}

func waitForBlocked(t *testing.T, observer *pgx.Conn, count int, queryPattern string) {
	t.Helper()
	require.Eventually(t, func() bool {
		ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
		defer cancel()
		var n int
		err := observer.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
			WHERE usename = $1 AND wait_event_type = 'Lock' AND state = 'active' AND query LIKE $2`,
			appRole, queryPattern).Scan(&n)
		return err == nil && n == count
	}, 3*time.Second, 10*time.Millisecond, "expected %d blocked queries matching %s", count, queryPattern)
}

func TestDatabaseRecovery(t *testing.T) {
	f := postgresFixture(t, restartablePort(t))
	f.migrate(t)
	a := mountAPI(t, f.runtime(t, 2), 500*time.Millisecond, time.Second)
	token := a.token(t, auth.ClassFleetScoped, adapter, partition)
	path := base + "/apply::configmaps:default:persisted"
	expect(t, a.do(t.Context(), "PUT", path, token, applyBody("persisted")), 201, "")
	want := expect(t, a.do(t.Context(), "GET", path, token, ""), 200, "")
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	require.NoError(t, f.container.Stop(ctx, new(5*time.Second)))
	start := time.Now()
	expect(t, a.do(t.Context(), "GET", path, token, ""), 503, unavailable)
	require.Less(t, time.Since(start), 3*time.Second)
	require.NoError(t, f.container.Start(ctx))
	port, err := f.container.MappedPort(ctx, "5432/tcp")
	require.NoError(t, err)
	require.Equal(t, fmt.Sprint(f.opts.Port), port.Port(), "database endpoint must not move during restart")
	require.Eventually(t, func() bool {
		return a.do(t.Context(), "GET", path, token, "").Code == 200
	}, 10*time.Second, 100*time.Millisecond)
	require.Equal(t, want, expect(t, a.do(t.Context(), "GET", path, token, ""), 200, ""))
}

// delaySelect runs a real database delay immediately before selected store
// queries, sharing their connection and context. It does not replace the store.
type delaySelect struct {
	selects int
	first   int
	delay   string
}

func (d *delaySelect) TraceQueryStart(ctx context.Context, conn *pgx.Conn,
	data pgx.TraceQueryStartData,
) context.Context {
	if strings.HasPrefix(data.SQL, "SELECT management_cluster") ||
		strings.HasPrefix(data.SQL, `SELECT "group", resource`) {
		d.selects++
		if d.selects >= d.first {
			// delay is a constant supplied by the test, not request input.
			_, _ = conn.PgConn().Exec(ctx, d.delay).ReadAll()
		}
	}
	return ctx
}

func (*delaySelect) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestDatabaseRequestBudgets(t *testing.T) {
	f := postgresFixture(t)
	f.migrate(t)
	pool := f.runtime(t, 2)
	seed := mountAPI(t, pool, time.Second, time.Second)
	adapterToken := seed.token(t, auth.ClassFleetScoped, adapter, partition)
	path := base + "/apply::configmaps:default:budget"
	expect(t, seed.do(t.Context(), "PUT", path, adapterToken, applyBody("budget")), 201, "")
	for _, tc := range []struct {
		name  string
		trace delaySelect
	}{
		{"list shares deadline across types", delaySelect{first: 1, delay: "SELECT pg_sleep(0.4)"}},
		{"conflict reports observed version without a second read", delaySelect{first: 2, delay: "SELECT pg_sleep(2)"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := pool.Config()
			cfg.ConnConfig.Tracer = &tc.trace
			traced, err := pgxpool.NewWithConfig(t.Context(), cfg)
			require.NoError(t, err)
			t.Cleanup(traced.Close)
			require.NoError(t, traced.Ping(t.Context()))
			a := mountAPI(t, traced, time.Second, 950*time.Millisecond)
			start := time.Now()
			if tc.trace.first == 1 {
				token := a.token(t, auth.ClassFleetScoped, adapter, partition)
				expect(t, a.do(t.Context(), "GET", base+"?type=apply", token, ""), 200, "")
				afterControl := tc.trace.selects
				start = time.Now()
				expect(t, a.do(t.Context(), "GET", base, token, ""), 503, unavailable)
				// The 503 must come from the shared deadline running out
				// during a later type query, not from an early checkout
				// failure, which would issue no query at all.
				require.GreaterOrEqual(t, tc.trace.selects-afterControl, 2,
					"the unfiltered list must reach a later type query before its deadline")
			} else {
				token := a.token(t, auth.ClassRemoteApplier, applier, partition)
				response := a.do(t.Context(), "PUT", path+"/status", token, `{"version":2,"status":{}}`)
				problem := expect(t, response, 409, "HYPERFLEET-CNF-002")
				require.Equal(t, float64(2), problem["expected_version"])
				require.Equal(t, float64(1), problem["actual_version"])
				require.Equal(t, 1, tc.trace.selects)
			}
			require.Less(t, time.Since(start), 2*time.Second)
		})
	}
}
