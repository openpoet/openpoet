package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	_ "modernc.org/sqlite"
)

func openRawSyntheticDB(t *testing.T) (*sqlx.DB, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "synthetic.db")
	db, err := sqlx.Connect("sqlite", path+"?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(10000)&_txlock=immediate")
	if err != nil {
		t.Fatalf("connect synthetic db: %v", err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	return db, path
}

// runLegacyCF936FBMigrations replicates the exact RunMigrations algorithm from
// commit cf936fb (single high-water mark in schema_version, no schema_migrations).
func runLegacyCF936FBMigrations(db *sqlx.DB, list []Migration) error {
	_, err := db.Exec(`CREATE TABLE IF NOT EXISTS schema_version (
		version INTEGER NOT NULL,
		applied_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
	)`)
	if err != nil {
		return fmt.Errorf("failed to create schema_version table: %w", err)
	}

	var currentVersion int
	err = db.Get(&currentVersion, "SELECT version FROM schema_version LIMIT 1")
	if err != nil {
		if err == sql.ErrNoRows {
			currentVersion = 0
		} else {
			return fmt.Errorf("failed to read schema version: %w", err)
		}
	}

	for _, m := range list {
		if m.Version <= currentVersion {
			continue
		}

		tx, err := db.Beginx()
		if err != nil {
			return fmt.Errorf("failed to begin transaction for migration v%d: %w", m.Version, err)
		}

		if err := m.Up(tx); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("migration v%d (%s) failed: %w", m.Version, m.Description, err)
		}

		if currentVersion == 0 && m.Version == 1 {
			_, err = tx.Exec("INSERT INTO schema_version (version) VALUES (?)", m.Version)
		} else {
			_, err = tx.Exec("UPDATE schema_version SET version = ?, applied_at = CURRENT_TIMESTAMP", m.Version)
		}
		if err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("failed to update schema version to %d: %w", m.Version, err)
		}

		if err := tx.Commit(); err != nil {
			return fmt.Errorf("failed to commit migration v%d: %w", m.Version, err)
		}

		currentVersion = m.Version
	}

	return nil
}

// makeStrictMarkerMigration builds a non-idempotent synthetic migration that
// creates table m_<version> (without IF NOT EXISTS) and records execution.
// Re-running it on a DB where it already ran fails loudly.
func makeStrictMarkerMigration(version int, executed *[]int) Migration {
	return Migration{
		Version:     version,
		Description: fmt.Sprintf("synthetic v%d", version),
		Up: func(tx *sqlx.Tx) error {
			if executed != nil {
				*executed = append(*executed, version)
			}
			_, err := tx.Exec(fmt.Sprintf(`CREATE TABLE m_%d (id INTEGER PRIMARY KEY)`, version))
			return err
		},
	}
}

func makeRangeMigrations(from, to int, executed *[]int) []Migration {
	out := make([]Migration, 0, to-from+1)
	for v := from; v <= to; v++ {
		out = append(out, makeStrictMarkerMigration(v, executed))
	}
	return out
}

func intRange(from, to int) []int {
	out := make([]int, 0, to-from+1)
	for v := from; v <= to; v++ {
		out = append(out, v)
	}
	return out
}

func readSchemaVersion(t *testing.T, db *sqlx.DB) int {
	t.Helper()
	var count int
	if err := db.Get(&count, `SELECT COUNT(*) FROM schema_version`); err != nil {
		t.Fatalf("count schema_version: %v", err)
	}
	if count != 1 {
		t.Fatalf("expected exactly 1 row in schema_version, got %d", count)
	}
	var v int
	if err := db.Get(&v, `SELECT version FROM schema_version LIMIT 1`); err != nil {
		t.Fatalf("read schema_version: %v", err)
	}
	return v
}

// shippedVersions lists the versions this binary carries, ascending. Other
// branches add theirs, so tests on the real schema must not fix the list.
func shippedVersions() []int {
	versions := make([]int, 0, len(migrations))
	for _, m := range migrations {
		versions = append(versions, m.Version)
	}
	sort.Ints(versions)
	return versions
}

func readLedgerVersions(t *testing.T, db *sqlx.DB) []int {
	t.Helper()
	var versions []int
	if err := db.Select(&versions, `SELECT version FROM schema_migrations ORDER BY version ASC`); err != nil {
		t.Fatalf("read schema_migrations: %v", err)
	}
	return versions
}

