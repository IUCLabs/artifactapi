package database

import (
	"context"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/IUCLabs/golib/pg"

	"github.com/IUCLabs/artifactapi/migrations"
	"github.com/IUCLabs/artifactapi/pkg/models"
)

// migrationsDir is the repo's migrations/ directory, relative to this package.
const migrationsDir = "../../migrations"

func readMigrationsFromDisk(t *testing.T) map[string]string {
	t.Helper()
	entries, err := os.ReadDir(migrationsDir)
	if err != nil {
		t.Fatalf("read %s: %v", migrationsDir, err)
	}
	files := map[string]string{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(migrationsDir, e.Name()))
		if err != nil {
			t.Fatalf("read %s: %v", e.Name(), err)
		}
		files[e.Name()] = string(b)
	}
	if len(files) == 0 {
		t.Fatalf("no .sql files in %s", migrationsDir)
	}
	return files
}

// The embedded set is the shipped schema, so it must match the migrations/
// directory exactly — a file added on disk but not embedded would never run.
func TestEmbeddedMigrationsMatchDirectory(t *testing.T) {
	onDisk := readMigrationsFromDisk(t)
	entries, err := fs.ReadDir(migrations.FS, ".")
	if err != nil {
		t.Fatalf("read embedded migrations: %v", err)
	}
	embedded := map[string]string{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		b, err := migrations.FS.ReadFile(e.Name())
		if err != nil {
			t.Fatalf("read embedded %s: %v", e.Name(), err)
		}
		embedded[e.Name()] = string(b)
	}
	if len(embedded) != len(onDisk) {
		t.Fatalf("embedded %d files, migrations/ has %d", len(embedded), len(onDisk))
	}
	for name, body := range embedded {
		want, ok := onDisk[name]
		if !ok {
			t.Errorf("%s is embedded but not in migrations/", name)
			continue
		}
		if body != want {
			t.Errorf("%s: embedded body differs from migrations/%s", name, name)
		}
	}
}

var (
	createTableRe = regexp.MustCompile(`(?i)\bCREATE\s+TABLE\b(\s+IF\s+NOT\s+EXISTS\b)?`)
	createIndexRe = regexp.MustCompile(`(?i)\bCREATE\s+(UNIQUE\s+)?INDEX\b(\s+IF\s+NOT\s+EXISTS\b)?`)
	addColumnRe   = regexp.MustCompile(`(?i)\bADD\s+COLUMN\b(\s+IF\s+NOT\s+EXISTS\b)?`)
	destructiveRe = regexp.MustCompile(`(?i)\b(DROP\s+(TABLE|COLUMN|INDEX)|TRUNCATE|DELETE\s+FROM)\b`)
)

// A migration absent from schema_migrations is re-run even when the live
// database already has the schema, which is exactly how the deployed database —
// migrated for years by an untracked inline DDL blob — picks 0001 up. Every
// statement must therefore be idempotent, or that first tracked run would fail
// against production.
func TestMigrationsAreIdempotent(t *testing.T) {
	for name, body := range readMigrationsFromDisk(t) {
		for _, m := range createTableRe.FindAllStringSubmatch(body, -1) {
			if m[1] == "" {
				t.Errorf("%s: %q is not IF NOT EXISTS-guarded", name, strings.Join(strings.Fields(m[0]), " "))
			}
		}
		for _, m := range createIndexRe.FindAllStringSubmatch(body, -1) {
			if m[2] == "" {
				t.Errorf("%s: %q is not IF NOT EXISTS-guarded", name, strings.Join(strings.Fields(m[0]), " "))
			}
		}
		for _, m := range addColumnRe.FindAllStringSubmatch(body, -1) {
			if m[1] == "" {
				t.Errorf("%s: %q is not IF NOT EXISTS-guarded", name, strings.Join(strings.Fields(m[0]), " "))
			}
		}
		if loc := destructiveRe.FindString(body); loc != "" {
			t.Errorf("%s: destructive statement %q; migrations are additive", name, loc)
		}
	}
}

// The deployed database was built by the untracked inline DDL this runner
// replaces, so its very first tracked start runs 0001 against a schema that
// already exists. Reproduce that by dropping the tracking row from an
// already-migrated database and starting again: it must succeed and re-record
// the version, changing nothing else.
func TestMigratingAnAlreadyPopulatedSchemaIsANoOp(t *testing.T) {
	requireDB(t)
	c := context.Background()

	if _, err := testDB.Pool.Exec(c, "DELETE FROM schema_migrations"); err != nil {
		t.Fatalf("clear schema_migrations: %v", err)
	}
	db, err := New(testDSN)
	if err != nil {
		t.Fatalf("migrate over an existing schema: %v", err)
	}
	defer db.Close()

	var versions []string
	rows, err := db.Pool.Query(c, "SELECT version FROM schema_migrations ORDER BY version")
	if err != nil {
		t.Fatalf("read schema_migrations: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			t.Fatalf("scan version: %v", err)
		}
		versions = append(versions, v)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read schema_migrations: %v", err)
	}

	want := slices.Sorted(maps.Keys(readMigrationsFromDisk(t)))
	if !slices.Equal(versions, want) {
		t.Fatalf("schema_migrations = %v, want %v", versions, want)
	}
}

