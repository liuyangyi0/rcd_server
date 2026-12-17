// SPDX-License-Identifier: MIT
package tasks

import (
	"context"
	"testing"
	"time"

	"github.com/semaphoreui/semaphore/db"
	dbsql "github.com/semaphoreui/semaphore/db/sql"
	"github.com/semaphoreui/semaphore/pkg/task_logger"
	"github.com/semaphoreui/semaphore/services/rcd"
)

type rcdInspectionStore struct {
	db.Store
	repo     *rcd.Repository
	template db.Template
	pending  []db.TaskWithTpl
}

func (s *rcdInspectionStore) RCDRepository() *rcd.Repository { return s.repo }
func (s *rcdInspectionStore) GetTemplate(project, id int) (db.Template, error) {
	return s.template, nil
}
func (s *rcdInspectionStore) GetInventory(project, id int) (db.Inventory, error) {
	return db.Inventory{}, nil
}
func (s *rcdInspectionStore) GetTemplateTasks(project, id int, p db.RetrieveQueryParams) ([]db.TaskWithTpl, error) {
	return s.pending, nil
}
func TestRCDOrphanInspectionOnlyStopsUnclaimedPreRestartTask(t *testing.T) {
	store := dbsql.InitConfigCreateTestStore()
	defer store.Close()
	repo := store.RCDRepository()
	repo.DB.SetMaxOpenConns(1)
	// Shadow the native table in this isolated test, exercising the actual
	// compare-and-set without creating an inventory or running Ansible.
	if _, err := repo.DB.Exec("CREATE TEMP TABLE task(id integer primary key,project_id integer,template_id integer,status text,start datetime,`end` datetime,runner_id integer)"); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.DB.Exec("INSERT INTO task(id,project_id,template_id,status) VALUES(93,1,3,'waiting')"); err != nil {
		t.Fatal(err)
	}
	state := NewMemoryTaskStateStore()
	p := TaskPool{state: state}
	old := db.Task{ID: 93, ProjectID: 1, TemplateID: 3, Created: inspectionProcessStart.Add(-time.Minute), Status: task_logger.TaskWaitingStatus}
	runner := 12
	for _, edit := range []func(*db.Task){
		func(t *db.Task) { t.Created = inspectionProcessStart },
		func(t *db.Task) { t.Created = time.Time{} },
		func(t *db.Task) { t.ProjectID = 2 },
		func(t *db.Task) { t.TemplateID = 4 },
		func(t *db.Task) { t.Start = &old.Created },
		func(t *db.Task) { t.RunnerID = &runner },
		func(t *db.Task) { t.Status = task_logger.TaskRunningStatus },
	} {
		copy := old
		edit(&copy)
		if ok, err := p.retireOrphanInspection(repo, 1, 3, copy); err != nil || ok {
			t.Fatal("retired protected inspection", err)
		}
	}
	state.Enqueue(&TaskRunner{Task: old})
	if ok, err := p.retireOrphanInspection(repo, 1, 3, old); err != nil || ok {
		t.Fatal("retired active queue entry", err)
	}
	p.state = NewMemoryTaskStateStore()
	if _, err := repo.DB.Exec("UPDATE task SET runner_id=5 WHERE id=93"); err != nil {
		t.Fatal(err)
	}
	if ok, err := p.retireOrphanInspection(repo, 1, 3, old); err != nil || ok {
		t.Fatal("overwrote concurrent claim", err)
	}
	if _, err := repo.DB.Exec("UPDATE task SET runner_id=NULL WHERE id=93"); err != nil {
		t.Fatal(err)
	}
	if ok, err := p.retireOrphanInspection(repo, 1, 3, old); err != nil || !ok {
		t.Fatal("orphan still occupies queue", err)
	}
	var count int
	if err := repo.DB.QueryRow("SELECT COUNT(*) FROM task WHERE id=93 AND status='stopped' AND `end` IS NOT NULL").Scan(&count); err != nil || count != 1 {
		t.Fatal(count, err)
	}
}

