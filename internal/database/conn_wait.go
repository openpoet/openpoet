package database

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"log"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jmoiron/sqlx"
)

// Connection-wait logging. Everything that writes shares one connection, so an
// operation that holds it for long delays all the others. database/sql only
// counts those waits; it does not say who waited nor behind whom. Here each
// operation is labelled with the function that called it, and a wait over
// slowConnWait is logged with the label, the duration and, for the write
// connection, the operation that held it when the wait began. Only function
// names and durations are logged: never the SQL nor its arguments.
//
// How: the methods below put a label in the context and delegate unchanged.
// database/sql hands that context to the driver connection's ResetSession at
// the moment the connection leaves the pool, which is when the wait ends.
// Calls that do not go through these methods are not measured, and hold the
// connection as "unlabelled".
const slowConnWait = time.Second

type connWaitKey struct{}

type connWait struct {
	pc       uintptr
	start    time.Time
	behind   uintptr
	acquired atomic.Bool
}

// connPool follows one sql.DB. holder is the last operation that took a
// connection: with a single connection, the one that has it.
type connPool struct {
	name   string
	single bool
	holder atomic.Uintptr
	logf   func(format string, args ...any)
}

// begin labels ctx with the function skip frames above the caller.
func (p *connPool) begin(ctx context.Context, skip int) (context.Context, *connWait) {
	var pcs [1]uintptr
	runtime.Callers(skip+2, pcs[:])
	w := &connWait{pc: pcs[0], start: time.Now(), behind: p.holder.Load()}
	return context.WithValue(ctx, connWaitKey{}, w), w
}

// taken runs when a connection is handed to the operation of ctx.
func (p *connPool) taken(ctx context.Context) {
	w, _ := ctx.Value(connWaitKey{}).(*connWait)
	if w == nil {
		p.holder.Store(0)
		return
	}
	// A context that outlives its call (derived for a nested one) is no wait.
	if w.acquired.Swap(true) {
		return
	}
	p.holder.Store(w.pc)
	p.report(w, "waited")
}

// end logs an operation that stopped waiting without getting a connection.
func (p *connPool) end(w *connWait, err error) {
	if err != nil && !w.acquired.Load() && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		p.report(w, "gave up after")
	}
}

func (p *connPool) report(w *connWait, what string) {
	waited := time.Since(w.start)
	if waited < slowConnWait {
		return
	}
	behind := ""
	if p.single {
		behind = " behind=" + opName(w.behind)
	}
	p.logf("[db-wait] %s connection: op=%s %s %s%s", p.name, opName(w.pc), what, waited.Round(time.Millisecond), behind)
}

func opName(pc uintptr) string {
	if pc == 0 {
		return "unlabelled"
	}
	frame, _ := runtime.CallersFrames([]uintptr{pc}).Next()
	name := frame.Function[strings.LastIndex(frame.Function, "/")+1:]
	if name == "" {
		return "unlabelled"
	}
	return name
}

// sqliteConn is what the SQLite driver's connection implements and
// database/sql looks for; embedding it keeps every fast path.
type sqliteConn interface {
	driver.Conn
	driver.ConnBeginTx
	driver.ConnPrepareContext
	driver.ExecerContext
	driver.QueryerContext
	driver.Pinger
	driver.SessionResetter
	driver.Validator
}

type trackedConn struct {
	sqliteConn
	pool *connPool
}

func (c *trackedConn) ResetSession(ctx context.Context) error {
	c.pool.taken(ctx)
	return c.sqliteConn.ResetSession(ctx)
}

type trackedConnector struct {
	driver driver.Driver
	dsn    string
	pool   *connPool
}

func (c *trackedConnector) Driver() driver.Driver { return c.driver }

func (c *trackedConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.driver.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	full, ok := conn.(sqliteConn)
	if !ok {
		return conn, nil // a driver without these methods: works, unmeasured
	}
	c.pool.taken(ctx)
	return &trackedConn{sqliteConn: full, pool: c.pool}, nil
}

// connectTracked is sqlx.Connect("sqlite", dsn) with wait logging.
func connectTracked(dsn, name string, single bool) (*sqlx.DB, *connPool, error) {
	registered, err := sql.Open("sqlite", dsn) // only to reach the registered driver
	if err != nil {
		return nil, nil, err
	}
	drv := registered.Driver()
	_ = registered.Close()
	pool := &connPool{name: name, single: single, logf: log.Printf}
	db := sqlx.NewDb(sql.OpenDB(&trackedConnector{driver: drv, dsn: dsn, pool: pool}), "sqlite")
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, nil, err
	}
	return db, pool, nil
}

// The methods below are sqlx's, labelled. A DB built by hand has no pool and
// goes straight to sqlx.

func (d *DB) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	if d.writePool == nil {
		return d.DB.ExecContext(ctx, query, args...)
	}
	ctx, w := d.writePool.begin(ctx, 1)
	res, err := d.DB.ExecContext(ctx, query, args...)
	d.writePool.end(w, err)
	return res, err
}

func (d *DB) SelectContext(ctx context.Context, dest any, query string, args ...any) error {
	if d.writePool == nil {
		return d.DB.SelectContext(ctx, dest, query, args...)
	}
	ctx, w := d.writePool.begin(ctx, 1)
	err := d.DB.SelectContext(ctx, dest, query, args...)
	d.writePool.end(w, err)
	return err
}

func (d *DB) GetContext(ctx context.Context, dest any, query string, args ...any) error {
	if d.writePool == nil {
		return d.DB.GetContext(ctx, dest, query, args...)
	}
	ctx, w := d.writePool.begin(ctx, 1)
	err := d.DB.GetContext(ctx, dest, query, args...)
	d.writePool.end(w, err)
	return err
}

func (d *DB) BeginTxx(ctx context.Context, opts *sql.TxOptions) (*sqlx.Tx, error) {
	if d.writePool == nil {
		return d.DB.BeginTxx(ctx, opts)
	}
	ctx, w := d.writePool.begin(ctx, 1)
	tx, err := d.DB.BeginTxx(ctx, opts)
	d.writePool.end(w, err)
	return tx, err
}

// readSelect and readGet run a query on the read pool. Reads only: the pool is
// query_only and sees the last committed state.
func (d *DB) readSelect(ctx context.Context, dest any, query string, args ...any) error {
	if d.readDB == nil {
		return d.SelectContext(ctx, dest, query, args...)
	}
	ctx, w := d.readPool.begin(ctx, 1)
	err := d.readDB.SelectContext(ctx, dest, query, args...)
	d.readPool.end(w, err)
	return err
}

func (d *DB) readGet(ctx context.Context, dest any, query string, args ...any) error {
	if d.readDB == nil {
		return d.GetContext(ctx, dest, query, args...)
	}
	ctx, w := d.readPool.begin(ctx, 1)
	err := d.readDB.GetContext(ctx, dest, query, args...)
	d.readPool.end(w, err)
	return err
}
