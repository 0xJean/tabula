package tabula

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestViewNestedStructPrefixes(t *testing.T) {
	type jobPart struct {
		ID   int64  `db:"id"`
		Code string `db:"code"`
	}
	type groupPart struct {
		ID   int64  `db:"id"`
		Name string `db:"name,zero"`
	}
	type joinedRow struct {
		Job   jobPart   `db:"j_"`
		Group groupPart `db:"g_"`
		Total int64     `db:"total"`
	}

	reg := NewRegistry(RegistryConfig[customTenant]{})
	v := DefineView(reg, ViewSpec[joinedRow]{Name: "public.jobs_with_groups"})
	require.Equal(t, "j_id, j_code, g_id, g_name, total", v.Cols())

	q := DefineSQL[joinedRow, NoArgs](reg, SQLSpec{
		Name:  "jobs_with_groups_read",
		SQL:   "SELECT j.id AS j_id, j.code AS j_code, g.id AS g_id, g.name AS g_name, total FROM jobs j JOIN groups g ON g.id = j.group_id",
		Scope: ScopeByRLS(),
	})
	sess := &errSession{
		fakeSession: fakeSession{
			tenant: "t-1",
			eachRows: [][]any{
				{int64(11), "JOB-11", int64(22), "group-a", int64(500)},
			},
		},
	}
	rows, err := q.Bind(sess).All(t.Context(), NoArgs{})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, int64(11), rows[0].Job.ID)
	require.Equal(t, "JOB-11", rows[0].Job.Code)
	require.Equal(t, int64(22), rows[0].Group.ID)
	require.Equal(t, int64(500), rows[0].Total)
}

type fakeTracer struct {
	spans []struct {
		info TraceInfo
		rows int64
		err  error
	}
}

type traceCtxKey struct{}

func (f *fakeTracer) Start(ctx context.Context, info TraceInfo) (context.Context, func(int64, error)) {
	ctx = context.WithValue(ctx, traceCtxKey{}, info.Key)
	return ctx, func(rows int64, err error) {
		f.spans = append(f.spans, struct {
			info TraceInfo
			rows int64
			err  error
		}{info: info, rows: rows, err: err})
	}
}

type fakeMetrics struct {
	obs []struct {
		info     TraceInfo
		duration time.Duration
		rows     int64
		errClass ErrorClass
	}
}

func (m *fakeMetrics) Observe(_ context.Context, info TraceInfo, d time.Duration, rows int64, class ErrorClass) {
	m.obs = append(m.obs, struct {
		info     TraceInfo
		duration time.Duration
		rows     int64
		errClass ErrorClass
	}{info: info, duration: d, rows: rows, errClass: class})
}

func TestTracerAndMetricsHooks(t *testing.T) {
	tracer := &fakeTracer{}
	metrics := &fakeMetrics{}
	base := time.Date(2026, 11, 24, 0, 0, 0, 0, time.UTC)
	tick := 0
	reg := NewRegistry(RegistryConfig[customTenant]{
		ScopeID:  func(s customTenant) any { return string(s) },
		ScopeLog: func(s customTenant) string { return string(s) },
		Log: LogConfig{
			Now: func() time.Time {
				tick++
				return base.Add(time.Duration(tick) * 15 * time.Millisecond)
			},
		},
		Tracer:  tracer,
		Metrics: metrics,
	})
	tbl := Define(reg, TableSpec[customRow, int64]{Name: "public.custom_items"})

	var seenTraceKey any
	sess := &ctxCaptureSession{
		errSession: errSession{fakeSession: fakeSession{tenant: "t-7", execRows: 1}},
		onCtx:      func(ctx context.Context) { seenTraceKey = ctx.Value(traceCtxKey{}) },
	}
	rows := tbl.Bind(sess)

	require.NoError(t, rows.Insert(t.Context(), &customRow{Tenant: "t-7", Code: "ok", CreatedBy: "u", Version: 1}))
	require.Equal(t, "public.custom_items.insert", seenTraceKey)
	require.Len(t, tracer.spans, 1)
	require.Equal(t, TraceInfo{Key: "public.custom_items.insert", Table: "public.custom_items", Action: "insert", Scope: "t-7"}, tracer.spans[0].info)
	require.Equal(t, int64(1), tracer.spans[0].rows)
	require.NoError(t, tracer.spans[0].err)

	require.Len(t, metrics.obs, 1)
	require.Equal(t, 15*time.Millisecond, metrics.obs[0].duration)
	require.Equal(t, ErrorClass(""), metrics.obs[0].errClass)

	// Error populates ErrorClass on Metrics and err on Tracer.
	sess.scanErr = pgStateErr{"40P01", "deadlock"}
	_, err := rows.Get(t.Context(), 1)
	require.ErrorIs(t, err, ErrDeadlock)
	require.Len(t, metrics.obs, 2)
	require.Equal(t, ClassDeadlock, metrics.obs[1].errClass)
	require.Error(t, tracer.spans[1].err)
}

type ctxCaptureSession struct {
	errSession
	onCtx func(context.Context)
}

func (c *ctxCaptureSession) Returning(ctx context.Context, q string, args []any, dest ...any) error {
	c.onCtx(ctx)
	return c.errSession.Returning(ctx, q, args, dest...)
}
