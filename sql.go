package argus

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"net"
	"net/url"
	"regexp"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// OpenDB is sql.Open with each query recorded as a span of the request that ran it (pass the request's context:
// db.QueryContext(ctx, …)). driverName is the name the driver registered ("pgx", "postgres", "mysql", "sqlite3",
// "sqlserver", …). The SQL is recorded without its values; nothing else about the database changes.
func OpenDB(driverName, dsn string) (*sql.DB, error) {
	db, err := sql.Open(driverName, dsn)
	if err != nil {
		return nil, err
	}
	drv := db.Driver()
	_ = db.Close()
	var c driver.Connector
	if dc, ok := drv.(driver.DriverContext); ok {
		if c, err = dc.OpenConnector(dsn); err != nil {
			return nil, err
		}
	} else {
		c = dsnConnector{dsn, drv}
	}
	return sql.OpenDB(WrapConnector(c, driverName, dsn)), nil
}

// WrapConnector records the queries of connections from c (for drivers you open with a connector, such as
// pgx's stdlib.GetConnector): sql.OpenDB(argus.WrapConnector(c, "pgx", dsn)). dsn is only read for the database's
// name, host and port; it may be "".
func WrapConnector(c driver.Connector, driverName, dsn string) driver.Connector {
	info := dbInfo{system: systemOf(driverName)}
	info.namespace, info.host, info.port = parseDSN(dsn)
	return &connector{c, info}
}

type dsnConnector struct {
	dsn string
	drv driver.Driver
}

func (d dsnConnector) Connect(context.Context) (driver.Conn, error) { return d.drv.Open(d.dsn) }
func (d dsnConnector) Driver() driver.Driver                        { return d.drv }

func systemOf(driverName string) string {
	switch n := strings.ToLower(driverName); {
	case strings.Contains(n, "pgx") || strings.Contains(n, "postgres") || n == "pq":
		return "postgresql"
	case strings.Contains(n, "mysql"):
		return "mysql"
	case strings.Contains(n, "sqlite"):
		return "sqlite"
	case strings.Contains(n, "sqlserver") || strings.Contains(n, "mssql"):
		return "microsoft.sql_server"
	case strings.Contains(n, "oracle") || n == "godror":
		return "oracle.db"
	case strings.Contains(n, "clickhouse"):
		return "clickhouse"
	default:
		return "other_sql"
	}
}

var mysqlDSN = regexp.MustCompile(`@(?:tcp|unix)\(([^)]*)\)/([^?]*)`)

// parseDSN reads the database name, host and port of postgres://, mysql:// and sqlserver:// URLs, key=value
// strings (host= dbname=) and MySQL's user:pass@tcp(host:port)/db.
func parseDSN(dsn string) (db, host, port string) {
	if u, err := url.Parse(dsn); err == nil && u.Host != "" {
		host, port = u.Hostname(), u.Port()
		db = strings.TrimPrefix(u.Path, "/")
		if db == "" {
			db = u.Query().Get("database")
		}
		return
	}
	if m := mysqlDSN.FindStringSubmatch(dsn); m != nil {
		host, port, _ = net.SplitHostPort(m[1])
		if host == "" {
			host = m[1]
		}
		return m[2], host, port
	}
	for _, kv := range strings.Fields(dsn) {
		k, v, _ := strings.Cut(kv, "=")
		switch k {
		case "host":
			if !strings.HasPrefix(v, "/") {
				host = v
			}
		case "port":
			port = v
		case "dbname":
			db = v
		}
	}
	if strings.HasSuffix(dsn, ".db") || strings.HasPrefix(dsn, "file:") { // SQLite: a file
		db = strings.TrimPrefix(strings.SplitN(dsn, "?", 2)[0], "file:")
	}
	return
}

type dbInfo struct{ system, namespace, host, port string }

type connector struct {
	driver.Connector
	info dbInfo
}

func (c *connector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &conn_{conn, c.info}, nil
}

var (
	literals = regexp.MustCompile(`'(?:[^']|'')*'|\b\d+(?:\.\d+)?\b`)
	target   = regexp.MustCompile(`(?i)\b(?:from|into|update|join|table)\s+([\w."\x60\[\]]+)`)
)

// sanitize: the SQL without its literal values ('ada', 42 → ?).
func sanitize(q string) string {
	return truncate(literals.ReplaceAllString(q, "?"), 4096)
}