func tableExists(t *testing.T, db *sqlx.DB, name string) bool {
	t.Helper()
	var count int
	if err := db.Get(&count, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, name); err != nil {
		t.Fatalf("check table %s: %v", name, err)
	}
	return count == 1
}

func TestMigrationLedgerFreshDBFromZero(t *testing.T) {
	t.Run("synthetic_1_to_104_and_137", func(t *testing.T) {
		db, _ := openRawSyntheticDB(t)

		var executed []int
		featureList := append(makeRangeMigrations(1, 104, &executed), makeStrictMarkerMigration(137, &executed))

		if err := runMigrations(db, featureList); err != nil {
			t.Fatalf("runMigrations fresh: %v", err)
		}

		want := append(intRange(1, 104), 137)
		if !reflect.DeepEqual(executed, want) {
			t.Fatalf("executed mismatch: got %d entries (first=%v last=%v), want %d entries", len(executed), executed[:min(3, len(executed))], executed[max(0, len(executed)-3):], len(want))
		}
		if got := readSchemaVersion(t, db); got != 137 {
			t.Fatalf("schema_version = %d, want 137", got)
		}
		if got := readLedgerVersions(t, db); !reflect.DeepEqual(got, want) {
			t.Fatalf("schema_migrations mismatch: got len=%d, want len=%d", len(got), len(want))
		}
		for v := 105; v <= 136; v++ {
			if tableExists(t, db, fmt.Sprintf("m_%d", v)) {
				t.Fatalf("unexpected table m_%d on fresh branch DB", v)
			}
		}

		// Re-running is a strict no-op (all marker migrations are non-idempotent).
		executed = nil
		if err := runMigrations(db, featureList); err != nil {
			t.Fatalf("re-run runMigrations: %v", err)
		}
		if len(executed) != 0 {
			t.Fatalf("expected 0 migrations on re-run, got %v", executed)
		}
	})

	t.Run("real_database_new", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "fresh_real.db")
		db, err := New(path)
		if err != nil {
			t.Fatalf("database.New: %v", err)
		}
		defer db.Close()

		want := shippedVersions()
		if got := readSchemaVersion(t, db.DB); got != want[len(want)-1] {
			t.Fatalf("schema_version = %d, want %d", got, want[len(want)-1])
		}
		if got := readLedgerVersions(t, db.DB); !reflect.DeepEqual(got, want) {
			t.Fatalf("schema_migrations = %v, want %v", got, want)
		}

		if err := RunMigrations(db.DB); err != nil {
			t.Fatalf("second RunMigrations: %v", err)
		}
		if got := readLedgerVersions(t, db.DB); !reflect.DeepEqual(got, want) {
			t.Fatalf("schema_migrations changed on second run: len %d", len(got))
		}
	})
}

