package postgresfixture

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

type rowQueryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func scanRows[T any](ctx context.Context, q rowQueryer, query string, scan func(*sql.Rows) (T, bool, error), args ...any) ([]T, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []T
	for rows.Next() {
		item, keep, err := scan(rows)
		if err != nil {
			return nil, err
		}
		if keep {
			out = append(out, item)
		}
	}
	return out, rows.Err()
}

func pruneEach[T any](candidates []T, name func(T) string, label string, drop func(T) (bool, error)) ([]string, error) {
	var dropped []string
	var errs []error
	for _, c := range candidates {
		ok, err := drop(c)
		if err != nil {
			if label != "" {
				err = fmt.Errorf("prune %s %s: %w", label, name(c), err)
			}
			errs = append(errs, err)
		}
		if ok {
			dropped = append(dropped, name(c))
		}
	}
	return dropped, errors.Join(errs...)
}

func (f Fixture) pruneWithConn(ctx context.Context, maxIdle time.Duration, kind string, run func(*sql.Conn) ([]string, error)) ([]string, error) {
	if maxIdle < 0 {
		return nil, fmt.Errorf("%s prune requires a nonnegative maxIdle", kind)
	}
	if f.Admin == nil {
		return nil, fmt.Errorf("fixture %s cleanup requires Admin", kind)
	}
	conn, err := f.Admin.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()
	return run(conn)
}

const (
	templatePrefix = "tabula_tpl_"
	stagePrefix    = "tabula_stg_"
	// usedMark prefixes the template's last-use time in UTC from the server.
	usedMark = "tabula fixture template; last used "
)

// stageName is the staging database protected by the publication lock.
func stageName(template string) string {
	return stagePrefix + strings.TrimPrefix(template, templatePrefix)
}

func databaseExists(ctx context.Context, conn *sql.Conn, name string) (bool, error) {
	var exists bool
	err := conn.QueryRowContext(ctx, "SELECT EXISTS(SELECT FROM pg_catalog.pg_database WHERE datname=$1)", name).Scan(&exists)
	return exists, err
}

// markUsed records the server time when a template is prepared for use.
func markUsed(ctx context.Context, conn *sql.Conn, template string) error {
	var stmt string
	if err := conn.QueryRowContext(ctx, `SELECT pg_catalog.format('COMMENT ON DATABASE %I IS %L', $1::text,
		$2::text || pg_catalog.to_char(pg_catalog.now() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'))`, template, usedMark).Scan(&stmt); err != nil {
		return err
	}
	_, err := conn.ExecContext(ctx, stmt)
	return err
}

const usageQuery = `SELECT d.datname, coalesce(pg_catalog.shobj_description(d.oid, 'pg_database'), ''), pg_catalog.now()
	FROM pg_catalog.pg_database AS d`

type pruneCandidate struct {
	name    string
	comment string
	now     time.Time
}

func (c pruneCandidate) eligible(maxIdle time.Duration) bool {
	if strings.HasPrefix(c.name, stagePrefix) {
		return true
	}
	stamp, ok := strings.CutPrefix(c.comment, usedMark)
	if !ok {
		return false
	}
	lastUsed, err := time.Parse(time.RFC3339Nano, stamp)
	return err == nil && lastUsed.Before(c.now.Add(-maxIdle))
}

// Prune drops cached templates whose last use is older than maxIdle and
// staging databases abandoned by interrupted builds, except the templates of
// keep. Prepare and both clone methods refresh the last-use mark. Prune takes
// the template lock exclusively before calling Backend.Drop. Templates with
// missing or invalid last-use marks are kept. Prune returns the names it
// dropped, including partial results if another drop failed. It also reaps
// process logins and leased clones observed idle for maxIdle. Its result
// contains only database names. PruneLoginRoles and PruneClones run the
// corresponding sweeps independently.
func (f Fixture) Prune(ctx context.Context, maxIdle time.Duration, keep ...Installation) ([]string, error) {
	if f.Admin == nil || f.Backend == nil {
		return nil, errors.New("fixture requires Admin and Backend")
	}
	if maxIdle <= 0 {
		return nil, errors.New("prune requires a positive maxIdle")
	}
	kept := map[string]bool{}
	for _, p := range keep {
		name, err := p.TemplateName()
		if err != nil {
			return nil, err
		}
		kept[name] = true
	}
	conn, err := f.Admin.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()
	dropped, cloneErr := pruneClones(ctx, conn, maxIdle)
	_, loginErr := pruneLogins(ctx, conn, maxIdle)
	candidates, err := pruneCandidates(ctx, conn)
	if err != nil {
		return dropped, errors.Join(cloneErr, loginErr, err)
	}
	templates, err := pruneEach(candidates, func(c pruneCandidate) string { return c.name }, "", func(c pruneCandidate) (bool, error) {
		if kept[c.name] || !c.eligible(maxIdle) {
			return false, nil
		}
		return f.pruneLocked(ctx, conn, c.name, maxIdle)
	})
	return append(dropped, templates...), errors.Join(cloneErr, loginErr, err)
}

func pruneCandidates(ctx context.Context, conn *sql.Conn) ([]pruneCandidate, error) {
	// Only these names can be produced by TemplateName and stageName.
	return scanRows(ctx, conn, usageQuery+` WHERE d.datname COLLATE "C" ~ '^tabula_(tpl|stg)_[0-9a-f]{48}$'`, func(rows *sql.Rows) (pruneCandidate, bool, error) {
		var c pruneCandidate
		err := rows.Scan(&c.name, &c.comment, &c.now)
		return c, true, err
	})
}

// Re-read this database under its template lock. A concurrent worker may
// have refreshed the template or removed the stage since the initial scan.
func (f Fixture) pruneLocked(ctx context.Context, conn *sql.Conn, name string, maxIdle time.Duration) (dropped bool, err error) {
	template := name
	if digest, stage := strings.CutPrefix(name, stagePrefix); stage {
		template = templatePrefix + digest
	}
	locked, err := tryExclusive(ctx, conn, template)
	if err != nil || !locked {
		return false, err
	}
	defer func() {
		if e := releaseLock(ctx, conn, unlockExclusive, template); e != nil {
			err = errors.Join(err, e)
		}
	}()
	var current pruneCandidate
	err = conn.QueryRowContext(ctx, usageQuery+` WHERE d.datname=$1`, name).Scan(&current.name, &current.comment, &current.now)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil || !current.eligible(maxIdle) {
		return false, err
	}
	if err := f.Backend.Drop(ctx, conn, name); err != nil {
		return false, err
	}
	return true, nil
}
