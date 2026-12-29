// SPDX-License-Identifier: MIT
package sql

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/go-gorp/gorp/v3"
	"github.com/semaphoreui/semaphore/db"
	"github.com/semaphoreui/semaphore/services/rcd"
	"github.com/semaphoreui/semaphore/util"
)

func TestRCDNativeMigrationAndRepository(t *testing.T) {
	store := InitConfigCreateTestStore()
	defer store.Close()
	if err := db.Migrate(store, nil); err != nil {
		t.Fatal("migration must be idempotent", err)
	}
	for _, id := range []int{1, 2} {
		if _, err := store.Sql().Db.Exec("insert into project(id,created,name) values(?,CURRENT_TIMESTAMP,?)", id, "RCD"); err != nil {
			t.Fatal(err)
		}
	}
	r := store.RCDRepository()
	ctx := context.Background()
	dirty := true
	notes := "test"
	zero := 0
	one := 1
	m := rcd.Manifest{SchemaVersion: 1, Component: "manager", Version: "1.0.0", ReleaseID: "r-1", Commit: strings.Repeat("a", 40), SourceSHA256: strings.Repeat("b", 64), Dirty: &dirty, BuiltAt: "2026-10-08T00:00:00Z", Target: "linux/amd64", BinarySHA256: strings.Repeat("c", 64), BinarySize: 64, ReleaseNotes: &notes, Compatibility: rcd.Compatibility{AdapterMinVersion: "1.0.0", StateFormats: map[string]rcd.SchemaRange{"manager_db": {Min: &zero, Max: &one}}, ComponentMinVersions: map[string]string{}}}
	v := rcd.ValidatedArchive{Manifest: m, ArchiveSHA256: strings.Repeat("d", 64), ArchiveSize: 123}
	p, err := r.Insert(ctx, 1, v, "operator")
	if err != nil {
		t.Fatal(err)
	}
	if p.UploadedBy != "operator" || p.Revision != 1 {
		t.Fatal(p)
	}
	if _, err = r.Get(ctx, 2, p.ID); !errors.Is(err, rcd.ErrNotFound) {
		t.Fatal("project isolation", err)
	}
	if _, err = r.Insert(ctx, 1, v, "operator"); err == nil {
		t.Fatal("duplicate release accepted")
	}
	if _, err = r.Insert(ctx, 2, v, "other"); err != nil {
		t.Fatal("cross-project independent package", err)
	}
	var wait sync.WaitGroup
	results := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wait.Add(1)
		go func() { defer wait.Done(); _, err := r.SetEnabled(ctx, 1, p.ID, 1, false, "operator"); results <- err }()
	}
	wait.Wait()
	close(results)
	var successes, conflicts int
	for err := range results {
		if err == nil {
			successes++
		} else if errors.Is(err, rcd.ErrConflict) {
			conflicts++
		} else {
			t.Fatal(err)
		}
	}
	if successes != 1 || conflicts != 1 {
		t.Fatal("CAS failed", successes, conflicts)
	}
	page, err := r.List(ctx, 1, rcd.Filter{Page: 1, PageSize: 20, Component: "manager"})
	if err != nil || page.Total != 1 || page.TotalPages != 1 || page.Items[0].Enabled {
		t.Fatal(page, err)
	}
	page, err = r.List(ctx, 1, rcd.Filter{Page: 1, PageSize: 20, Search: "%"})
	if err != nil || page.Total != 0 {
		t.Fatal("literal search", page, err)
	}
	var events int
	if err = store.Sql().Db.QueryRow("select count(*) from rcd_package_event where project_id=1").Scan(&events); err != nil || events != 2 {
		t.Fatal("audit transaction", events, err)
	}
}