func TestMigrationLedger104Then137Then105To134InOrder(t *testing.T) {
	db, _ := openRawSyntheticDB(t)

	// 1. Pre-ledger production database at V104 (schema_version=104, no schema_migrations).
	if err := runLegacyCF936FBMigrations(db, makeRangeMigrations(1, 104, nil)); err != nil {
		t.Fatalf("seed legacy 104: %v", err)
	}
	if tableExists(t, db, "schema_migrations") {
		t.Fatalf("legacy DB should not have schema_migrations yet")
	}
	if got := readSchemaVersion(t, db); got != 104 {
		t.Fatalf("legacy schema_version = %d, want 104", got)
	}

	// 2. Open with this branch (1..104 + 137): backfills 1..104, applies ONLY 137.
	var step2Executed []int
	featureList := append(makeRangeMigrations(1, 104, &step2Executed), makeStrictMarkerMigration(137, &step2Executed))
	if err := runMigrations(db, featureList); err != nil {
		t.Fatalf("runMigrations feature branch: %v", err)
	}
	if !reflect.DeepEqual(step2Executed, []int{137}) {
		t.Fatalf("step2 executed = %v, want [137]", step2Executed)
	}
	if got := readSchemaVersion(t, db); got != 137 {
		t.Fatalf("step2 schema_version = %d, want 137", got)
	}
	wantStep2Ledger := append(intRange(1, 104), 137)
	if got := readLedgerVersions(t, db); !reflect.DeepEqual(got, wantStep2Ledger) {
		t.Fatalf("step2 ledger len=%d, want %d", len(got), len(wantStep2Ledger))
	}

	// 3. Open with combined main+feature (1..104, 137, 105..134 deliberately unsorted
	// in the slice): 105..134 must execute in strict ascending order, 1..104 and 137
	// must NOT re-execute, and schema_version must remain 137.
	var step3Executed []int
	combined := makeRangeMigrations(1, 104, &step3Executed)
	combined = append(combined, makeStrictMarkerMigration(137, &step3Executed))
	for v := 105; v <= 134; v++ {
		ver := v
		combined = append(combined, Migration{
			Version:     ver,
			Description: fmt.Sprintf("synthetic main v%d", ver),
			Up: func(tx *sqlx.Tx) error {
				// Prove strict sequential order: previous migration's table must already exist.
				var prev int
				if err := tx.Get(&prev, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, fmt.Sprintf("m_%d", ver-1)); err != nil {
					return err
				}
				if prev != 1 {
					return fmt.Errorf("out-of-order execution: m_%d missing before v%d", ver-1, ver)
				}
				step3Executed = append(step3Executed, ver)
				_, err := tx.Exec(fmt.Sprintf(`CREATE TABLE m_%d (id INTEGER PRIMARY KEY)`, ver))
				return err
			},
		})
	}

	if err := runMigrations(db, combined); err != nil {
		t.Fatalf("runMigrations combined main: %v", err)
	}
	wantStep3Executed := intRange(105, 134)
	if !reflect.DeepEqual(step3Executed, wantStep3Executed) {
		t.Fatalf("step3 executed = %v, want 105..134 in order", step3Executed)
	}
	if got := readSchemaVersion(t, db); got != 137 {
		t.Fatalf("step3 schema_version = %d, want 137 (must not regress to 134)", got)
	}
	wantStep3Ledger := append(intRange(1, 134), 137)
	if got := readLedgerVersions(t, db); !reflect.DeepEqual(got, wantStep3Ledger) {
		t.Fatalf("step3 ledger = %v, want 1..134 + 137", got)
	}

	// 4. Subsequent run applies nothing.
	step3Executed = nil
	if err := runMigrations(db, combined); err != nil {
		t.Fatalf("step4 idempotent run: %v", err)
	}
	if len(step3Executed) != 0 {
		t.Fatalf("step4 expected 0 migrations, got %v", step3Executed)
	}
}

func TestMigrationLedgerMain134OpenedWithFeatureThenMainReappliesNothing(t *testing.T) {
	db, _ := openRawSyntheticDB(t)

	// 1. Pre-ledger DB already at V134 coming from main (no schema_migrations).
	if err := runLegacyCF936FBMigrations(db, makeRangeMigrations(1, 134, nil)); err != nil {
		t.Fatalf("seed legacy main 134: %v", err)
	}
	if got := readSchemaVersion(t, db); got != 134 {
		t.Fatalf("legacy main schema_version = %d, want 134", got)
	}

	// 2. Open with this branch (only 1..104 and 137 exist in the binary):
	// Initial backfill MUST mark ALL versions 1..134 in schema_migrations,
	// not only 1..104, and apply ONLY 137.
	var featureExecuted []int
	featureList := append(makeRangeMigrations(1, 104, &featureExecuted), makeStrictMarkerMigration(137, &featureExecuted))
	if err := runMigrations(db, featureList); err != nil {
		t.Fatalf("runMigrations feature branch on main-134 DB: %v", err)
	}
	if !reflect.DeepEqual(featureExecuted, []int{137}) {
		t.Fatalf("feature executed = %v, want [137]", featureExecuted)
	}
	if got := readSchemaVersion(t, db); got != 137 {
		t.Fatalf("after feature branch schema_version = %d, want 137", got)
	}
	wantLedger := append(intRange(1, 134), 137)
	if got := readLedgerVersions(t, db); !reflect.DeepEqual(got, wantLedger) {
		t.Fatalf("after feature branch ledger len=%d, want %d (all of 1..134 plus 137)", len(got), len(wantLedger))
	}

	// 3. Reopen with main (1..134) — nothing may be re-applied.
	var mainExecuted []int
	mainOnly := makeRangeMigrations(1, 134, &mainExecuted)
	if err := runMigrations(db, mainOnly); err != nil {
		t.Fatalf("reopen on main (1..134) failed (would fail if 105..134 were re-applied): %v", err)
	}
	if len(mainExecuted) != 0 {
		t.Fatalf("reopen on main executed %v, want none", mainExecuted)
	}

	// 4. Also reopen with combined main+feature (1..134, 137) — nothing re-applied.
	var combinedExecuted []int
	combined := append(makeRangeMigrations(1, 134, &combinedExecuted), makeStrictMarkerMigration(137, &combinedExecuted))
	if err := runMigrations(db, combined); err != nil {
		t.Fatalf("reopen on combined main+feature failed: %v", err)
	}
	if len(combinedExecuted) != 0 {
		t.Fatalf("reopen on combined executed %v, want none", combinedExecuted)
	}
	if got := readSchemaVersion(t, db); got != 137 {
		t.Fatalf("final schema_version = %d, want 137", got)
	}
}

