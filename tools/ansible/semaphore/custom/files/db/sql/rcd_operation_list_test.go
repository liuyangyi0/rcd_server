// SPDX-License-Identifier: MIT
package sql

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"testing"

	"github.com/semaphoreui/semaphore/services/rcd"
)

func TestRCDOperationPageOnlyDecodesCurrentPageAndReconcilesUnfinishedTasks(t *testing.T) {
	store := InitConfigCreateTestStore()
	defer store.Close()
	db := store.Sql().Db
	if _, err := db.Exec("insert into project(id,created,name) values(1,CURRENT_TIMESTAMP,'one'),(2,CURRENT_TIMESTAMP,'two')"); err != nil {
		t.Fatal(err)
	}
	repo := store.RCDRepository()
	insert := func(project, task int, state string, operation rcd.Operation) {
		t.Helper()
		operation.ID = fmt.Sprintf("%064x", task)
		body, err := json.Marshal(operation)
		if err != nil {
			t.Fatal(err)
		}
		const stmt = "insert into rcd_operation(project_id,id,request_key,request_hash,nonce,body,state,revision,task_id,created_at) values(?,?,?,'internal','secret',?,?,1,?,'2026-10-22T00:00:00Z')"
		if _, err = db.Exec(repo.Bind(stmt), project, operation.ID, operation.ID, string(body), state, task); err != nil {
			t.Fatal(err)
		}
	}
	release := rcd.Operation{
		Actor: "Émilie", Request: rcd.OperationRequest{Action: "upgrade"},
		Package: rcd.Manifest{Component: "lower", ReleaseID: "rev%_1", Version: "1.1"},
		Targets: []rcd.ReleaseTarget{
			{DeviceID: "alpha", Error: "nonsearchable"},
			{DeviceID: "beta", HostAlias: "host_b"},
			{DeviceID: "gamma", Name: "泵站三", Address: "192.0.2.31"},
		},
	}
	for i := 1; i <= 21; i++ {
		insert(1, i, "succeeded", release)
	}
	insert(2, 22, "running", release)
	control := rcd.Operation{Request: rcd.OperationRequest{Kind: "service_control", Component: "agent", Action: "recover"}}
	insert(1, 23, "unknown", control)
	insert(1, 24, "failed_before_execution", control)
	insert(1, 0, "created", control)
	ctx := context.Background()
	tasks, err := repo.PendingOperationTasks(ctx, 1)
	if err != nil || !reflect.DeepEqual(tasks, []int{23}) {
		t.Fatal(tasks, err)
	}
	// Valid JSON but incompatible detail schema. Off-page operation details
	// must not be decoded while listing or searching the first page.
	if _, err := db.Exec(repo.Bind("update rcd_operation set body=? where project_id=1 and task_id=1"), `{"actor":"Émilie","targets":[{"stages":"old schema"}]}`); err != nil {
		t.Fatal(err)
	}
	check := func(page int, state, kind, search string, count, size, first int) {
		t.Helper()
		filter := rcd.OperationFilter{Page: page, PageSize: 20, State: state, Kind: kind, Search: search}
		items, total, err := repo.ListOperations(ctx, 1, filter)
		if err != nil || items == nil || total != count || len(items) != size || (size > 0 && items[0].TaskID != first) {
			t.Fatalf("%+v total=%d items=%d err=%v", filter, total, len(items), err)
		}
	}
	check(1, "", "", "", 24, 20, 24)
	check(1, "succeeded", "release", "", 21, 20, 21)
	check(1, "", "release", "  ÉMILIE  ", 21, 20, 21)
	check(1, "unknown", "service_control", "agent recover", 1, 1, 23)
	check(1, "", "service_control", "24", 1, 1, 24)
	check(1, "succeeded", "service_control", "", 0, 0, 0)
	check(3, "", "", "émilie", 21, 0, 0)
	for _, q := range []string{"rev%_1", "host_b", "泵站三", "192.0.2.31", "gamma", "alpha", "lower upgrade"} {
		check(1, "", "release", q, 20, 20, 21)
	}
	for _, q := range []string{"secret", "internal", "rev%1", "nonsearchable", "old schema"} {
		check(1, "", "", q, 0, 0, 0)
	}
	// Listing a page whose own details cannot be decoded must still fail.
	if _, _, err := repo.ListOperations(ctx, 1, rcd.OperationFilter{Page: 2, PageSize: 20, Kind: "release"}); err == nil {
		t.Fatal("unreadable current page was silently discarded")
	}
}
