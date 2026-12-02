package postgresfixture

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"slices"
	"time"
)

type Migration struct {
	Name    string
	Content []byte
}

type Installation struct {
	Revision   string
	Base       []byte
	Migrations []Migration
}

func (p Installation) validate() error {
	if p.Revision == "" {
		return errors.New("installation revision is required")
	}
	seen := map[string]bool{}
	for _, m := range p.Migrations {
		if m.Name == "" || seen[m.Name] {
			return fmt.Errorf("empty or duplicate migration %q", m.Name)
		}
		seen[m.Name] = true
	}
	return nil
}

func (p Installation) Through(name string) (Installation, error) {
	if err := p.validate(); err != nil {
		return Installation{}, err
	}
	for i, m := range p.Migrations {
		if m.Name == name {
			p.Migrations = slices.Clip(p.Migrations[:i+1])
			return p, nil
		}
	}
	return Installation{}, fmt.Errorf("unknown migration %q", name)
}

func hashPart(h hash.Hash, b []byte) {
	var n [8]byte
	binary.BigEndian.PutUint64(n[:], uint64(len(b)))
	_, _ = h.Write(n[:])
	_, _ = h.Write(b)
}

func (p Installation) TemplateName() (string, error) {
	if err := p.validate(); err != nil {
		return "", err
	}
	h := sha256.New()
	hashPart(h, []byte(p.Revision))
	hashPart(h, p.Base)
	for _, m := range p.Migrations {
		hashPart(h, []byte(m.Name))
		hashPart(h, m.Content)
	}
	return templatePrefix + hex.EncodeToString(h.Sum(nil)[:24]), nil
}

type Backend interface {
	Clone(ctx context.Context, admin *sql.Conn, source, target string) error
	Install(ctx context.Context, target string, plan Installation) error
	Drop(ctx context.Context, admin *sql.Conn, target string) error
}

type Fixture struct {
	Admin   *sql.DB
	Backend Backend
}

type Database struct {
	name    string
	fixture Fixture
	mark    string
}

func (d Database) Name() string { return d.name }

func (d Database) Drop(ctx context.Context) error {
	if d.fixture.Admin == nil {
		return errors.New("uninitialized fixture database")
	}
	conn, err := d.fixture.Admin.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	if d.mark != "" {
		return d.dropLeased(ctx, conn)
	}
	return d.fixture.Backend.Drop(ctx, conn, d.name)
}

func freshName(prefix string) (string, error) {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(b[:]), nil
}

const (
	lockExclusive   = "SELECT pg_catalog.pg_advisory_lock(pg_catalog.hashtextextended($1,0))"
	unlockExclusive = "SELECT pg_catalog.pg_advisory_unlock(pg_catalog.hashtextextended($1,0))"
	lockShared      = "SELECT pg_catalog.pg_advisory_lock_shared(pg_catalog.hashtextextended($1,0))"
	unlockShared    = "SELECT pg_catalog.pg_advisory_unlock_shared(pg_catalog.hashtextextended($1,0))"
)

func discardConn(conn *sql.Conn) {
	_ = conn.Raw(func(any) error { return driver.ErrBadConn })
}

func acquireLock(ctx context.Context, conn *sql.Conn, query, key string) error {
	_, err := conn.ExecContext(ctx, query, key)
	if err != nil {
		discardConn(conn)
	}
	return err
}

func tryExclusive(ctx context.Context, conn *sql.Conn, key string) (bool, error) {
	var locked bool
	err := conn.QueryRowContext(ctx, "SELECT pg_catalog.pg_try_advisory_lock(pg_catalog.hashtextextended($1,0))", key).Scan(&locked)
	if err != nil {
		discardConn(conn)
	}
	return locked, err
}

func releaseLock(ctx context.Context, conn *sql.Conn, query, key string) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	var unlocked bool
	err := conn.QueryRowContext(cleanup, query, key).Scan(&unlocked)
	if err != nil || !unlocked {
		discardConn(conn)
		return errors.Join(errors.New("fixture advisory lock was not released"), err)
	}
	return nil
}

func (f Fixture) Prepare(ctx context.Context, p Installation) error {
	return f.withPreparedTemplate(ctx, p, nil, nil)
}

func (f Fixture) Clone(ctx context.Context, p Installation) (Database, error) {
	return f.clone(ctx, p, nil)
}

func (f Fixture) clone(ctx context.Context, p Installation, login *LoginRole) (Database, error) {
	var db Database
	err := f.withPreparedTemplate(ctx, p, login, func(conn *sql.Conn, template string) error {
		name, err := freshName(clonePrefix)
		if err != nil {
			return err
		}
		if err := f.Backend.Clone(ctx, conn, template, name); err != nil {
			return err
		}
		db = Database{name: name, fixture: f}
		return nil
	})
	return db, err
}

func (f Fixture) withPreparedTemplate(ctx context.Context, p Installation, login *LoginRole, use func(*sql.Conn, string) error) error {
	if f.Admin == nil || f.Backend == nil {
		return errors.New("fixture requires Admin and Backend")
	}
	template, err := p.TemplateName()
	if err != nil {
		return err
	}
	conn, err := f.Admin.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	if login != nil {
		if err := login.checkCloneLease(ctx, conn); err != nil {
			return err
		}
	}
	if err := acquireLock(ctx, conn, lockShared, template); err != nil {
		return err
	}
	defer func() { _ = releaseLock(ctx, conn, unlockShared, template) }()
	if err := f.prepare(ctx, conn, template, p); err != nil {
		return err
	}
	if use != nil {
		return use(conn, template)
	}
	return nil
}

func (f Fixture) prepare(ctx context.Context, conn *sql.Conn, template string, p Installation) (err error) {
	stage := stageName(template)
	if err = acquireLock(ctx, conn, lockExclusive, stage); err != nil {
		return err
	}
	defer func() {
		if e := releaseLock(ctx, conn, unlockExclusive, stage); e != nil {
			err = errors.Join(err, e)
		}
	}()
	exists, err := databaseExists(ctx, conn, template)
	if err != nil {
		return err
	}
	if exists {
		return markUsed(ctx, conn, template)
	}
	if exists, err = databaseExists(ctx, conn, stage); err != nil {
		return err
	}
	if exists {
		if err = f.Backend.Drop(ctx, conn, stage); err != nil {
			return err
		}
	}
	if err = f.Backend.Clone(ctx, conn, "template0", stage); err != nil {
		return err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		err = errors.Join(err, f.Backend.Drop(cleanup, conn, stage))
	}()
	if err = f.Backend.Install(ctx, stage, p); err != nil {
		return err
	}
	if err = f.Backend.Clone(ctx, conn, stage, template); err != nil {
		return err
	}
	return markUsed(ctx, conn, template)
}