func TestMigrationLedgerFailureMidMigrationRollsBackLedgerAndVersion(t *testing.T) {
	t.Run("ascending_failure_rolls_back_ddl_ledger_and_version", func(t *testing.T) {
		db, _ := openRawSyntheticDB(t)
		if err := runLegacyCF936FBMigrations(db, makeRangeMigrations(1, 104, nil)); err != nil {
			t.Fatalf("seed legacy 104: %v", err)
		}

		boom := errors.New("simulated failure mid-migration v106")
		var executed []int
		list := makeRangeMigrations(1, 104, &executed)
		list = append(list,
			makeStrictMarkerMigration(105, &executed),
			Migration{
				Version:     106,
				Description: "synthetic failing v106",
				Up: func(tx *sqlx.Tx) error {
					executed = append(executed, 106)
					if _, err := tx.Exec(`CREATE TABLE m_106 (id INTEGER PRIMARY KEY)`); err != nil {
						return err
					}
					if _, err := tx.Exec(`INSERT INTO m_106 (id) VALUES (1)`); err != nil {
						return err
					}
					return boom
				},
			},
			makeStrictMarkerMigration(107, &executed),
		)

		err := runMigrations(db, list)
		if err == nil || !errors.Is(err, boom) {
			t.Fatalf("expected error wrapping boom, got %v", err)
		}

		// v105 committed; v106 rolled back completely; v107 never ran.
		if !reflect.DeepEqual(executed, []int{105, 106}) {
			t.Fatalf("executed = %v, want [105 106]", executed)
		}
		if !tableExists(t, db, "m_105") {
			t.Fatalf("expected m_105 to exist after commit")
		}
		if tableExists(t, db, "m_106") {
			t.Fatalf("m_106 leaked despite rollback of v106")
		}
		if tableExists(t, db, "m_107") {
			t.Fatalf("m_107 should not have run after v106 failed")
		}
		if got := readSchemaVersion(t, db); got != 105 {
			t.Fatalf("schema_version = %d, want 105 (must not advance to 106)", got)
		}
		if got := readLedgerVersions(t, db); !reflect.DeepEqual(got, intRange(1, 105)) {
			t.Fatalf("schema_migrations = %v, want 1..105 (106 must not be recorded)", got)
		}

		// Fixing v106 and retrying resumes cleanly without re-running v105.
		var retryExecuted []int
		fixed := makeRangeMigrations(1, 107, &retryExecuted)
		if err := runMigrations(db, fixed); err != nil {
			t.Fatalf("retry after fix: %v", err)
		}
		if !reflect.DeepEqual(retryExecuted, []int{106, 107}) {
			t.Fatalf("retry executed = %v, want [106 107]", retryExecuted)
		}
		if got := readSchemaVersion(t, db); got != 107 {
			t.Fatalf("after retry schema_version = %d, want 107", got)
		}
		if got := readLedgerVersions(t, db); !reflect.DeepEqual(got, intRange(1, 107)) {
			t.Fatalf("after retry ledger len=%d, want 107", len(got))
		}
	})

	t.Run("gap_fill_failure_while_at_137_rolls_back_ledger_and_keeps_137", func(t *testing.T) {
		db, _ := openRawSyntheticDB(t)
		if err := runLegacyCF936FBMigrations(db, makeRangeMigrations(1, 104, nil)); err != nil {
			t.Fatalf("seed legacy 104: %v", err)
		}
		if err := runMigrations(db, append(makeRangeMigrations(1, 104, nil), makeStrictMarkerMigration(137, nil))); err != nil {
			t.Fatalf("apply 137: %v", err)
		}

		boom := errors.New("gap-fill failure v106")
		list := append(makeRangeMigrations(1, 104, nil),
			makeStrictMarkerMigration(105, nil),
			Migration{
				Version:     106,
				Description: "failing gap v106",
				Up: func(tx *sqlx.Tx) error {
					if _, err := tx.Exec(`CREATE TABLE m_106 (id INTEGER PRIMARY KEY)`); err != nil {
						return err
					}
					return boom
				},
			},
			makeStrictMarkerMigration(107, nil),
			makeStrictMarkerMigration(137, nil),
		)

		err := runMigrations(db, list)
		if err == nil || !errors.Is(err, boom) {
			t.Fatalf("expected boom error, got %v", err)
		}
		if !tableExists(t, db, "m_105") {
			t.Fatalf("m_105 should have committed")
		}
		if tableExists(t, db, "m_106") || tableExists(t, db, "m_107") {
			t.Fatalf("m_106/m_107 must not exist after rollback")
		}
		if got := readSchemaVersion(t, db); got != 137 {
			t.Fatalf("schema_version = %d, want 137", got)
		}
		wantLedger := append(intRange(1, 105), 137)
		if got := readLedgerVersions(t, db); !reflect.DeepEqual(got, wantLedger) {
			t.Fatalf("ledger = %v, want 1..105 + 137", got)
		}
	})

	t.Run("schema_version_update_failure_rolls_back_migration_and_ledger", func(t *testing.T) {
		db, _ := openRawSyntheticDB(t)
		if err := runLegacyCF936FBMigrations(db, makeRangeMigrations(1, 104, nil)); err != nil {
			t.Fatalf("seed legacy 104: %v", err)
		}
		if _, err := db.Exec(`CREATE TRIGGER fail_sv_update BEFORE UPDATE ON schema_version BEGIN SELECT RAISE(ABORT, 'planned failure'); END`); err != nil {
			t.Fatalf("create trigger: %v", err)
		}

		err := runMigrations(db, append(makeRangeMigrations(1, 104, nil), makeStrictMarkerMigration(137, nil)))
		if err == nil || !strings.Contains(err.Error(), "schema version") {
			t.Fatalf("expected schema version update error, got %v", err)
		}
		if tableExists(t, db, "m_137") {
			t.Fatalf("m_137 must be rolled back when schema_version update fails")
		}
		if got := readSchemaVersion(t, db); got != 104 {
			t.Fatalf("schema_version = %d, want 104", got)
		}
		if got := readLedgerVersions(t, db); !reflect.DeepEqual(got, intRange(1, 104)) {
			t.Fatalf("ledger must not contain 137 after rollback: len=%d", len(got))
		}
	})
}

