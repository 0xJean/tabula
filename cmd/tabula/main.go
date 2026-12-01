// Command tabula verifies SQL and PostgreSQL authorization. Run tabula --help
// for the command list and tabula <command> -h for its flags. Database commands
// accept TABULA_DSN. See docs/AUTHORIZATION.md for the configuration formats.
package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	_ "github.com/lib/pq"

	"github.com/0xJean/tabula"
	"github.com/0xJean/tabula/sqlcheck"
)

func main() {
	os.Exit(run(context.Background(), os.Args[1:], os.Stdout, os.Stderr))
}

type command struct {
	name, summary string
	run           func(context.Context, string, []string, io.Writer, io.Writer) int
}

func commands() []command {
	return []command{
		{"check", "Prepare and explain statements from a SQL snapshot.", runCheck},
		{"check-rls", "Check row-level security settings on tables.", runCheckRLS},
		{"check-login-role", "Verify login role hygiene (NOINHERIT, memberships, grants, ownership, CREATE).", runCheckLoginRole},
		{"inventory", "Collect SQL call sites and their role assignments from Go source.", runAudit},
		{"verify-roles", "Prepare and explain each role's workload.", runAudit},
		{"grants", "Compare direct grants with a manifest and report reconciliation SQL.", runAudit},
		{"minimize", "Trial grant removals in a rolled-back transaction.", runAudit},
		{"catalog", "Snapshot the PostgreSQL authorization catalog or compare saved snapshots.", runAudit},
		{"check-policies", "Classify installed policies using application rules.", runAudit},
		{"check-coverage", "Check RLS command coverage for a role workload.", runAudit},
		{"test-rls", "Run a role and scope matrix against expected rows or denials.", runAudit},
	}
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printUsage(stderr)
		return 2
	}
	switch args[0] {
	case "-h", "--help", "help":
		printUsage(stdout)
		return 0
	}
	for _, c := range commands() {
		if args[0] == c.name {
			return c.run(ctx, c.name, args[1:], stdout, stderr)
		}
	}
	_, _ = fmt.Fprintf(stderr, "tabula: unknown subcommand %q\n", args[0])
	printUsage(stderr)
	return 2
}

func printUsage(w io.Writer) {
	_, _ = fmt.Fprintln(w, "Usage: tabula <command> [flags]")
	for _, c := range commands() {
		_, _ = fmt.Fprintf(w, "  tabula %-15s %s\n", c.name, c.summary)
	}
	_, _ = fmt.Fprintln(w, "Use tabula <command> -h for flags.")
}

func flagExitCode(err error) int {
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	return 2
}

func runDBCheck(
	ctx context.Context,
	name string,
	args []string,
	stdout, stderr io.Writer,
	setup func(*flag.FlagSet),
	validate func() error,
	check func(context.Context, *sql.DB) (failures []string, failSummary, okMsg string, err error),
) int {
	prefix := "tabula " + name
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	dsn := fs.String("dsn", "", "PostgreSQL DSN (defaults to TABULA_DSN)")
	setup(fs)
	if err := fs.Parse(args); err != nil {
		return flagExitCode(err)
	}
	if *dsn == "" {
		*dsn = os.Getenv("TABULA_DSN")
	}
	if *dsn == "" {
		_, _ = fmt.Fprintf(stderr, "%s: --dsn (or TABULA_DSN) is required\n", prefix)
		return 2
	}
	if validate != nil {
		if err := validate(); err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: %v\n", prefix, err)
			return 2
		}
	}
	db, err := openDB(ctx, *dsn, prefix, stderr)
	if err != nil {
		return 2
	}
	defer func() { _ = db.Close() }()
	failures, failSummary, okMsg, err := check(ctx, db)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", prefix, err)
		return 2
	}
	if len(failures) > 0 {
		for _, f := range failures {
			_, _ = fmt.Fprintln(stderr, f)
		}
		_, _ = fmt.Fprintf(stderr, "%s: %s\n", prefix, failSummary)
		return 1
	}
	_, _ = fmt.Fprintf(stdout, "%s: %s\n", prefix, okMsg)
	return 0
}

