package tabula

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/0xJean/tabula/internal/pgstmt"
)

// TraceInfo identifies one statement execution for Tracer and Metrics hooks.
// Statement keys double as span names and metric labels.
type TraceInfo struct {
	Key    string
	Table  string
	Action string
	Scope  string
	Role   string
	// RawErrorDiagnostics permits the tracer to record the original error text.
	RawErrorDiagnostics bool
}

// Tracer starts and ends a span around each statement execution. Passed
// explicitly via RegistryConfig.Tracer or RunnerOptions.Tracer; nil disables tracing.
// Finish receives a diagnostic with the error class and SQLSTATE by default.
// With RawErrorDiagnostics enabled it receives the original error.
type Tracer interface {
	Start(ctx context.Context, info TraceInfo) (context.Context, func(rows int64, err error))
}

// Metrics observes latency, row count, and error class for each statement
// execution. Passed explicitly via RegistryConfig.Metrics or RunnerOptions.Metrics; nil disables metrics.
type Metrics interface {
	Observe(ctx context.Context, info TraceInfo, duration time.Duration, rows int64, errClass ErrorClass)
}

// ObserveMask identifies which observability signals a runner session handles
// itself so that a Registry skips duplicate emissions for those signals.
type ObserveMask uint8

const (
	ObserveTrace ObserveMask = 1 << iota
	ObserveMetrics
	ObserveLog
	// ObserveTag indicates the session tags statements with SQL comments and
	// needs StatementMeta propagated on the context even without other hooks.
	ObserveTag
)

// StatementMeta carries descriptor statement metadata from a Table or SQL
// binding down to a session-level Observer via context.
type StatementMeta struct {
	Key        string
	Table      string
	Action     string
	Scope      string
	SecretArgs []bool
	AllSecret  bool
	Quiet      bool
	Logger     *slog.Logger
	NoRowsOK   bool
}

type stmtMetaKey struct{}

// WithStatementMeta attaches descriptor statement metadata to ctx for a
// session-level Observer to consume.
func WithStatementMeta(ctx context.Context, meta StatementMeta) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, stmtMetaKey{}, meta)
}

// StatementMetaFrom extracts descriptor statement metadata previously attached
// with WithStatementMeta.
func StatementMetaFrom(ctx context.Context) (StatementMeta, bool) {
	if ctx == nil {
		return StatementMeta{}, false
	}
	m, ok := ctx.Value(stmtMetaKey{}).(StatementMeta)
	return m, ok
}

// traceDiagnostic carries only classifier output across the telemetry boundary.
// The optional category is a fixed Tabula sentinel, never a driver error.
type traceDiagnostic struct {
	class    ErrorClass
	state    string
	category error
}

func (e traceDiagnostic) Error() string    { return string(e.class) }
func (e traceDiagnostic) SQLState() string { return e.state }
func (e traceDiagnostic) Unwrap() error    { return e.category }

func (info TraceInfo) traceError(ctx context.Context, err error) error {
	if err == nil || info.RawErrorDiagnostics {
		return err
	}
	class, category := ClassifyError(ctx, err)
	return traceDiagnostic{class: class, state: SQLState(err), category: category}
}

func finishTelemetry(
	ctx context.Context,
	now func() time.Time, start time.Time,
	info TraceInfo,
	endTrace func(int64, error),
	metrics Metrics,
	ls *logState, logger *slog.Logger, sanitize func(error) string,
	role string,
	ev logEvent,
) {
	if !start.IsZero() {
		ev.duration = now().Sub(start)
	}
	if endTrace != nil {
		endTrace(ev.rows, info.traceError(ctx, ev.err))
	}
	if metrics != nil {
		var class ErrorClass
		if ev.err != nil {
			class, _ = ClassifyError(ctx, ev.err)
		}
		metrics.Observe(ctx, info, ev.duration, ev.rows, class)
	}
	if logger != nil && ls != nil {
		emitLog(ctx, ls, logger, sanitize, info.Scope, role, ev)
	}
}

type opSpan[S any] struct {
	reg         *Registry[S]
	logger      *slog.Logger
	info        TraceInfo
	start       time.Time
	endTrace    func(rows int64, err error)
	emitMetrics bool
	emitLog     bool
}

func (r *Registry[S]) startOp(
	ctx context.Context, override *slog.Logger, scope S,
	table, action string, meta stmtMeta, secretArgs []bool, sessionObserved ObserveMask,
) (context.Context, opSpan[S]) {
	var scopeStr string
	if r.scopeLog != nil {
		scopeStr = r.scopeLog(scope)
	}
	if sessionObserved != 0 {
		ctx = WithStatementMeta(ctx, StatementMeta{
			Key:        meta.key,
			Table:      table,
			Action:     action,
			Scope:      scopeStr,
			SecretArgs: secretArgs,
			AllSecret:  meta.secret,
			Quiet:      meta.quiet,
			Logger:     override,
		})
	}
	logger := r.effectiveLogger(override)
	logActive := sessionObserved&ObserveLog == 0 && logger != nil && r.log.level.Level() != LogOff
	traceActive := sessionObserved&ObserveTrace == 0 && r.tracer != nil
	metricsActive := sessionObserved&ObserveMetrics == 0 && r.metrics != nil
	if !logActive && !traceActive && !metricsActive {
		return ctx, opSpan[S]{}
	}
	info := TraceInfo{
		Key:                 meta.key,
		Table:               table,
		Action:              action,
		Scope:               scopeStr,
		RawErrorDiagnostics: r.rawErrorDiagnostics,
	}
	var start time.Time
	if logActive || metricsActive {
		start = r.log.now()
	}
	var endTrace func(int64, error)
	if traceActive {
		ctx, endTrace = r.tracer.Start(ctx, info)
	}
	return ctx, opSpan[S]{
		reg:         r,
		logger:      logger,
		info:        info,
		start:       start,
		endTrace:    endTrace,
		emitMetrics: metricsActive,
		emitLog:     logActive,
	}
}