func TestMigrationLedgerRollbackToCF936FBAfterV137OpensCleanly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollback_cf936fb.db")

	// 1. Migrate with this branch (real V1..V104 + V137 + schema_migrations),
	// seed core records + a session_segments switch, and close cleanly.
	db, err := New(path)
	if err != nil {
		t.Fatalf("database.New: %v", err)
	}
	ctx := context.Background()
	proj := &Project{Name: "rollback-proj", Path: "/home/dev/rollback-proj", Type: "local", Backend: "claude_code"}
	if err := db.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	sess := &Session{
		ID:        "sess-rb-1",
		ProjectID: proj.ID,
		Status:    "running",
		Backend:   "claude_code",
		Harness:   "claude_code",
		StartTime: time.Now().UTC().Truncate(time.Second),
	}
	if err := db.CreateSession(ctx, sess); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if _, _, err := db.CommitHarnessSwitch(ctx, HarnessSwitchCommitParams{
		SessionID: sess.ID,
		ClosingSegment: SessionSegment{
			Backend:                "claude_code",
			Harness:                "claude_code",
			ProviderSessionID:      "claude-orig",
			TranscriptSnapshotJSON: `[{"type":"user","content":"hi"}]`,
		},
		OpeningSegment: SessionSegment{
			Backend:           "antigravity",
			Harness:           "antigravity",
			ProviderSessionID: "agy-next",
			HandoffChars:      128,
			HandoffMessages:   1,
		},
		SessionUpdate: SessionHarnessSwitchUpdate{
			Backend:           "antigravity",
			Harness:           "antigravity",
			ProviderSessionID: "agy-next",
			Status:            "running",
		},
	}); err != nil {
		t.Fatalf("CommitHarnessSwitch: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close migrated db: %v", err)
	}

	// 2. Simulate rolling back to binary cf936fb: opens the same DB file and runs
	// the legacy RunMigrations loop over V1..V104.
	legacyConn, err := sqlx.Connect("sqlite", path+"?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(10000)&_txlock=immediate")
	if err != nil {
		t.Fatalf("legacy connect: %v", err)
	}
	defer legacyConn.Close()
	legacyConn.SetMaxOpenConns(1)

	var legacyExecuted []int
	legacy1To104 := make([]Migration, 0, 104)
	for v := 1; v <= 104; v++ {
		ver := v
		legacy1To104 = append(legacy1To104, Migration{
			Version:     ver,
			Description: fmt.Sprintf("legacy v%d", ver),
			Up: func(tx *sqlx.Tx) error {
				legacyExecuted = append(legacyExecuted, ver)
				return fmt.Errorf("cf936fb unexpectedly attempted migration v%d", ver)
			},
		})
	}
	if err := runLegacyCF936FBMigrations(legacyConn, legacy1To104); err != nil {
		t.Fatalf("cf936fb RunMigrations failed on post-V137 DB: %v", err)
	}
	if len(legacyExecuted) != 0 {
		t.Fatalf("cf936fb executed %v, want none", legacyExecuted)
	}

	// Core cf936fb read/write queries continue working without error.
	legacyDB := &DB{DB: legacyConn}
	gotProj, err := legacyDB.GetProject(ctx, proj.ID)
	if err != nil || gotProj.Name != proj.Name {
		t.Fatalf("legacy GetProject: %+v err=%v", gotProj, err)
	}
	gotSess, err := legacyDB.GetSession(ctx, sess.ID)
	if err != nil || gotSess.ID != sess.ID {
		t.Fatalf("legacy GetSession: %+v err=%v", gotSess, err)
	}
	proj2 := &Project{Name: "rollback-proj-2", Path: "/home/dev/rollback-proj-2", Type: "local", Backend: "claude_code"}
	if err := legacyDB.CreateProject(ctx, proj2); err != nil {
		t.Fatalf("legacy CreateProject after rollback: %v", err)
	}

	// schema_version, schema_migrations and session_segments remain intact for a later upgrade.
	wantLedger := shippedVersions()
	if got := readSchemaVersion(t, legacyConn); got != wantLedger[len(wantLedger)-1] {
		t.Fatalf("schema_version after rollback = %d, want %d", got, wantLedger[len(wantLedger)-1])
	}
	if got := readLedgerVersions(t, legacyConn); !reflect.DeepEqual(got, wantLedger) {
		t.Fatalf("schema_migrations after rollback len=%d, want %d", len(got), len(wantLedger))
	}
	var segCount int
	if err := legacyConn.Get(&segCount, `SELECT COUNT(*) FROM session_segments WHERE session_id = ?`, sess.ID); err != nil || segCount != 2 {
		t.Fatalf("session_segments count = %d (err=%v), want 2", segCount, err)
	}
}