func runCheck(ctx context.Context, name string, args []string, stdout, stderr io.Writer) int {
	var (
		snapshotPath, role *string
		defs               []tabula.Definition
		totalStmts         int
	)
	return runDBCheck(ctx, name, args, stdout, stderr,
		func(fs *flag.FlagSet) {
			snapshotPath = fs.String("snapshot", "", "path to a sqlcheck snapshot file")
			role = fs.String("role", "", "optional PostgreSQL role to SET LOCAL ROLE before PREPARE/EXPLAIN")
		},
		func() error {
			if *snapshotPath == "" {
				return errors.New("--snapshot is required")
			}
			raw, err := os.ReadFile(*snapshotPath)
			if err != nil {
				return fmt.Errorf("read snapshot: %w", err)
			}
			defs, err = sqlcheck.ParseSnapshot(string(raw))
			if err != nil {
				return fmt.Errorf("parse snapshot: %w", err)
			}
			for _, d := range defs {
				totalStmts += len(d.Statements)
			}
			if totalStmts == 0 {
				return errors.New("snapshot contains no statements")
			}
			return nil
		},
		func(ctx context.Context, db *sql.DB) ([]string, string, string, error) {
			failures, err := sqlcheck.VerifyStatements(ctx, db, defs, *role)
			if err != nil {
				return nil, "", "", fmt.Errorf("verify statements: %w", err)
			}
			okMsg := fmt.Sprintf("%d statements across %d tables verified", totalStmts, len(defs))
			if *role != "" {
				okMsg += " as role " + *role
			}
			return failures, fmt.Sprintf("%d of %d statements failed", len(failures), totalStmts), okMsg, nil
		},
	)
}

func runCheckRLS(ctx context.Context, name string, args []string, stdout, stderr io.Writer) int {
	var (
		schema, tablesCSV, forbidCSV *string
		force, restrictive           *bool
	)
	return runDBCheck(ctx, name, args, stdout, stderr,
		func(fs *flag.FlagSet) {
			schema = fs.String("schema", "public", "PostgreSQL schema to audit")
			tablesCSV = fs.String("tables", "", "comma-separated table names that must have RLS enabled (default: all RLS tables in schema)")
			force = fs.Bool("force", true, "require FORCE ROW LEVEL SECURITY")
			restrictive = fs.Bool("restrictive", false, "require at least one RESTRICTIVE policy per table")
			forbidCSV = fs.String("forbid-roles", "", "comma-separated role names forbidden from appearing directly in policies")
		},
		nil,
		func(ctx context.Context, db *sql.DB) ([]string, string, string, error) {
			failures, err := sqlcheck.CheckRLS(ctx, db, sqlcheck.RLSExpectation{
				Schema:               *schema,
				Tables:               splitCSV(*tablesCSV),
				RequireForce:         *force,
				RequireRestrictive:   *restrictive,
				ForbiddenPolicyRoles: splitCSV(*forbidCSV),
			})
			return failures, fmt.Sprintf("%d RLS violations found", len(failures)), fmt.Sprintf("schema %s RLS check passed", *schema), err
		},
	)
}

func runCheckLoginRole(ctx context.Context, name string, args []string, stdout, stderr io.Writer) int {
	var role, memberOfCSV, schemasCSV *string
	return runDBCheck(ctx, name, args, stdout, stderr,
		func(fs *flag.FlagSet) {
			role = fs.String("role", "", "PostgreSQL login role name to audit (required)")
			memberOfCSV = fs.String("member-of", "", "comma-separated exact role memberships allowed for the login role")
			schemasCSV = fs.String("schemas", "public", "comma-separated schemas where CREATE must be denied")
		},
		func() error {
			if strings.TrimSpace(*role) == "" {
				return errors.New("--role is required")
			}
			return nil
		},
		func(ctx context.Context, db *sql.DB) ([]string, string, string, error) {
			failures, err := sqlcheck.CheckLoginRole(ctx, db, sqlcheck.LoginRoleExpectation{
				Role:     *role,
				MemberOf: splitCSV(*memberOfCSV),
				Schemas:  splitCSV(*schemasCSV),
			})
			return failures, fmt.Sprintf("%d login role violations found", len(failures)), fmt.Sprintf("role %s passed hygiene checks", *role), err
		},
	)
}

func openDB(ctx context.Context, dsn, prefix string, stderr io.Writer) (*sql.DB, error) {
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: open database: %v\n", prefix, err)
		return nil, err
	}
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		_, _ = fmt.Fprintf(stderr, "%s: connect database: %v\n", prefix, err)
		return nil, err
	}
	return db, nil
}

func splitCSV(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