func TestRCDMigrationPreservesExistingProject(t *testing.T) {
	version := "2.19.12"
	store := InitConfigCreateTestStoreAt(&version)
	defer store.Close()
	if _, err := store.Sql().Db.Exec("insert into project(id,created,name) values(44,CURRENT_TIMESTAMP,'keep-existing-project')"); err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(store, nil); err != nil {
		t.Fatal(err)
	}
	var name string
	if err := store.Sql().Db.QueryRow("select name from project where id=44").Scan(&name); err != nil || name != "keep-existing-project" {
		t.Fatal("existing project lost", name, err)
	}
	page, err := store.RCDRepository().List(context.Background(), 44, rcd.Filter{Page: 1, PageSize: 20})
	if err != nil || page.Total != 0 {
		t.Fatal(page, err)
	}
}

func TestRCDMigrationWidensPackageComponentOnStartup(t *testing.T) {
	baseVersion := "2.19.14"
	store := InitConfigCreateTestStoreAt(&baseVersion)
	defer store.Close()
	for _, ver := range []string{
		"2.19.16.rcd1", "2.19.16.rcd2", "2.19.16.rcd3",
		"2.19.16.rcd4", "2.19.16.rcd5", "2.19.16.rcd6",
	} {
		if err := store.ApplyMigration(db.Migration{Version: ver}); err != nil {
			t.Fatalf("apply %s: %v", ver, err)
		}
	}
	var oldDDL string
	if err := store.Sql().Db.QueryRow("select sql from sqlite_master where type='table' and name='rcd_package'").Scan(&oldDDL); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.ToLower(oldDDL), "component varchar(16) not null") {
		t.Fatalf("expected legacy rcd1 varchar(16) DDL before rcd7, got: %s", oldDDL)
	}
	if _, err := store.Sql().Db.Exec("insert into project(id,created,name) values(1,CURRENT_TIMESTAMP,'RCD')"); err != nil {
		t.Fatal(err)
	}
	r := store.RCDRepository()
	ctx := context.Background()
	dirty := false
	notes := "existing"
	zero := 0
	one := 1
	makeArchive := func(component, releaseID string) rcd.ValidatedArchive {
		return rcd.ValidatedArchive{
			Manifest: rcd.Manifest{
				SchemaVersion: 1,
				Component:     component,
				Version:       "1.0.0",
				ReleaseID:     releaseID,
				Commit:        strings.Repeat("a", 40),
				SourceSHA256:  strings.Repeat("b", 64),
				Dirty:         &dirty,
				BuiltAt:       "2026-10-08T00:00:00Z",
				Target:        "linux/amd64",
				BinarySHA256:  strings.Repeat("c", 64),
				BinarySize:    64,
				ReleaseNotes:  &notes,
				Compatibility: rcd.Compatibility{
					AdapterMinVersion:    "1.0.0",
					StateFormats:         map[string]rcd.SchemaRange{"manager_db": {Min: &zero, Max: &one}},
					ComponentMinVersions: map[string]string{},
				},
			},
			ArchiveSHA256: strings.Repeat("d", 64),
			ArchiveSize:   123,
		}
	}
	existing, err := r.Insert(ctx, 1, makeArchive("manager", "r-existing"), "operator")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = r.SetEnabled(ctx, 1, existing.ID, 1, false, "operator"); err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(store, nil); err != nil {
		t.Fatal("startup auto-migration failed:", err)
	}
	applied, err := store.IsMigrationApplied(db.Migration{Version: "2.19.16.rcd7"})
	if err != nil || !applied {
		t.Fatalf("expected 2.19.16.rcd7 applied, applied=%v err=%v", applied, err)
	}
	var newDDL string
	if err := store.Sql().Db.QueryRow("select sql from sqlite_master where type='table' and name='rcd_package'").Scan(&newDDL); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.ToLower(newDDL), "component varchar(32) not null") || strings.Contains(strings.ToLower(newDDL), "varchar(16)") {
		t.Fatalf("expected upgraded varchar(32) DDL after rcd7, got: %s", newDDL)
	}
	var indexCount int
	if err := store.Sql().Db.QueryRow("select count(*) from sqlite_master where type='index' and name='rcd_package_list'").Scan(&indexCount); err != nil || indexCount != 1 {
		t.Fatalf("expected rcd_package_list index recreated, count=%d err=%v", indexCount, err)
	}
	var fkEnabled int
	if err := store.Sql().Db.QueryRow("pragma foreign_keys").Scan(&fkEnabled); err != nil || fkEnabled != 1 {
		t.Fatalf("expected foreign_keys re-enabled after migration, value=%d err=%v", fkEnabled, err)
	}
	fkRows, err := store.Sql().Db.Query("pragma foreign_key_check")
	if err != nil {
		t.Fatal(err)
	}
	hasFKViolation := fkRows.Next()
	fkErr := fkRows.Err()
	fkRows.Close()
	if fkErr != nil {
		t.Fatal(fkErr)
	}
	if hasFKViolation {
		t.Fatal("foreign_key_check reported violations after rcd7 table rebuild")
	}
	kept, err := r.Get(ctx, 1, existing.ID)
	if err != nil || kept.Manifest.ReleaseID != "r-existing" || kept.Enabled || kept.Revision != 2 {
		t.Fatalf("existing package altered during rcd7 migration: %+v err=%v", kept, err)
	}
	var eventCount int
	if err := store.Sql().Db.QueryRow("select count(*) from rcd_package_event where project_id=1 and package_id=?", existing.ID).Scan(&eventCount); err != nil || eventCount != 2 {
		t.Fatalf("expected 2 preserved rcd_package_event rows, count=%d err=%v", eventCount, err)
	}
	longSlug := "app-" + strings.Repeat("a", 28)
	longPkg, err := r.Insert(ctx, 1, makeArchive(longSlug, "r-long-slug"), "operator")
	if err != nil {
		t.Fatalf("insert 32-char component slug failed: %v", err)
	}
	if longPkg.Manifest.Component != longSlug {
		t.Fatalf("unexpected stored component: %s", longPkg.Manifest.Component)
	}
	if _, err := store.Sql().Db.Exec("delete from rcd_package where project_id=1 and id=?", existing.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.Sql().Db.QueryRow("select count(*) from rcd_package_event where project_id=1 and package_id=?", existing.ID).Scan(&eventCount); err != nil || eventCount != 0 {
		t.Fatalf("expected ON DELETE CASCADE intact after rcd7 rebuild, remaining=%d err=%v", eventCount, err)
	}
	if err := db.Migrate(store, nil); err != nil {
		t.Fatal("repeated startup migration must be idempotent:", err)
	}
}