func TestMigrationLedgerRejectsDuplicateOrNonPositiveVersion(t *testing.T) {
	db, _ := openRawSyntheticDB(t)

	if err := runMigrations(db, []Migration{{Version: 0, Description: "zero", Up: func(*sqlx.Tx) error { return nil }}}); err == nil || !strings.Contains(err.Error(), "invalid migration version") {
		t.Fatalf("expected invalid migration version error, got %v", err)
	}
	if err := runMigrations(db, []Migration{
		{Version: 1, Description: "first", Up: func(*sqlx.Tx) error { return nil }},
		{Version: 1, Description: "dup", Up: func(*sqlx.Tx) error { return nil }},
	}); err == nil || !strings.Contains(err.Error(), "duplicate migration version") {
		t.Fatalf("expected duplicate migration version error, got %v", err)
	}
}

// An older build without the ledger can still open the database and apply the
// migrations it knows; the ledger has to learn about them instead of running
// them a second time.
func TestMigrationLedgerLearnsVersionsAppliedByOlderBuild(t *testing.T) {
	db, _ := openRawSyntheticDB(t)
	if err := runMigrations(db, makeRangeMigrations(1, 130, nil)); err != nil {
		t.Fatalf("ledger build at 130: %v", err)
	}
	if err := runLegacyCF936FBMigrations(db, makeRangeMigrations(1, 134, nil)); err != nil {
		t.Fatalf("older build at 134: %v", err)
	}
	var executed []int
	if err := runMigrations(db, makeRangeMigrations(1, 136, &executed)); err != nil {
		t.Fatalf("ledger build again: %v", err)
	}
	if want := []int{135, 136}; !reflect.DeepEqual(executed, want) {
		t.Fatalf("executed %v, want %v", executed, want)
	}
	if got, want := readLedgerVersions(t, db), intRange(1, 136); !reflect.DeepEqual(got, want) {
		t.Fatalf("ledger = %v, want %v", got, want)
	}
}

