package repository

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/dbulashev/dasha/internal/testinfra/pgfake"
)

const protocolViolationCode = "08P01"

func TestInstanceUnavailable(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		err  func(t *testing.T) error
		want Unavailability // 0: not recognized
	}{
		// At connect, through getPool.
		{"connect 57P03", startupReject(cannotConnectNowCode), UnavailableStartingUp},
		{"connect 57P01", startupReject(adminShutdownCode), UnavailableStartingUp},
		{"connect 57P02", startupReject(crashShutdownCode), UnavailableStartingUp},
		{"connect 53300", startupReject(tooManyConnectionsCode), UnavailableNoConnections},
		{"connect 28P01", startupReject(invalidPasswordCode), 0},
		{"connect 28000", startupReject(invalidAuthorizationSpecCode), 0},
		{"connect 3D000", startupReject("3D000"), 0},
		{"connect 08P01", startupReject(protocolViolationCode), 0}, // PgBouncer: also a wrong password
		{"connect 08006", startupReject(connectionFailureCode), UnavailableNotResponding},
		{"connect refused", func(t *testing.T) error {
			return clusterPing(t.Context(), t, "postgres://dasha@"+pgfake.ClosedAddr(t)+"/postgres?sslmode=disable")
		}, UnavailableNotResponding},
		{"connect timeout", func(t *testing.T) error {
			return clusterPing(t.Context(), t, pgfake.Silent(t).DSN("disable"))
		}, UnavailableNotResponding},
		{"tls refused", func(t *testing.T) error {
			return clusterPing(t.Context(), t, pgfake.FailQuery(t, cannotConnectNowCode).DSN("require"))
		}, 0},
		{"connect canceled", func(t *testing.T) error {
			ctx, cancel := context.WithCancel(t.Context())
			time.AfterFunc(100*time.Millisecond, cancel)

			return clusterPing(ctx, t, pgfake.Silent(t).DSN("disable"))
		}, 0},

		// At connect, through a cluster's pgconn.Config with a stubbed network.
		{"host unreachable", dialFails(syscall.EHOSTUNREACH), UnavailableNotResponding},
		{"network unreachable", dialFails(syscall.ENETUNREACH), UnavailableNotResponding},
		{"dns not found", lookupFails(&net.DNSError{Err: "no such host", Name: "db.example", IsNotFound: true}), 0},
		{"dns timeout", lookupFails(&net.DNSError{Err: "i/o timeout", Name: "db.example", IsTimeout: true}), 0},

		// Mid-query.
		{"query 57P01", queryFail(adminShutdownCode), 0},
		{"query 57P02", queryFail(crashShutdownCode), 0},
		{"query 57P03", queryFail(cannotConnectNowCode), UnavailableStartingUp},
		{"query 53300", queryFail(tooManyConnectionsCode), UnavailableNoConnections},
		{"query 28P01", queryFail(invalidPasswordCode), 0},
		{"query 08P01", queryFail(protocolViolationCode), 0},
		{"query 08006", queryFail(connectionFailureCode), 0},
		{"query dropped", func(t *testing.T) error {
			return clusterPing(t.Context(), t, pgfake.DropQuery(t).DSN("disable"))
		}, 0},

		// Storage's pool carries no runtimeParams.
		{"storage connect 57P03", func(t *testing.T) error {
			return storagePing(t, pgfake.RejectStartup(t, cannotConnectNowCode).DSN("disable"))
		}, 0},
		{"storage connect 08006", func(t *testing.T) error {
			return storagePing(t, pgfake.RejectStartup(t, connectionFailureCode).DSN("disable"))
		}, 0},
		{"storage connect refused", func(t *testing.T) error {
			return storagePing(t, "postgres://dasha@"+pgfake.ClosedAddr(t)+"/postgres?sslmode=disable")
		}, 0},
		{"storage connect refused, cluster's application_name", func(t *testing.T) error {
			cfg, err := pgxpool.ParseConfig("postgres://dasha@" + pgfake.ClosedAddr(t) + "/postgres?sslmode=disable")
			if err != nil {
				t.Fatalf("ParseConfig: %v", err)
			}

			cfg.ConnConfig.RuntimeParams[applicationNameRtParam] = runtimeParams[applicationNameRtParam]
			AvoidClusterAppName(cfg.ConnConfig.RuntimeParams)

			pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
			if err != nil {
				t.Fatalf("pgxpool.NewWithConfig: %v", err)
			}
			defer pool.Close()

			return pool.Ping(t.Context())
		}, 0},

		// Without a connect error.
		{"query deadline", func(*testing.T) error { return fmt.Errorf("acquire | %w", context.DeadlineExceeded) }, 0},
		{"pool busy", func(*testing.T) error { return fmt.Errorf("%w | acquired 4 of 4", ErrPoolBusy) }, 0},
		{"other", func(*testing.T) error { return errors.New("boom") }, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			err := tc.err(t)
			if err == nil {
				t.Fatal("no error")
			}

			for _, e := range []error{err, fmt.Errorf("GetX | scan | %w", err)} {
				got, ok := InstanceUnavailable(e)
				if got != tc.want || ok != (tc.want != 0) {
					t.Errorf("InstanceUnavailable(%v) = %d, %t; want %d", e, got, ok, tc.want)
				}
			}
		})
	}
}

