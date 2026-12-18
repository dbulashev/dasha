// Package pgfake is a PostgreSQL server that fails in one chosen way, so tests
// get the errors pgconn really produces instead of hand-built chains.
package pgfake

import (
	"fmt"
	"io"
	"net"
	"strconv"
	"sync"
	"syscall"
	"testing"

	"github.com/jackc/pgx/v5/pgproto3"
)

type behavior uint8

const (
	rejectStartup behavior = iota
	failQuery
	dropQuery
	silent
)

// Server answers N to SSLRequest and GSSEncRequest, like a server without TLS.
type Server struct {
	ln       net.Listener
	behavior behavior
	code     string

	mu     sync.Mutex
	closed bool
	conns  map[net.Conn]struct{}
	wg     sync.WaitGroup
}

// RejectStartup answers the startup message with a FATAL ErrorResponse.
func RejectStartup(t testing.TB, code string) *Server {
	t.Helper()

	return start(t, rejectStartup, code)
}

// FailQuery completes the startup and answers the first query with a FATAL
// ErrorResponse, then closes the connection.
func FailQuery(t testing.TB, code string) *Server {
	t.Helper()

	return start(t, failQuery, code)
}

// DropQuery completes the startup and closes the connection on the first query
// without a word.
func DropQuery(t testing.TB) *Server {
	t.Helper()

	return start(t, dropQuery, "")
}

// Silent accepts TCP and never answers.
func Silent(t testing.TB) *Server {
	t.Helper()

	return start(t, silent, "")
}

// ClosedAddr returns a local address that refuses connections. The port stays
// bound, but not listening, until the test ends, so no parallel listener on
// 127.0.0.1:0 gets it in the meantime.
func ClosedAddr(t testing.TB) string {
	t.Helper()

	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, syscall.IPPROTO_TCP)
	if err != nil {
		t.Fatalf("pgfake: socket: %v", err)
	}

	t.Cleanup(func() { _ = syscall.Close(fd) })

	if err := syscall.Bind(fd, &syscall.SockaddrInet4{Port: 0, Addr: [4]byte{127, 0, 0, 1}}); err != nil {
		t.Fatalf("pgfake: bind: %v", err)
	}

	sa, err := syscall.Getsockname(fd)
	if err != nil {
		t.Fatalf("pgfake: getsockname: %v", err)
	}

	in4, ok := sa.(*syscall.SockaddrInet4)
	if !ok {
		t.Fatalf("pgfake: getsockname: unexpected %T", sa)
	}

	return net.JoinHostPort("127.0.0.1", strconv.Itoa(in4.Port))
}

func start(t testing.TB, b behavior, code string) *Server {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("pgfake: listen: %v", err)
	}

	s := &Server{ln: ln, behavior: b, code: code, conns: make(map[net.Conn]struct{})}

	s.wg.Add(1)

	go s.accept()

	t.Cleanup(s.Close)

	return s
}

func (s *Server) Addr() string {
	return s.ln.Addr().String()
}

func (s *Server) DSN(sslmode string) string {
	return fmt.Sprintf("postgres://dasha@%s/postgres?sslmode=%s", s.Addr(), sslmode)
}

func (s *Server) Close() {
	_ = s.ln.Close()

	s.mu.Lock()
	s.closed = true
	for c := range s.conns {
		_ = c.Close()
	}
	s.mu.Unlock()

	s.wg.Wait()
}

func (s *Server) accept() {
	defer s.wg.Done()

	for {
		c, err := s.ln.Accept()
		if err != nil {
			return
		}

		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			_ = c.Close()

			return
		}
		s.conns[c] = struct{}{}
		s.mu.Unlock()

		s.wg.Add(1)

		go func() {
			defer s.wg.Done()
			defer s.forget(c)

			s.serve(c)
		}()
	}
}

func (s *Server) forget(c net.Conn) {
	_ = c.Close()

	s.mu.Lock()
	delete(s.conns, c)
	s.mu.Unlock()
}

func (s *Server) serve(c net.Conn) {
	if s.behavior == silent {
		_, _ = io.Copy(io.Discard, c)

		return
	}

	be := pgproto3.NewBackend(c, c)

	if !s.awaitStartup(c, be) {
		return
	}

	if s.behavior == rejectStartup {
		s.sendFatal(be)

		return
	}

	be.Send(&pgproto3.AuthenticationOk{})
	be.Send(&pgproto3.ParameterStatus{Name: "server_version", Value: "17.0"})
	be.Send(&pgproto3.ParameterStatus{Name: "client_encoding", Value: "UTF8"})
	be.Send(&pgproto3.ParameterStatus{Name: "standard_conforming_strings", Value: "on"})
	be.Send(&pgproto3.BackendKeyData{ProcessID: 1, SecretKey: []byte{0, 0, 0, 1}})
	be.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})

	if be.Flush() != nil {
		return
	}

	for {
		msg, err := be.Receive()
		if err != nil {
			return
		}

		switch msg.(type) {
		case *pgproto3.Query, *pgproto3.Parse, *pgproto3.Sync:
			if s.behavior == failQuery {
				s.sendFatal(be)
			}

			return
		case *pgproto3.Terminate:
			return
		}
	}
}

func (s *Server) awaitStartup(c net.Conn, be *pgproto3.Backend) bool {
	for {
		msg, err := be.ReceiveStartupMessage()
		if err != nil {
			return false
		}

		switch msg.(type) {
		case *pgproto3.StartupMessage:
			return true
		case *pgproto3.SSLRequest, *pgproto3.GSSEncRequest:
			if _, err := c.Write([]byte{'N'}); err != nil {
				return false
			}
		default:
			return false
		}
	}
}

func (s *Server) sendFatal(be *pgproto3.Backend) {
	be.Send(&pgproto3.ErrorResponse{ //nolint:exhaustruct
		Severity:            "FATAL",
		SeverityUnlocalized: "FATAL",
		Code:                s.code,
		Message:             "pgfake: " + s.code,
	})

	_ = be.Flush()
}
