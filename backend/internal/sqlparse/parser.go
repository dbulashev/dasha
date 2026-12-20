package sqlparse

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"

	pgast "github.com/pganalyze/pg_query_go/v6"
	pgq "github.com/wasilibs/go-pgquery"
)

// Longer normalized texts are generated (mostly IN lists), not hand-written queries.
const (
	DefaultMaxQueryBytes = 100 * 1024
	DefaultCacheSize     = 1000
)

// Shown by pg_stat_statements instead of a text the caller may not see.
const insufficientPrivilege = "<insufficient privilege>"

// Left by pg_stat_statements when a text outgrows track_activity_query_size.
const truncationMark = "..."

// Zero fields fall back to the defaults.
type Config struct {
	MaxQueryBytes int
	CacheSize     int
	// Defaults to 1: every parse that finds the library's pool empty compiles
	// another libpg_query module and keeps it for the process lifetime.
	MaxParallel int
}

func (c Config) withDefaults() Config {
	if c.MaxQueryBytes <= 0 {
		c.MaxQueryBytes = DefaultMaxQueryBytes
	}

	if c.CacheSize <= 0 {
		c.CacheSize = DefaultCacheSize
	}

	if c.MaxParallel <= 0 {
		c.MaxParallel = 1
	}

	return c
}

type Error struct {
	Code string
	err  error
}

func (e *Error) Error() string {
	if e.err != nil {
		return fmt.Sprintf("%s: %v", e.Code, e.err)
	}

	return e.Code
}

func (e *Error) Unwrap() error { return e.err }

func ReasonOf(err error) string {
	if perr, ok := errors.AsType[*Error](err); ok {
		return perr.Code
	}

	return ReasonParseError
}

func reason(code string, err error) error { return &Error{Code: code, err: err} }

type parser struct {
	cfg     Config
	cache   *lru
	fpCache *lru
	sem     chan struct{}
}

func New(cfg Config) Parser {
	cfg = cfg.withDefaults()

	return &parser{
		cfg:     cfg,
		cache:   newLRU(cfg.CacheSize),
		fpCache: newLRU(cfg.CacheSize),
		sem:     make(chan struct{}, cfg.MaxParallel),
	}
}

// Unusable texts come back as *Error, never as a partial Statement: half of a
// clipped WHERE clause would produce a confidently wrong index.
func (p *parser) Parse(sql string) (Statement, error) {
	key := sha256.Sum256([]byte(sql))
	if e, ok := p.cache.get(key); ok {
		return e.st, e.err
	}

	st, err := p.parseUncached(sql)
	p.cache.put(key, st, err)

	return st, err
}

func (p *parser) parseUncached(sql string) (Statement, error) {
	if err := p.precheck(sql); err != nil {
		return Statement{}, err
	}

	text := sql

	tree, err := p.parseTree(text)
	if err != nil {
		if fixed := RestoreParamCasts(sql); fixed != sql {
			text = fixed
			tree, err = p.parseTree(text)
		}
	}

	if err != nil {
		return Statement{}, reason(ReasonParseError, err)
	}

	fp, err := p.fingerprint(text)
	if err != nil {
		return Statement{}, reason(ReasonParseError, err)
	}

	st := describe(tree)
	st.Fingerprint = fp

	return st, nil
}

func (p *parser) precheck(sql string) error {
	trimmed := strings.TrimSpace(sql)

	switch {
	case trimmed == "":
		return reason(ReasonEmpty, nil)
	case strings.Contains(trimmed, insufficientPrivilege):
		return reason(ReasonInsufficientPrivilege, nil)
	case len(sql) > p.cfg.MaxQueryBytes:
		return reason(ReasonTooLong, nil)
	case looksTruncated(trimmed):
		return reason(ReasonTruncated, nil)
	}

	return nil
}

// Texts differing only in constants, parameter numbering or whitespace share a fingerprint.
func (p *parser) Fingerprint(sql string) (string, error) {
	key := sha256.Sum256([]byte(sql))
	if e, ok := p.fpCache.get(key); ok {
		return e.st.Fingerprint, e.err
	}

	fp, err := p.fingerprintUncached(sql)
	p.fpCache.put(key, Statement{Fingerprint: fp}, err)

	return fp, err
}

func (p *parser) fingerprintUncached(sql string) (string, error) {
	if err := p.precheck(sql); err != nil {
		return "", err
	}

	fp, err := p.fingerprint(sql)
	if err != nil {
		if fixed := RestoreParamCasts(sql); fixed != sql {
			fp, err = p.fingerprint(fixed)
		}
	}

	if err != nil {
		return "", reason(ReasonParseError, err)
	}

	return fp, nil
}

func looksTruncated(sql string) bool {
	return strings.HasSuffix(strings.TrimRight(sql, "; \t\r\n"), truncationMark)
}

// parseTree and fingerprint are the only calls into the WASM parser. Both recover:
// a malformed statement must cost one query, not the whole report.
func (p *parser) parseTree(sql string) (tree *pgast.ParseResult, err error) {
	p.sem <- struct{}{}
	defer func() { <-p.sem }()
	defer func() {
		if r := recover(); r != nil {
			tree, err = nil, fmt.Errorf("parser panicked: %v", r)
		}
	}()

	return pgq.Parse(sql)
}

func (p *parser) fingerprint(sql string) (fp string, err error) {
	p.sem <- struct{}{}
	defer func() { <-p.sem }()
	defer func() {
		if r := recover(); r != nil {
			fp, err = "", fmt.Errorf("fingerprint panicked: %v", r)
		}
	}()

	return pgq.Fingerprint(sql)
}
