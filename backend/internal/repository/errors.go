package repository

import (
	"context"
	"errors"
	"net"
	"syscall"

	"github.com/jackc/pgx/v5/pgconn"
)

const (
	// lockNotAvailableCode is the SQLSTATE PostgreSQL reports when lock_timeout fires.
	lockNotAvailableCode = "55P03"
	// queryCanceledCode is what a server-side statement_timeout reports.
	queryCanceledCode = "57014"
)

// SQLSTATEs of a backend terminated by a shutdown: fast or smart stop, or the
// postmaster resetting after another backend crashed.
const (
	adminShutdownCode = "57P01"
	crashShutdownCode = "57P02"
)

// connectionFailureCode is what Odyssey answers a login with when it cannot
// reach the server behind it. Mid-query it means something else, so only a
// cluster connect counts. PgBouncer's 08P01 is not used: it also means a wrong
// password.
const connectionFailureCode = "08006"

// SQLSTATEs that separate "this role may not look" and "this server has no such
// object" from a genuine failure.
const (
	insufficientPrivilegeCode = "42501"
	undefinedTableCode        = "42P01"
	undefinedColumnCode       = "42703"
	undefinedFunctionCode     = "42883"
	invalidSchemaNameCode     = "3F000"
	// objectNotInPrerequisiteStateCode is what a statistics library outside shared_preload_libraries reports.
	objectNotInPrerequisiteStateCode = "55000"
)

// IsTimeout reports whether err is a query that outran its deadline rather than
// a server fault — the caller can then answer with a timeout status instead of
// a generic 500. Either side may end it: Dasha's own context deadline, or a
// statement_timeout set on the instance.
func IsTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}

	var pgErr *pgconn.PgError

	return errors.As(err, &pgErr) && pgErr.Code == queryCanceledCode
}

// IsLockTimeout reports whether PostgreSQL refused to wait for a lock, i.e. the
// object is held by another transaction (DDL, VACUUM FULL, an idle-in-transaction
// session).
func IsLockTimeout(err error) bool {
	var pgErr *pgconn.PgError

	return errors.As(err, &pgErr) && pgErr.Code == lockNotAvailableCode
}

type Unavailability uint8

const (
	UnavailableStartingUp    Unavailability = iota + 1 // 57P03; 57P01, 57P02 at connect
	UnavailableNoConnections                           // 53300
	UnavailableNotResponding                           // refused, unreachable, connect timeout, pooler's 08006
)

// A failed connect to storage never qualifies: then Dasha itself is down, not
// the instance.
func InstanceUnavailable(err error) (Unavailability, bool) {
	if errors.Is(err, context.Canceled) {
		return 0, false
	}

	var connErr *pgconn.ConnectError

	connecting := errors.As(err, &connErr)
	if connecting && !isClusterConnect(connErr) {
		return 0, false
	}

	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case cannotConnectNowCode:
			return UnavailableStartingUp, true
		case tooManyConnectionsCode:
			return UnavailableNoConnections, true
		// Mid-query a shutdown may be storage's: nothing tells its pool from a
		// cluster's there.
		case adminShutdownCode, crashShutdownCode:
			if !connecting {
				return 0, false
			}

			return UnavailableStartingUp, true
		case connectionFailureCode:
			if !connecting {
				return 0, false
			}

			return UnavailableNotResponding, true
		default:
			return 0, false
		}
	}

	// A DNS timeout is a net.Error with Timeout() too, so it must be ruled out
	// before the timeout check.
	var dnsErr *net.DNSError
	if !connecting || errors.As(err, &dnsErr) {
		return 0, false
	}

	var netErr net.Error

	switch {
	case errors.Is(err, context.DeadlineExceeded),
		errors.As(err, &netErr) && netErr.Timeout(),
		errors.Is(err, syscall.ECONNREFUSED),
		errors.Is(err, syscall.EHOSTUNREACH),
		errors.Is(err, syscall.ENETUNREACH):
		return UnavailableNotResponding, true
	default:
		return 0, false
	}
}

// AvoidClusterAppName keeps a pool that is not a cluster's from passing for one
// in isClusterConnect when its DSN or PGAPPNAME carries the same name.
func AvoidClusterAppName(rp map[string]string) {
	if rp[applicationNameRtParam] == runtimeParams[applicationNameRtParam] {
		rp[applicationNameRtParam] += " storage"
	}
}

// isClusterConnect tells a cluster pool's failed connect from storage's: only
// getPool stamps runtimeParams over the DSN, so only it carries Dasha's
// application_name.
func isClusterConnect(e *pgconn.ConnectError) bool {
	return e.Config != nil &&
		e.Config.RuntimeParams[applicationNameRtParam] == runtimeParams[applicationNameRtParam]
}