func (s opSpan[S]) finish(
	ctx context.Context, query string, rows int64, err error,
	args []any, secretArg []bool, allSecret, quiet bool,
) {
	if s.reg == nil {
		return
	}
	var metrics Metrics
	if s.emitMetrics {
		metrics = s.reg.metrics
	}
	var logger *slog.Logger
	if s.emitLog {
		logger = s.logger
	}
	finishTelemetry(ctx, s.reg.log.now, s.start, s.info, s.endTrace, metrics, s.reg.log, logger, s.reg.errors.Sanitize, "", logEvent{
		key:       s.info.Key,
		table:     s.info.Table,
		action:    s.info.Action,
		sql:       query,
		rows:      rows,
		err:       err,
		args:      args,
		secretArg: secretArg,
		allSecret: allSecret,
		quiet:     quiet,
	})
}

// ObserverConfig configures a session-level Observer shared by driver runners.
type ObserverConfig struct {
	// RawErrorDiagnostics passes original errors to the statement tracer. Driver
	// messages can contain bound values. The default traces the class and SQLSTATE.
	RawErrorDiagnostics bool
	Role                string
	Tracer              Tracer
	Metrics             Metrics
	Log                 LogConfig
	// Sanitize supplies reviewed log text for errors. The default is the error class.
	Sanitize      func(error) string
	TagStatements bool
}

// Observer implements session-level tracing, metrics, structured logging and
// optional SQL comment tagging for both descriptor statements and hand-written
// inline SQL.
type Observer struct {
	rawErrorDiagnostics bool
	role                string
	tracer              Tracer
	metrics             Metrics
	log                 *logState
	sanitize            func(error) string
	tagSQL              bool
	signals             ObserveMask
}

// NewObserver constructs a session-level Observer from cfg. Returns nil when no
// observability signal or statement tagging is configured.
func NewObserver(cfg ObserverConfig) *Observer {
	var signals ObserveMask
	if cfg.Tracer != nil {
		signals |= ObserveTrace
	}
	if cfg.Metrics != nil {
		signals |= ObserveMetrics
	}
	var ls *logState
	if cfg.Log.Logger != nil && (cfg.Log.LevelVar != nil || cfg.Log.Level != LogOff) {
		ls = newLogState(cfg.Log)
		signals |= ObserveLog
	}
	if cfg.TagStatements {
		signals |= ObserveTag
	}
	if signals == 0 {
		return nil
	}
	if ls == nil {
		ls = newLogState(cfg.Log)
	}
	return &Observer{
		role:                cfg.Role,
		rawErrorDiagnostics: cfg.RawErrorDiagnostics,
		tracer:              cfg.Tracer,
		metrics:             cfg.Metrics,
		log:                 ls,
		sanitize:            cfg.Sanitize,
		tagSQL:              cfg.TagStatements,
		signals:             signals,
	}
}

// Signals reports which observability signals this Observer owns.
func (o *Observer) Signals() ObserveMask {
	if o == nil {
		return 0
	}
	return o.signals
}

// TagSQL returns query prefixed with `/* tabula:<key> */ ` when TagStatements
// is enabled. Key comes from descriptor metadata when present or from the
// normalized inline SQL fingerprint otherwise.
func (o *Observer) TagSQL(ctx context.Context, query string) string {
	if o == nil || !o.tagSQL {
		return query
	}
	if meta, ok := StatementMetaFrom(ctx); ok && meta.Key != "" {
		return TagSQL(query, meta.Key)
	}
	return TagSQL(query, "tabula.inline."+SQLFingerprint(query))
}

// TagSQL prefixes query with a sanitized `/* tabula:<key> */ ` comment.
func TagSQL(query, key string) string {
	if key == "" {
		return query
	}
	safe := strings.ReplaceAll(strings.ReplaceAll(key, "/*", "_"), "*/", "_")
	safe = strings.ReplaceAll(strings.ReplaceAll(safe, "\n", " "), "\r", " ")
	return "/* tabula:" + safe + " */ " + query
}