// begin starts a query's span, inside a request or a span of the app's only.
func (i dbInfo) begin(ctx context.Context, query string) (context.Context, trace.Span) {
	s := cur()
	if s == nil || !trace.SpanContextFromContext(ctx).IsValid() {
		return ctx, nil
	}
	op := strings.ToUpper(strings.SplitN(strings.TrimSpace(query), " ", 2)[0])
	name := op
	if m := target.FindStringSubmatch(query); m != nil {
		name += " " + strings.Trim(m[1], "\"`[]")
	} else if i.namespace != "" {
		name += " " + i.namespace
	}
	attrs := []attribute.KeyValue{attribute.String("db.system.name", i.system), attribute.String("db.operation.name", op)}
	if query != "" {
		attrs = append(attrs, attribute.String("db.query.text", sanitize(query)))
	}
	if i.namespace != "" {
		attrs = append(attrs, attribute.String("db.namespace", i.namespace))
	}
	if i.host != "" {
		attrs = append(attrs, attribute.String("server.address", i.host))
	}
	if i.port != "" {
		attrs = append(attrs, attribute.String("server.port", i.port))
	}
	return s.tracer.Start(ctx, name, trace.WithSpanKind(trace.SpanKindClient), trace.WithAttributes(attrs...))
}

func end(span trace.Span, err error) {
	if span == nil {
		return
	}
	if err != nil && !errors.Is(err, driver.ErrSkip) {
		span.SetStatus(codes.Error, err.Error())
		span.SetAttributes(attribute.String("error.type", typeName(err)))
	}
	span.End()
}

type conn_ struct {
	driver.Conn
	info dbInfo
}

func (c *conn_) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	e, ok := c.Conn.(driver.ExecerContext)
	if !ok {
		return nil, driver.ErrSkip // database/sql prepares it instead: recorded by the statement
	}
	ctx, span := c.info.begin(ctx, q)
	r, err := e.ExecContext(ctx, q, args)
	end(span, err)
	return r, err
}

func (c *conn_) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	qc, ok := c.Conn.(driver.QueryerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	ctx, span := c.info.begin(ctx, q)
	r, err := qc.QueryContext(ctx, q, args)
	end(span, err)
	return r, err
}

func (c *conn_) PrepareContext(ctx context.Context, q string) (driver.Stmt, error) {
	var st driver.Stmt
	var err error
	if pc, ok := c.Conn.(driver.ConnPrepareContext); ok {
		st, err = pc.PrepareContext(ctx, q)
	} else {
		st, err = c.Conn.Prepare(q)
	}
	if err != nil {
		return nil, err
	}
	return &stmt{st, q, c.info}, nil
}

func (c *conn_) Prepare(q string) (driver.Stmt, error) {
	return c.PrepareContext(context.Background(), q)
}

func (c *conn_) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if b, ok := c.Conn.(driver.ConnBeginTx); ok {
		return b.BeginTx(ctx, opts)
	}
	return c.Conn.Begin() //nolint:staticcheck // drivers without BeginTx
}

func (c *conn_) Ping(ctx context.Context) error {
	if p, ok := c.Conn.(driver.Pinger); ok {
		return p.Ping(ctx)
	}
	return nil
}

func (c *conn_) ResetSession(ctx context.Context) error {
	if r, ok := c.Conn.(driver.SessionResetter); ok {
		return r.ResetSession(ctx)
	}
	return nil
}

func (c *conn_) IsValid() bool {
	if v, ok := c.Conn.(driver.Validator); ok {
		return v.IsValid()
	}
	return true
}

func (c *conn_) CheckNamedValue(nv *driver.NamedValue) error {
	if ch, ok := c.Conn.(driver.NamedValueChecker); ok {
		return ch.CheckNamedValue(nv)
	}
	return driver.ErrSkip
}

type stmt struct {
	driver.Stmt
	query string
	info  dbInfo
}

func (s *stmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	ctx, span := s.info.begin(ctx, s.query)
	var r driver.Result
	var err error
	if e, ok := s.Stmt.(driver.StmtExecContext); ok {
		r, err = e.ExecContext(ctx, args)
	} else {
		r, err = s.Stmt.Exec(values(args)) //nolint:staticcheck // drivers without context
	}
	end(span, err)
	return r, err
}

func (s *stmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	ctx, span := s.info.begin(ctx, s.query)
	var r driver.Rows
	var err error
	if q, ok := s.Stmt.(driver.StmtQueryContext); ok {
		r, err = q.QueryContext(ctx, args)
	} else {
		r, err = s.Stmt.Query(values(args)) //nolint:staticcheck // drivers without context
	}
	end(span, err)
	return r, err
}

func (s *stmt) CheckNamedValue(nv *driver.NamedValue) error {
	if ch, ok := s.Stmt.(driver.NamedValueChecker); ok {
		return ch.CheckNamedValue(nv)
	}
	return driver.ErrSkip
}

func values(args []driver.NamedValue) []driver.Value {
	v := make([]driver.Value, len(args))
	for i, a := range args {
		v[i] = a.Value
	}
	return v
}
