package sqlcheck

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
)

type LoginRoleExpectation struct {
	Role     string
	MemberOf []string
	Schemas  []string
}

func CheckLoginRole(ctx context.Context, db *sql.DB, exp LoginRoleExpectation) ([]string, error) {
	if strings.TrimSpace(exp.Role) == "" {
		return nil, errors.New("sqlcheck.CheckLoginRole: Role is required")
	}
	schemas := exp.Schemas
	if len(schemas) == 0 {
		schemas = []string{"public"}
	}
	schemasJSON, err := scopeArray(schemas)
	if err != nil {
		return nil, fmt.Errorf("sqlcheck.CheckLoginRole schemas: %w", err)
	}
	expectedMembers := map[string]bool{}
	for _, m := range exp.MemberOf {
		if strings.TrimSpace(m) == "" {
			return nil, errors.New("sqlcheck.CheckLoginRole: empty role name in MemberOf")
		}
		expectedMembers[m] = true
	}

	return withReadTx(ctx, db, true, func(tx *sql.Tx) ([]string, error) {
		var canLogin, inherit, super, bypassRLS, createRole, createDB, repl bool
		err := tx.QueryRowContext(ctx, `
			SELECT rolcanlogin, rolinherit, rolsuper, rolbypassrls, rolcreaterole, rolcreatedb, rolreplication
			FROM pg_catalog.pg_roles WHERE rolname = $1`, exp.Role).Scan(
			&canLogin, &inherit, &super, &bypassRLS, &createRole, &createDB, &repl)
		if errors.Is(err, sql.ErrNoRows) {
			return []string{fmt.Sprintf("role %s: not found", exp.Role)}, nil
		}
		if err != nil {
			return nil, fmt.Errorf("read pg_roles for %s: %w", exp.Role, err)
		}

		var failures []string
		for _, attr := range []struct {
			bad bool
			msg string
		}{
			{!canLogin, "missing LOGIN attribute"},
			{inherit, "must be NOINHERIT"},
			{super, "must not have SUPERUSER"},
			{bypassRLS, "must not have BYPASSRLS"},
			{createRole, "must not have CREATEROLE"},
			{createDB, "must not have CREATEDB"},
			{repl, "must not have REPLICATION"},
		} {
			if attr.bad {
				failures = append(failures, fmt.Sprintf("role %s: %s", exp.Role, attr.msg))
			}
		}

		var hasInheritOption bool
		if err := tx.QueryRowContext(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM pg_catalog.pg_attribute
				WHERE attrelid = 'pg_catalog.pg_auth_members'::regclass
				  AND attname = 'inherit_option' AND NOT attisdropped
			)`).Scan(&hasInheritOption); err != nil {
			return nil, fmt.Errorf("check pg_auth_members.inherit_option: %w", err)
		}
		type memberRow struct {
			name          string
			inheritOption bool
		}
		memberSQL := `SELECT r.rolname, false FROM pg_catalog.pg_auth_members m
			JOIN pg_catalog.pg_roles r ON r.oid = m.roleid
			JOIN pg_catalog.pg_roles member ON member.oid = m.member
			WHERE member.rolname = $1 GROUP BY r.rolname`
		if hasInheritOption {
			memberSQL = strings.Replace(memberSQL, "false", "bool_or(m.inherit_option)", 1)
		}
		members, err := readRows(ctx, tx, memberSQL, func(r *sql.Rows) (memberRow, error) {
			var m memberRow
			return m, r.Scan(&m.name, &m.inheritOption)
		}, exp.Role)
		if err != nil {
			return nil, fmt.Errorf("read memberships for %s: %w", exp.Role, err)
		}
		actualMembers := map[string]bool{}
		for _, m := range members {
			actualMembers[m.name] = true
			if !expectedMembers[m.name] {
				failures = append(failures, fmt.Sprintf("role %s: unexpected membership in %s", exp.Role, m.name))
			}
			if m.inheritOption {
				failures = append(failures, fmt.Sprintf("role %s: membership in %s has INHERIT enabled", exp.Role, m.name))
			}
		}
		for m := range expectedMembers {
			if !actualMembers[m] {
				failures = append(failures, fmt.Sprintf("role %s: missing membership in %s", exp.Role, m))
			}
		}

		type directGrant struct{ schema, rel, col, priv string }
		grants, err := readRows(ctx, tx, `
			SELECT n.nspname, c.relname, '', a.privilege_type
			FROM pg_catalog.pg_class c
			JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
			CROSS JOIN LATERAL pg_catalog.aclexplode(c.relacl) AS a
			JOIN pg_catalog.pg_roles g ON g.oid = a.grantee
			WHERE c.relkind IN ('r', 'p', 'v', 'm', 'f')
			  AND n.nspname NOT IN ('pg_catalog', 'information_schema')
			  AND n.nspname NOT LIKE 'pg_toast%' AND g.rolname = $1
			UNION ALL
			SELECT n.nspname, c.relname, att.attname, a.privilege_type
			FROM pg_catalog.pg_attribute att
			JOIN pg_catalog.pg_class c ON c.oid = att.attrelid
			JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
			CROSS JOIN LATERAL pg_catalog.aclexplode(att.attacl) AS a
			JOIN pg_catalog.pg_roles g ON g.oid = a.grantee
			WHERE att.attnum > 0 AND NOT att.attisdropped
			  AND c.relkind IN ('r', 'p', 'v', 'm', 'f')
			  AND n.nspname NOT IN ('pg_catalog', 'information_schema')
			  AND n.nspname NOT LIKE 'pg_toast%' AND g.rolname = $1`,
			func(r *sql.Rows) (directGrant, error) {
				var g directGrant
				return g, r.Scan(&g.schema, &g.rel, &g.col, &g.priv)
			}, exp.Role)
		if err != nil {
			return nil, fmt.Errorf("read direct privileges for %s: %w", exp.Role, err)
		}
		for _, g := range grants {
			if g.col == "" {
				failures = append(failures, fmt.Sprintf("role %s: holds direct %s privilege on %s.%s", exp.Role, g.priv, g.schema, g.rel))
			} else {
				failures = append(failures, fmt.Sprintf("role %s: holds direct %s privilege on %s.%s(%s)", exp.Role, g.priv, g.schema, g.rel, g.col))
			}
		}

		type ownedObj struct{ kind, name string }
		owned, err := readRows(ctx, tx, `
			SELECT 'relation', n.nspname || '.' || c.relname
			FROM pg_catalog.pg_class c
			JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
			JOIN pg_catalog.pg_roles r ON r.oid = c.relowner
			WHERE r.rolname = $1 AND n.nspname NOT LIKE 'pg_toast%'
			UNION ALL
			SELECT 'schema', n.nspname
			FROM pg_catalog.pg_namespace n
			JOIN pg_catalog.pg_roles r ON r.oid = n.nspowner
			WHERE r.rolname = $1
			UNION ALL
			SELECT 'routine', n.nspname || '.' || p.proname
			FROM pg_catalog.pg_proc p
			JOIN pg_catalog.pg_namespace n ON n.oid = p.pronamespace
			JOIN pg_catalog.pg_roles r ON r.oid = p.proowner
			WHERE r.rolname = $1
			UNION ALL
			SELECT 'type', n.nspname || '.' || t.typname
			FROM pg_catalog.pg_type t
			JOIN pg_catalog.pg_namespace n ON n.oid = t.typnamespace
			JOIN pg_catalog.pg_roles r ON r.oid = t.typowner
			WHERE r.rolname = $1
			  AND t.typrelid = 0
			  AND NOT EXISTS (SELECT 1 FROM pg_catalog.pg_type e WHERE e.typarray = t.oid)
			UNION ALL
			SELECT 'database', d.datname
			FROM pg_catalog.pg_database d
			JOIN pg_catalog.pg_roles r ON r.oid = d.datdba
			WHERE r.rolname = $1 AND d.datname = current_database()`,
			func(r *sql.Rows) (ownedObj, error) {
				var o ownedObj
				return o, r.Scan(&o.kind, &o.name)
			}, exp.Role)
		if err != nil {
			return nil, fmt.Errorf("read owned objects for %s: %w", exp.Role, err)
		}
		for _, o := range owned {
			failures = append(failures, fmt.Sprintf("role %s: owns %s %s", exp.Role, o.kind, o.name))
		}

		type schemaCheck struct {
			name      string
			exists    bool
			canCreate bool
		}
		checkedSchemas, err := readRows(ctx, tx, `
			SELECT s.name, n.oid IS NOT NULL,
			       CASE WHEN n.oid IS NOT NULL THEN pg_catalog.has_schema_privilege($1::name, n.oid, 'CREATE') ELSE false END
			FROM pg_catalog.jsonb_array_elements_text($2::jsonb) AS s(name)
			LEFT JOIN pg_catalog.pg_namespace n ON n.nspname = s.name`,
			func(r *sql.Rows) (schemaCheck, error) {
				var c schemaCheck
				return c, r.Scan(&c.name, &c.exists, &c.canCreate)
			}, exp.Role, schemasJSON)
		if err != nil {
			return nil, fmt.Errorf("check schemas for %s: %w", exp.Role, err)
		}
		for _, sc := range checkedSchemas {
			if !sc.exists {
				failures = append(failures, fmt.Sprintf("schema %s: not found", sc.name))
			} else if sc.canCreate {
				failures = append(failures, fmt.Sprintf("role %s: has CREATE privilege on schema %s", exp.Role, sc.name))
			}
		}

		rolesToAudit := make([]string, 0, 1+len(exp.MemberOf))
		rolesToAudit = append(rolesToAudit, exp.Role)
		for _, m := range exp.MemberOf {
			if m != exp.Role {
				rolesToAudit = append(rolesToAudit, m)
			}
		}
		rolesJSON, err := scopeArray(rolesToAudit)
		if err != nil {
			return nil, fmt.Errorf("sqlcheck.CheckLoginRole roles: %w", err)
		}
		type fnPriv struct{ role, fn string }
		dynFuncs, err := readRows(ctx, tx, `
			SELECT r.rolname, n.nspname || '.' || p.proname || '(' || pg_catalog.pg_get_function_identity_arguments(p.oid) || ')'
			FROM pg_catalog.jsonb_array_elements_text($1::jsonb) AS target(name)
			JOIN pg_catalog.pg_roles r ON r.rolname = target.name
			JOIN pg_catalog.pg_proc p ON (
				(p.pronamespace = 'pg_catalog'::regnamespace AND p.proname IN (
					'query_to_xml', 'query_to_xmlschema', 'query_to_xml_and_xmlschema',
					'cursor_to_xml', 'cursor_to_xmlschema'
				))
				OR p.proname IN (
					'dblink', 'dblink_exec', 'dblink_send_query', 'dblink_open', 'dblink_connect', 'dblink_connect_u'
				)
			)
			JOIN pg_catalog.pg_namespace n ON n.oid = p.pronamespace
			WHERE pg_catalog.has_function_privilege(r.oid, p.oid, 'EXECUTE')`,
			func(r *sql.Rows) (fnPriv, error) {
				var f fnPriv
				return f, r.Scan(&f.role, &f.fn)
			}, rolesJSON)
		if err != nil {
			return nil, fmt.Errorf("check dynamic SQL function privileges for %s: %w", exp.Role, err)
		}
		for _, f := range dynFuncs {
			failures = append(failures, fmt.Sprintf("role %s: has EXECUTE privilege on dynamic SQL function %s", f.role, f.fn))
		}

		slices.Sort(failures)
		return failures, nil
	})
}
