package storage

import (
	"context"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"sync"
)

const maxCachedStmtsPerConn = 256

// sqliteConnector wraps modernc.org/sqlite connections to provide:
//  1. Per-connection bounded prepared-statement caching for single-statement DML/queries,
//     avoiding repeated pure-Go sqlite3_prepare_v2 overhead on every execution.
//  2. Process-local write serialization (via a context-cancellable gate) so WAL readers
//     execute truly in parallel across pooled connections without triggering SQLITE_BUSY
//     lock-upgrade errors on concurrent write transactions.
type sqliteConnector struct {
	base      driver.Driver
	dsn       string
	writeGate chan struct{}
}

func newSQLiteConnector(base driver.Driver, dsn string) *sqliteConnector {
	return &sqliteConnector{
		base:      base,
		dsn:       dsn,
		writeGate: make(chan struct{}, 1),
	}
}

func (c *sqliteConnector) Connect(_ context.Context) (driver.Conn, error) {
	conn, err := c.base.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &cachedConn{
		base:      conn,
		writeGate: c.writeGate,
		stmts:     make(map[string]*cachedStmt, 64),
	}, nil
}

func (c *sqliteConnector) Driver() driver.Driver {
	return c.base
}

type cachedStmt struct {
	stmt  driver.Stmt
	inUse bool
}

type cachedConn struct {
	base         driver.Conn
	writeGate    chan struct{}
	stmts        map[string]*cachedStmt
	inTx         bool
	txHoldsWrite bool
	activeTx     *gatedTx
}