func startupReject(code string) func(*testing.T) error {
	return func(t *testing.T) error {
		return clusterPing(t.Context(), t, pgfake.RejectStartup(t, code).DSN("disable"))
	}
}

func queryFail(code string) func(*testing.T) error {
	return func(t *testing.T) error {
		return clusterPing(t.Context(), t, pgfake.FailQuery(t, code).DSN("disable"))
	}
}

func dialFails(errno syscall.Errno) func(*testing.T) error {
	return func(t *testing.T) error {
		return clusterConnect(t, func(cfg *pgconn.Config) {
			cfg.DialFunc = func(context.Context, string, string) (net.Conn, error) {
				return nil, &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", errno)} //nolint:exhaustruct
			}
		})
	}
}

func lookupFails(dnsErr *net.DNSError) func(*testing.T) error {
	return func(t *testing.T) error {
		return clusterConnect(t, func(cfg *pgconn.Config) {
			cfg.LookupFunc = func(context.Context, string) ([]string, error) { return nil, dnsErr }
		})
	}
}

// clusterPing connects the way a cluster pool does.
func clusterPing(ctx context.Context, t *testing.T, dsn string) error {
	t.Helper()

	pool, err := (&PgxPool{}).getPool(ctx, "pgfake", dsn) //nolint:exhaustruct
	if err != nil {
		t.Fatalf("getPool: %v", err)
	}
	defer pool.Close()

	pingCtx, cancel := context.WithTimeout(ctx, 2*poolConnectTimeout)
	defer cancel()

	return pool.Ping(pingCtx)
}

// clusterConnect is for failures a fake server cannot cause: getPool takes no
// DialFunc or LookupFunc, so the config is built with the same runtimeParams.
func clusterConnect(t *testing.T, stub func(*pgconn.Config)) error {
	t.Helper()

	cfg, err := pgconn.ParseConfig("postgres://dasha@db.example/postgres?sslmode=disable")
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}

	maps.Copy(cfg.RuntimeParams, runtimeParams)
	cfg.ConnectTimeout = poolConnectTimeout
	cfg.LookupFunc = func(context.Context, string) ([]string, error) { return []string{"192.0.2.1"}, nil }
	stub(cfg)

	conn, err := pgconn.ConnectConfig(t.Context(), cfg)
	if err == nil {
		_ = conn.Close(t.Context())
	}

	return err
}

// storagePing connects the way storage.connect does.
func storagePing(t *testing.T, dsn string) error {
	t.Helper()

	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatalf("pgxpool.New: %v", err)
	}
	defer pool.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 2*poolConnectTimeout)
	defer cancel()

	return pool.Ping(ctx)
}