// The advisory lock key is derived from migrationLockName by golib. Pin it so a
// rename cannot silently let two builds migrate the same cluster at once.
func TestMigrationLockKeyIsPinned(t *testing.T) {
	const wantKey int64 = -6981019939451326383
	if got := pg.LockKey(migrationLockName); got != wantKey {
		t.Fatalf("LockKey(%q) = %d, want %d", migrationLockName, got, wantKey)
	}
}

// 0020 renames the repodata table and its constraints. Rewind the live table to
// its 0019 names inside a rolled-back transaction and apply 0020 again: it must
// rename everything, and a second run over the renamed table must be a no-op.
func TestRenameRPMRepodataMigration(t *testing.T) {
	requireDB(t)
	c := context.Background()
	body, err := migrations.FS.ReadFile("0020_rpm_repodata.sql")
	if err != nil {
		t.Fatal(err)
	}
	tx, err := testDB.Pool.Begin(c)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(c) }()
	for _, stmt := range []string{
		`DROP TABLE IF EXISTS github_rpm_repodata`,
		`ALTER TABLE rpm_repodata RENAME TO github_rpm_repodata`,
		`ALTER TABLE github_rpm_repodata RENAME CONSTRAINT rpm_repodata_pkey TO github_rpm_repodata_pkey`,
		`ALTER TABLE github_rpm_repodata RENAME CONSTRAINT rpm_repodata_remote_name_fkey TO github_rpm_repodata_remote_name_fkey`,
		string(body),
		string(body),
	} {
		if _, err := tx.Exec(c, stmt); err != nil {
			t.Fatalf("%s: %v", strings.SplitN(stmt, "\n", 2)[0], err)
		}
	}

	var legacy bool
	if err := tx.QueryRow(c, `SELECT to_regclass('github_rpm_repodata') IS NOT NULL`).Scan(&legacy); err != nil || legacy {
		t.Fatalf("github_rpm_repodata still exists: %v %v", legacy, err)
	}
	rows, err := tx.Query(c, `
		SELECT conname FROM pg_constraint WHERE conrelid = 'rpm_repodata'::regclass
		UNION ALL
		SELECT indexname FROM pg_indexes WHERE tablename = 'rpm_repodata'
		ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		names = append(names, n)
	}
	want := []string{"rpm_repodata_pkey", "rpm_repodata_pkey", "rpm_repodata_remote_name_fkey"}
	if !slices.Equal(names, want) {
		t.Fatalf("constraints and indexes = %v, want %v", names, want)
	}
}

// 0021 backfills a generation for every repo with rows and drops built sets'
// fingerprints. Rewind it inside a rolled-back transaction and apply it twice:
// seeded repos sit at generation 1 and their published sets are claimable.
func TestRPMMetadataGenerationMigration(t *testing.T) {
	requireDB(t)
	c := context.Background()
	body, err := migrations.FS.ReadFile("0021_rpm_metadata_generation.sql")
	if err != nil {
		t.Fatal(err)
	}
	suffix := time.Now().Format("150405.000000")
	built, unbuilt := "mig21-built-"+suffix, "mig21-unbuilt-"+suffix
	seedLocalRemote(t, built, models.PackageRPM)
	seedLocalRemote(t, unbuilt, models.PackageRPM)
	insertRPMRow(t, built, "pkg1")
	insertRPMRow(t, built, "pkg2")
	insertRPMRow(t, unbuilt, "pkg1")
	mustClaimBuild(t, built, "a", time.Minute, true)
	mustPublish(t, built, "a", repodataSet(t, built, generation(t, built)))
	mustClaimBuild(t, built, "a", time.Minute, false)

	tx, err := testDB.Pool.Begin(c)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(c) }()
	for _, stmt := range []string{
		`DROP TRIGGER rpm_metadata_generation_bump ON rpm_metadata`,
		`DROP FUNCTION bump_rpm_metadata_generation()`,
		`DROP TABLE rpm_metadata_generation`,
		`ALTER TABLE rpm_repodata DROP COLUMN fp_generation`,
		string(body),
		string(body),
	} {
		if _, err := tx.Exec(c, stmt); err != nil {
			t.Fatalf("%s: %v", strings.SplitN(stmt, "\n", 2)[0], err)
		}
	}

	for _, name := range []string{built, unbuilt} {
		var gen int64
		if err := tx.QueryRow(c, `SELECT generation FROM rpm_metadata_generation WHERE repo_name = $1`, name).Scan(&gen); err != nil || gen != 1 {
			t.Fatalf("%s generation = %d, err %v; want 1", name, gen, err)
		}
		if ok, err := claimRPMRepodataBuild(c, tx, name, "b", time.Minute); err != nil || !ok {
			t.Fatalf("%s claim after 0021 = %v, err %v; want true", name, ok, err)
		}
	}
}