// Start begins observing one session-level statement execution and returns the
// updated context plus a finish callback that records row count and error.
func (o *Observer) Start(ctx context.Context, scopeLabel, query string, args []any) (context.Context, func(rows int64, err error)) {
	if o == nil || o.signals == 0 {
		return ctx, func(int64, error) {}
	}
	meta, hasMeta := StatementMetaFrom(ctx)
	key, action, table := meta.Key, meta.Action, meta.Table
	if !hasMeta || key == "" {
		key = "tabula.inline." + SQLFingerprint(query)
	}
	if action == "" {
		action = SQLAction(query)
	}
	scope := scopeLabel
	if scope == "" {
		scope = meta.Scope
	}
	info := TraceInfo{
		Key:                 key,
		Table:               table,
		Action:              action,
		Scope:               scope,
		Role:                o.role,
		RawErrorDiagnostics: o.rawErrorDiagnostics,
	}
	var activeLogger *slog.Logger
	if o.signals&ObserveLog != 0 && o.log.level.Level() != LogOff {
		activeLogger = o.log.logger
		if meta.Logger != nil {
			activeLogger = meta.Logger
		}
	}
	var start time.Time
	if activeLogger != nil || o.metrics != nil {
		start = o.log.now()
	}
	var endTrace func(int64, error)
	if o.tracer != nil {
		ctx, endTrace = o.tracer.Start(ctx, info)
	}
	return ctx, func(rows int64, err error) {
		if errors.Is(err, stopIteration) {
			err = nil
			if rows >= 0 {
				rows++
			}
		} else if hasMeta && meta.NoRowsOK {
			if errors.Is(err, sql.ErrNoRows) {
				err = nil
				rows = 0
			} else if err == nil && rows < 0 {
				rows = 1
			}
		}
		finishTelemetry(ctx, o.log.now, start, info, endTrace, o.metrics, o.log, activeLogger, o.sanitize, o.role, logEvent{
			key:       key,
			table:     table,
			action:    action,
			sql:       query,
			rows:      rows,
			err:       err,
			args:      args,
			secretArg: meta.SecretArgs,
			allSecret: meta.AllSecret,
			quiet:     meta.Quiet,
		})
	}
}

// SQLFingerprint returns a stable 12-character hex fingerprint of normalized
// PostgreSQL text. Literal values, numeric constants and numbered parameters
// are replaced by "?" so argument values never enter the fingerprint.
func SQLFingerprint(query string) string {
	var buf [128]pgstmt.Token
	toks, _ := pgstmt.LexInto(buf[:0], query, false)
	h := sha256.New()
	var scratch [256]byte
	out := scratch[:0]
	flush := func() {
		if len(out) > 0 {
			_, _ = h.Write(out)
			out = scratch[:0]
		}
	}
	writeByte := func(c byte) {
		if len(out) == len(scratch) {
			flush()
		}
		out = append(out, c)
	}
	writeStr := func(s string) {
		if len(out)+len(s) > len(scratch) {
			flush()
		}
		if len(s) > len(scratch) {
			_, _ = h.Write([]byte(s))
			return
		}
		out = append(out, s...)
	}
	for i := 0; i < len(toks); i++ {
		if i > 0 {
			writeByte(' ')
		}
		tok := toks[i]
		switch {
		case tok.Kind == pgstmt.Literal,
			tok.Kind == pgstmt.Symbol && len(tok.Text) > 1 && tok.Text[0] == '$':
			writeByte('?')
		case tok.Kind == pgstmt.Symbol && isNumericLiteral(tok.Text):
			for i+1 < len(toks) && toks[i+1].Kind == pgstmt.Symbol && isNumericLiteral(toks[i+1].Text) {
				i++
			}
			if i+2 < len(toks) && toks[i+1] == (pgstmt.Token{Kind: pgstmt.Symbol, Text: "."}) &&
				toks[i+2].Kind == pgstmt.Symbol && isNumericLiteral(toks[i+2].Text) {
				i += 2
				for i+1 < len(toks) && toks[i+1].Kind == pgstmt.Symbol && isNumericLiteral(toks[i+1].Text) {
					i++
				}
			}
			writeByte('?')
		default:
			writeStr(tok.Text)
		}
	}
	flush()
	var sum [sha256.Size]byte
	h.Sum(sum[:0])
	var hexBuf [12]byte
	hex.Encode(hexBuf[:], sum[:6])
	return string(hexBuf[:])
}

func isNumericLiteral(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// SQLAction infers a low-cardinality verb label from query for inline SQL
// telemetry ("select", "insert", "update", "delete", "merge", "values", "table", "with", or "sql").
func SQLAction(query string) string {
	var buf [128]pgstmt.Token
	toks, _ := pgstmt.LexInto(buf[:0], query, false)
	head := statementHeadIndex(toks, 0, len(toks))
	if head >= len(toks) || toks[head].Kind != pgstmt.Word {
		return "sql"
	}
	if toks[head].Text == "with" {
		var bodiesBuf [8]tokenSpan
		mainStart, mainEnd, _ := outerCommandSpan(toks, head, len(toks), bodiesBuf[:0])
		if mainStart < mainEnd {
			return toks[mainStart].Text
		}
		return "with"
	}
	if readCommand(toks[head].Text) || writeCommand(toks[head].Text) {
		return toks[head].Text
	}
	return "sql"
}