func (c *cachedConn) acquireWrite(ctx context.Context) error {
	select {
	case c.writeGate <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *cachedConn) releaseWrite() {
	<-c.writeGate
}

func (c *cachedConn) Prepare(query string) (driver.Stmt, error) {
	return c.base.Prepare(query)
}

func (c *cachedConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if prep, ok := c.base.(driver.ConnPrepareContext); ok {
		return prep.PrepareContext(ctx, query)
	}
	return c.base.Prepare(query)
}

func (c *cachedConn) Close() error {
	if c.activeTx != nil {
		c.activeTx.finish()
	}
	for q, entry := range c.stmts {
		_ = entry.stmt.Close()
		delete(c.stmts, q)
	}
	return c.base.Close()
}

func (c *cachedConn) ResetSession(_ context.Context) error {
	if c.inTx {
		return driver.ErrBadConn
	}
	return nil
}

func (c *cachedConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

type readOnlyTxKey struct{}

// WithReadOnlyTx marks a context so storage's WAL driver runs BeginTx without acquiring the
// process-local write gate, while keeping sql.TxOptions nil for compatibility with drivers
// (such as test metering wrappers) that do not implement driver.ConnBeginTx.
func WithReadOnlyTx(ctx context.Context) context.Context {
	return context.WithValue(ctx, readOnlyTxKey{}, true)
}

func isReadOnlyTx(ctx context.Context) bool {
	v, _ := ctx.Value(readOnlyTxKey{}).(bool)
	return v
}

func (c *cachedConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	holdWrite := !opts.ReadOnly && !isReadOnlyTx(ctx)
	if holdWrite {
		if err := c.acquireWrite(ctx); err != nil {
			return nil, err
		}
	}
	var (
		tx  driver.Tx
		err error
	)
	if beginner, ok := c.base.(driver.ConnBeginTx); ok {
		// modernc.org/sqlite rejects ReadOnly=true on BeginTx; pass ReadOnly=false to use
		// standard DEFERRED snapshot semantics while our writeGate handles read/write concurrency.
		driverOpts := opts
		driverOpts.ReadOnly = false
		tx, err = beginner.BeginTx(ctx, driverOpts)
	} else {
		tx, err = c.base.Begin()
	}
	if err != nil {
		if holdWrite {
			c.releaseWrite()
		}
		return nil, err
	}
	c.inTx = true
	c.txHoldsWrite = holdWrite
	gtx := &gatedTx{conn: c, base: tx, holdsWrite: holdWrite}
	c.activeTx = gtx
	return gtx, nil
}

func (c *cachedConn) Ping(ctx context.Context) error {
	if pinger, ok := c.base.(driver.Pinger); ok {
		return pinger.Ping(ctx)
	}
	return nil
}

func (c *cachedConn) CheckNamedValue(nv *driver.NamedValue) error {
	if checker, ok := c.base.(driver.NamedValueChecker); ok {
		return checker.CheckNamedValue(nv)
	}
	return driver.ErrSkip
}

func (c *cachedConn) borrowStmt(ctx context.Context, query string) (*cachedStmt, driver.Stmt, bool, error) {
	if entry, ok := c.stmts[query]; ok && !entry.inUse {
		entry.inUse = true
		return entry, entry.stmt, true, nil
	}
	stmt, err := c.PrepareContext(ctx, query)
	if err != nil {
		return nil, nil, false, err
	}
	// If another active cursor on this connection already owns the cached entry for this SQL,
	// use an uncached statement to avoid clobbering the live cursor.
	if _, exists := c.stmts[query]; exists {
		return nil, stmt, false, nil
	}
	if len(c.stmts) >= maxCachedStmtsPerConn {
		c.evictIdleStmts()
	}
	if len(c.stmts) < maxCachedStmtsPerConn {
		entry := &cachedStmt{stmt: stmt, inUse: true}
		c.stmts[query] = entry
		return entry, stmt, true, nil
	}
	return nil, stmt, false, nil
}

func (c *cachedConn) evictIdleStmts() {
	for q, entry := range c.stmts {
		if !entry.inUse {
			_ = entry.stmt.Close()
			delete(c.stmts, q)
		}
	}
}

func (c *cachedConn) releaseStmt(query string, entry *cachedStmt, stmt driver.Stmt, cached bool, err error) {
	if !cached {
		_ = stmt.Close()
		return
	}
	entry.inUse = false
	if err != nil && errors.Is(err, driver.ErrBadConn) {
		delete(c.stmts, query)
		_ = stmt.Close()
	}
}

func (c *cachedConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	readOnly, cacheable := classifySQL(query)
	holdWrite := !c.inTx && !readOnly
	if holdWrite {
		if err := c.acquireWrite(ctx); err != nil {
			return nil, err
		}
		defer c.releaseWrite()
	}
	if !cacheable {
		if !readOnly {
			// DDL or PRAGMA changes may invalidate prepared plans on this connection.
			c.evictIdleStmts()
		}
		if execer, ok := c.base.(driver.ExecerContext); ok {
			return execer.ExecContext(ctx, query, args)
		}
		return nil, driver.ErrSkip
	}
	entry, stmt, cached, err := c.borrowStmt(ctx, query)
	if err != nil {
		return nil, err
	}
	var res driver.Result
	if execer, ok := stmt.(driver.StmtExecContext); ok {
		res, err = execer.ExecContext(ctx, args)
	} else {
		vals, convErr := namedValuesToValues(args)
		if convErr != nil {
			c.releaseStmt(query, entry, stmt, cached, convErr)
			return nil, convErr
		}
		res, err = stmt.Exec(vals) //nolint:staticcheck // fallback for drivers without StmtExecContext
	}
	c.releaseStmt(query, entry, stmt, cached, err)
	return res, err
}

func (c *cachedConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	readOnly, cacheable := classifySQL(query)
	holdWrite := !c.inTx && !readOnly
	if holdWrite {
		if err := c.acquireWrite(ctx); err != nil {
			return nil, err
		}
	}
	if !cacheable {
		var (
			rows driver.Rows
			err  error
		)
		if queryer, ok := c.base.(driver.QueryerContext); ok {
			rows, err = queryer.QueryContext(ctx, query, args)
		} else {
			err = driver.ErrSkip
		}
		if err != nil {
			if holdWrite {
				c.releaseWrite()
			}
			return nil, err
		}
		if !holdWrite {
			return rows, nil
		}
		return &managedRows{base: rows, releaseWrite: c.releaseWrite}, nil
	}
	entry, stmt, cached, err := c.borrowStmt(ctx, query)
	if err != nil {
		if holdWrite {
			c.releaseWrite()
		}
		return nil, err
	}
	var rows driver.Rows
	if queryer, ok := stmt.(driver.StmtQueryContext); ok {
		rows, err = queryer.QueryContext(ctx, args)
	} else {
		vals, convErr := namedValuesToValues(args)
		if convErr != nil {
			c.releaseStmt(query, entry, stmt, cached, convErr)
			if holdWrite {
				c.releaseWrite()
			}
			return nil, convErr
		}
		rows, err = stmt.Query(vals) //nolint:staticcheck // fallback for drivers without StmtQueryContext
	}
	if err != nil {
		c.releaseStmt(query, entry, stmt, cached, err)
		if holdWrite {
			c.releaseWrite()
		}
		return nil, err
	}
	var relWrite func()
	if holdWrite {
		relWrite = c.releaseWrite
	}
	return &managedRows{
		base:         rows,
		releaseWrite: relWrite,
		releaseStmt: func() {
			c.releaseStmt(query, entry, stmt, cached, nil)
		},
	}, nil
}

type gatedTx struct {
	conn       *cachedConn
	base       driver.Tx
	holdsWrite bool
	once       sync.Once
}

func (t *gatedTx) finish() {
	t.once.Do(func() {
		t.conn.inTx = false
		t.conn.txHoldsWrite = false
		t.conn.activeTx = nil
		if t.holdsWrite {
			t.conn.releaseWrite()
		}
	})
}

func (t *gatedTx) Commit() error {
	defer t.finish()
	return t.base.Commit()
}

func (t *gatedTx) Rollback() error {
	defer t.finish()
	return t.base.Rollback()
}

type managedRows struct {
	base         driver.Rows
	releaseStmt  func()
	releaseWrite func()
	once         sync.Once
}

func (r *managedRows) Columns() []string {
	return r.base.Columns()
}

func (r *managedRows) Next(dest []driver.Value) error {
	err := r.base.Next(dest)
	if err == io.EOF {
		// Statement stays inUse until Close(), matching database/sql lifecycle.
		return err
	}
	return err
}

func (r *managedRows) Close() error {
	err := r.base.Close()
	r.once.Do(func() {
		if r.releaseStmt != nil {
			r.releaseStmt()
		}
		if r.releaseWrite != nil {
			r.releaseWrite()
		}
	})
	return err
}

func (r *managedRows) ColumnTypeDatabaseTypeName(index int) string {
	if t, ok := r.base.(driver.RowsColumnTypeDatabaseTypeName); ok {
		return t.ColumnTypeDatabaseTypeName(index)
	}
	return ""
}

func (r *managedRows) ColumnTypeNullable(index int) (nullable, ok bool) {
	if t, ok := r.base.(driver.RowsColumnTypeNullable); ok {
		return t.ColumnTypeNullable(index)
	}
	return false, false
}

func namedValuesToValues(args []driver.NamedValue) ([]driver.Value, error) {
	vals := make([]driver.Value, len(args))
	for i, arg := range args {
		if arg.Name != "" {
			return nil, errors.New("named parameters require StmtExecContext/StmtQueryContext")
		}
		vals[i] = arg.Value
	}
	return vals, nil
}

// classifySQL inspects a SQL string without allocating to determine whether it is
// strictly read-only and whether it is a single DML/SELECT statement safe to cache.
func classifySQL(query string) (readOnly bool, cacheable bool) {
	i := skipLeadingSQLSpaceAndComments(query)
	if i >= len(query) {
		return false, false
	}
	end := i
	for end < len(query) && isASCIIAlpha(query[end]) {
		end++
	}
	kw := strings.ToUpper(query[i:end])
	single := isSingleSQLStatement(query[i:])
	switch kw {
	case "SELECT":
		return true, single
	case "EXPLAIN":
		return true, false
	case "WITH":
		// Conservative: treat CTEs containing write verbs as writes.
		ro := !containsWriteVerb(query[end:])
		return ro, single
	case "INSERT", "UPDATE", "DELETE", "REPLACE":
		return false, single
	case "PRAGMA":
		// Read-only PRAGMAs have no '=' or '(' arguments (e.g., "PRAGMA page_size").
		rest := query[end:]
		if strings.IndexByte(rest, '=') == -1 && strings.IndexByte(rest, '(') == -1 && single {
			return true, false
		}
		return false, false
	default:
		return false, false
	}
}

func skipLeadingSQLSpaceAndComments(s string) int {
	i := 0
	for i < len(s) {
		switch {
		case s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r':
			i++
		case s[i] == '-' && i+1 < len(s) && s[i+1] == '-':
			i += 2
			for i < len(s) && s[i] != '\n' {
				i++
			}
		case s[i] == '/' && i+1 < len(s) && s[i+1] == '*':
			i += 2
			for i+1 < len(s) && !(s[i] == '*' && s[i+1] == '/') {
				i++
			}
			if i+1 < len(s) {
				i += 2
			} else {
				return len(s)
			}
		default:
			return i
		}
	}
	return i
}

// isSingleSQLStatement returns true if s contains no semicolon separating multiple
// statements (ignoring string literals, quoted identifiers, comments, and a trailing ';').
func isSingleSQLStatement(s string) bool {
	inSingle := false
	inDouble := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inSingle {
			if c == '\'' {
				if i+1 < len(s) && s[i+1] == '\'' {
					i++
					continue
				}
				inSingle = false
			}
			continue
		}
		if inDouble {
			if c == '"' {
				if i+1 < len(s) && s[i+1] == '"' {
					i++
					continue
				}
				inDouble = false
			}
			continue
		}
		switch c {
		case '\'':
			inSingle = true
		case '"':
			inDouble = true
		case '-':
			if i+1 < len(s) && s[i+1] == '-' {
				i += 2
				for i < len(s) && s[i] != '\n' {
					i++
				}
			}
		case '/':
			if i+1 < len(s) && s[i+1] == '*' {
				i += 2
				for i+1 < len(s) && !(s[i] == '*' && s[i+1] == '/') {
					i++
				}
				i++
			}
		case ';':
			// Only allow a trailing semicolon followed by whitespace/comments.
			rest := s[i+1:]
			return skipLeadingSQLSpaceAndComments(rest) >= len(rest)
		}
	}
	return true
}

func containsWriteVerb(s string) bool {
	upper := strings.ToUpper(s)
	for _, verb := range []string{"INSERT", "UPDATE", "DELETE", "REPLACE"} {
		idx := 0
		for {
			pos := strings.Index(upper[idx:], verb)
			if pos < 0 {
				break
			}
			start := idx + pos
			end := start + len(verb)
			beforeOK := start == 0 || !isSQLIdentChar(upper[start-1])
			afterOK := end == len(upper) || !isSQLIdentChar(upper[end])
			if beforeOK && afterOK {
				return true
			}
			idx = end
		}
	}
	return false
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func isSQLIdentChar(b byte) bool {
	return isASCIIAlpha(b) || (b >= '0' && b <= '9') || b == '_'
}