// A gap below the ledger's highest version stays pending when an older build
// moves schema_version further.
func TestMigrationLedgerKeepsGapPendingAfterOlderBuildAdvances(t *testing.T) {
	db, _ := openRawSyntheticDB(t)
	feature := append(makeRangeMigrations(1, 104, nil), makeStrictMarkerMigration(137, nil))
	if err := runMigrations(db, feature); err != nil {
		t.Fatalf("feature build: %v", err)
	}
	older := append(append([]Migration{}, feature...), makeStrictMarkerMigration(138, nil))
	if err := runLegacyCF936FBMigrations(db, older); err != nil {
		t.Fatalf("older build at 138: %v", err)
	}
	var executed []int
	if err := runMigrations(db, makeRangeMigrations(1, 138, &executed)); err != nil {
		t.Fatalf("full build: %v", err)
	}
	if want := intRange(105, 136); !reflect.DeepEqual(executed, want) {
		t.Fatalf("executed %v, want %v", executed, want)
	}
}

// The documented rollback undoes the objects by hand and sets schema_version to
// N-1; the migration must run again on the next upgrade.
func TestMigrationLedgerRerunsMigrationAfterDocumentedRollback(t *testing.T) {
	db, _ := openRawSyntheticDB(t)
	if err := runMigrations(db, makeRangeMigrations(1, 134, nil)); err != nil {
		t.Fatalf("first run: %v", err)
	}
	if _, err := db.Exec(`DROP TABLE m_134; UPDATE schema_version SET version = 133`); err != nil {
		t.Fatalf("manual rollback: %v", err)
	}
	var executed []int
	if err := runMigrations(db, makeRangeMigrations(1, 134, &executed)); err != nil {
		t.Fatalf("run after rollback: %v", err)
	}
	if want := []int{134}; !reflect.DeepEqual(executed, want) {
		t.Fatalf("executed %v, want %v", executed, want)
	}
	if !tableExists(t, db, "m_134") {
		t.Fatal("m_134 was not recreated")
	}
	if got := readSchemaVersion(t, db); got != 134 {
		t.Fatalf("schema_version = %d, want 134", got)
	}
}

// A development database that got V137 from a build without the ledger misses
// 105..136 and nothing in it says so: refuse to open instead of hiding it.
func TestMigrationLedgerRefusesPreLedgerDatabaseWithSkippedVersions(t *testing.T) {
	db, _ := openRawSyntheticDB(t)
	feature := append(makeRangeMigrations(1, 104, nil), makeStrictMarkerMigration(137, nil))
	if err := runLegacyCF936FBMigrations(db, feature); err != nil {
		t.Fatalf("pre-ledger feature build: %v", err)
	}
	var executed []int
	err := runMigrations(db, makeRangeMigrations(1, 137, &executed))
	if err == nil || !strings.Contains(err.Error(), "schema version 137 has no migration ledger") {
		t.Fatalf("expected a refusal, got %v", err)
	}
	if len(executed) != 0 || len(readLedgerVersions(t, db)) != 0 {
		t.Fatalf("refused database was changed: executed %v", executed)
	}
}