func TestRCDMigrationRcd7DialectSQL(t *testing.T) {
	nonEmpty := func(queries []string) []string {
		var out []string
		for _, q := range queries {
			if q != "" {
				out = append(out, q)
			}
		}
		return out
	}
	sqliteQueries := nonEmpty(getVersionSQL(util.DbDriverSQLite, "v2.19.16.rcd7.sql", false))
	if len(sqliteQueries) != 5 {
		t.Fatalf("expected 5 SQLite queries in rcd7, got %d: %v", len(sqliteQueries), sqliteQueries)
	}
	pgDb := &SqlDb{connection: SqlDbConnection{sql: &gorp.DbMap{Dialect: gorp.PostgresDialect{}}, dialect: util.DbDriverPostgres}}
	pgQueries := nonEmpty(getVersionSQL(util.DbDriverPostgres, "v2.19.16.rcd7.sql", false))
	if len(pgQueries) != 1 || pgDb.prepareMigration(pgQueries[0]) != "alter table rcd_package alter column component type varchar(32)" {
		t.Fatalf("unexpected PostgreSQL rcd7 SQL: %v", pgQueries)
	}
	mysqlDb := &SqlDb{connection: SqlDbConnection{sql: &gorp.DbMap{Dialect: gorp.MySQLDialect{Engine: "InnoDB", Encoding: "UTF8"}}, dialect: util.DbDriverMySQL}}
	mysqlQueries := nonEmpty(getVersionSQL(util.DbDriverMySQL, "v2.19.16.rcd7.sql", false))
	if len(mysqlQueries) != 1 || mysqlDb.prepareMigration(mysqlQueries[0]) != "alter table rcd_package modify column component varchar(32) not null" {
		t.Fatalf("unexpected MySQL rcd7 SQL: %v", mysqlQueries)
	}
}
