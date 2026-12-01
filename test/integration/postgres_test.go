//go:build integration

package integration

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	_ "embed"
	"encoding/pem"
	"math/big"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/openshift-hyperfleet/hyperfleet-desire-store/internal/config"
	"github.com/openshift-hyperfleet/hyperfleet-desire-store/internal/database"
)

//go:embed roles.sql
var roles string

const (
	appRole           = "desire_store_app"
	migrationRole     = "desire_store_migrate"
	adminPassword     = "integration-admin"
	appPassword       = "integration-app"
	migrationPassword = "integration-migrate"
	passwordEnv       = "HYPERFLEET_DB_PASSWORD"
	localhost         = "localhost"
	postgresLoopback  = "127.0.0.1"
)

type fixture struct {
	container testcontainers.Container
	opts      config.Database
}

func postgresFixture(t *testing.T, extra ...testcontainers.ContainerCustomizer) fixture {
	t.Helper()
	t.Setenv("PGSERVICE", "")
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	provider, err := testcontainers.NewDockerProvider()
	require.NoError(t, err)
	host, err := provider.DaemonHost(ctx)
	require.NoError(t, err)
	require.NoError(t, provider.Close())
	require.Contains(t, []string{localhost, postgresLoopback}, host,
		"integration tests require a local Docker host reachable on the IPv4 loopback at 127.0.0.1")
	ca, cert, key := certificates(t, postgresLoopback)
	opts := []testcontainers.ContainerCustomizer{
		testcontainers.WithEnv(map[string]string{"POSTGRES_PASSWORD": adminPassword}),
		testcontainers.WithExposedPorts("5432/tcp"),
		loopbackPort(""),
		testcontainers.WithFiles(
			testcontainers.ContainerFile{HostFilePath: cert, ContainerFilePath: "/tmp/desire-server.crt", FileMode: 0o644},
			testcontainers.ContainerFile{HostFilePath: key, ContainerFilePath: "/tmp/desire-server.key", FileMode: 0o600},
			testcontainers.ContainerFile{
				Reader: strings.NewReader(roles), ContainerFilePath: "/docker-entrypoint-initdb.d/roles.sql", FileMode: 0o644,
			},
		),
		testcontainers.WithEntrypoint("sh", "-ec", `chown postgres:postgres /tmp/desire-server.key
			exec docker-entrypoint.sh postgres -c ssl=on \
				-c ssl_cert_file=/tmp/desire-server.crt -c ssl_key_file=/tmp/desire-server.key`),
		testcontainers.WithWaitStrategy(wait.ForLog("database system is ready to accept connections").WithOccurrence(2)),
	}
	ctr, err := testcontainers.Run(ctx, "docker.io/library/postgres:14.25", append(opts, extra...)...)
	testcontainers.CleanupContainer(t, ctr)
	require.NoError(t, err)
	actualHost, err := ctr.Host(ctx)
	require.NoError(t, err)
	require.Equal(t, host, actualHost)
	port, err := ctr.MappedPort(ctx, "5432/tcp")
	require.NoError(t, err)
	n, err := strconv.ParseUint(port.Port(), 10, 16)
	require.NoError(t, err)
	return fixture{container: ctr, opts: config.Database{
		Host: postgresLoopback, Port: uint16(n), Name: "desire_store",
		User: migrationRole, SSLMode: "verify-full", CAFile: ca,
	}}
}

// Docker can assign a different ephemeral port on restart. Hold the service
// endpoint constant so the recovery case tests PostgreSQL, not Docker NAT.
func restartablePort(t *testing.T) testcontainers.ContainerCustomizer {
	t.Helper()
	listen, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", net.JoinHostPort(postgresLoopback, "0"))
	require.NoError(t, err)
	_, port, err := net.SplitHostPort(listen.Addr().String())
	require.NoError(t, err)
	require.NoError(t, listen.Close())
	return loopbackPort(port)
}

func loopbackPort(port string) testcontainers.ContainerCustomizer {
	return testcontainers.WithHostConfigModifier(func(cfg *container.HostConfig) {
		cfg.PortBindings = network.PortMap{
			network.MustParsePort("5432/tcp"): {{HostIP: netip.MustParseAddr(postgresLoopback), HostPort: port}},
		}
	})
}

func (f fixture) migrate(t *testing.T) {
	t.Helper()
	t.Setenv(passwordEnv, migrationPassword)
	require.NoError(t, database.Migrate(t.Context(), f.opts))
}

func (f fixture) owner(t *testing.T) *pgx.Conn {
	t.Helper()
	return f.connect(t, f.opts.User, migrationPassword)
}

func (f fixture) connect(t *testing.T, role, password string) *pgx.Conn {
	t.Helper()
	t.Setenv(passwordEnv, password)
	opts := f.opts
	opts.User = role
	conn, err := database.Dial(t.Context(), opts)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close(conn)) })
	return conn
}

func (f fixture) runtime(t *testing.T, size int) *pgxpool.Pool {
	t.Helper()
	t.Setenv(passwordEnv, appPassword)
	opts := f.opts
	opts.User = appRole
	pool, err := database.OpenPool(t.Context(), opts, size)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return pool
}

func certificates(t *testing.T, host string) (caFile, certFile, keyFile string) {
	t.Helper()
	dir := t.TempDir()
	ca, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	server, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	now := time.Now()
	root := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Desire Store integration CA"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
		BasicConstraintsValid: true, IsCA: true, KeyUsage: x509.KeyUsageCertSign}
	leaf := &x509.Certificate{SerialNumber: big.NewInt(2), NotBefore: root.NotBefore, NotAfter: root.NotAfter,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	if ip := net.ParseIP(host); ip != nil {
		leaf.IPAddresses = []net.IP{ip}
	} else {
		leaf.DNSNames = []string{host}
	}
	rootDER, err := x509.CreateCertificate(rand.Reader, root, root, &ca.PublicKey, ca)
	require.NoError(t, err)
	leafDER, err := x509.CreateCertificate(rand.Reader, leaf, root, &server.PublicKey, ca)
	require.NoError(t, err)
	keyDER, err := x509.MarshalECPrivateKey(server)
	require.NoError(t, err)
	write := func(name, typ string, der []byte) string {
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der}), 0o600))
		return path
	}
	return write("ca.pem", "CERTIFICATE", rootDER), write("server.crt", "CERTIFICATE", leafDER),
		write("server.key", "EC PRIVATE KEY", keyDER)
}