func TestRCDNativeInspectionGuard(t *testing.T) {
	store := dbsql.InitConfigCreateTestStore()
	defer store.Close()
	t.Setenv("SEMAPHORE_RCD_PACKAGES_PATH", t.TempDir())
	if _, err := store.Sql().Db.Exec("insert into project(id,created,name) values(1,CURRENT_TIMESTAMP,'RCD')"); err != nil {
		t.Fatal(err)
	}
	inventory := 4
	s := &rcdInspectionStore{Store: store, repo: store.RCDRepository(), template: db.Template{ID: 3, App: db.AppAnsible, Playbook: "tools/ansible/inspect-platform.yml", InventoryID: &inventory, TaskParams: db.MapStringAnyField{"limit": []string{"test46"}}}}
	d, err := s.repo.AddDevice(context.Background(), 1, rcd.DeviceBinding{Name: "test", Address: "127.0.0.1", HostAlias: "test46", InventoryID: 4, TemplateID: 3}, "operator")
	if err != nil {
		t.Fatal(err)
	}
	p := TaskPool{store: s}
	task := db.Task{TemplateID: 3, Environment: `{"injected":true}`, Playbook: "wrong.yml", Params: db.MapStringAnyField{"limit": []string{"all"}}}
	unlock, existing, err := p.prepareRCDInspection(&task, 1)
	if unlock != nil {
		unlock()
	}
	if err != nil || existing != nil || task.Environment != "{}" || task.Playbook != "" || len(task.Params) != 0 {
		t.Fatal(task, existing, err)
	}
	s.pending = []db.TaskWithTpl{{Task: db.Task{ID: 90, Status: task_logger.TaskRunningStatus}}}
	unlock, existing, err = p.prepareRCDInspection(&task, 1)
	if unlock != nil {
		unlock()
	}
	if err != nil || existing == nil || existing.ID != 90 {
		t.Fatal(existing, err)
	}
	task.ID = 91
	task.ProjectID = 1
	vars := map[string]any{"rcd_platform_inspection": "injected"}
	if err = rcdInspectionExtraVars(s, task, vars); err != nil {
		t.Fatal(err)
	}
	result := vars["rcd_platform_inspection"].(map[string]any)
	if result["device_id"] != d.ID || result["task_id"] != 91 {
		t.Fatal(vars)
	}
	s.template.Playbook = "arbitrary.yml"
	unlock, _, err = p.prepareRCDInspection(&task, 1)
	if unlock != nil {
		unlock()
	}
	if err == nil {
		t.Fatal("changed template bypassed guard")
	}
}

func TestRCDDisabledExtensionDoesNotChangeNativeVariables(t *testing.T) {
	t.Setenv("SEMAPHORE_RCD_PACKAGES_PATH", "")
	vars := map[string]any{"rcd_platform_inspection": "user value", "other": 123}
	if err := rcdInspectionExtraVars(nil, db.Task{}, vars); err != nil {
		t.Fatal(err)
	}
	if vars["rcd_platform_inspection"] != "user value" || vars["other"] != 123 {
		t.Fatal(vars)
	}
}

func TestRCDHostSnapshotRetainedWithoutInventingFreshness(t *testing.T) {
	store := dbsql.InitConfigCreateTestStore()
	defer store.Close()
	if _, err := store.Sql().Db.Exec("insert into project(id,created,name) values(1,CURRENT_TIMESTAMP,'RCD')"); err != nil {
		t.Fatal(err)
	}
	repo := store.RCDRepository()
	d, err := repo.AddDevice(context.Background(), 1, rcd.DeviceBinding{Name: "test", Address: "127.0.0.1", HostAlias: "test46", InventoryID: 4, TemplateID: 3}, "operator")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	at := time.Now().UTC()
	components := []rcd.ComponentObservation{{Component: "manager", State: "stopped"}, {Component: "agent", State: "stopped"}, {Component: "lower", State: "unknown"}}
	host := &rcd.HostStatus{SchemaVersion: 1, ObservedAt: at.Format(time.RFC3339Nano), Available: true}
	if err = repo.AcceptObservation(ctx, 1, d.ID, 10, at, components, "", host); err != nil {
		t.Fatal(err)
	}
	failed := &rcd.HostStatus{SchemaVersion: 1, ObservedAt: at.Add(time.Minute).Format(time.RFC3339Nano), Error: "metrics unavailable"}
	if err = repo.AcceptObservation(ctx, 1, d.ID, 11, at.Add(time.Minute), components, "", failed); err != nil {
		t.Fatal(err)
	}
	d, err = repo.Device(ctx, 1, d.ID)
	if err != nil || d.HostStatus == nil || d.HostStatus.ObservedAt != host.ObservedAt || d.HostStatus.LastAttemptAt != failed.ObservedAt || d.HostStatus.Error == "" {
		t.Fatal(d, err)
	}
	if err = repo.AcceptObservation(ctx, 1, d.ID, 12, at.Add(2*time.Minute), nil, "SSH failed"); err != nil {
		t.Fatal(err)
	}
	if err = repo.AcceptObservation(ctx, 1, d.ID, 9, at, components, "", host); err != nil {
		t.Fatal(err)
	}
	d, err = repo.Device(ctx, 1, d.ID)
	if err != nil || d.LastTaskID != 12 || d.HostStatus.ObservedAt != host.ObservedAt || d.LastError != "SSH failed" {
		t.Fatal(d, err)
	}
}
