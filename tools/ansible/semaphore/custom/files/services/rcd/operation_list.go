// SPDX-License-Identifier: MIT
package rcd

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// Reconcile unfinished tasks before applying filters. A task which just
// finished may now belong to a different page or state. Never open a native
// task or read a result file for an already terminal operation.
func (r *Repository) PendingOperationTasks(ctx context.Context, project int) ([]int, error) {
	query := "select distinct task_id from rcd_operation where project_id=? and task_id>0 and state not in (" +
		placeholders(len(terminalOperationStates)) + ")"
	args := []any{project}
	for _, state := range terminalOperationStates {
		args = append(args, state)
	}
	rows, err := r.DB.QueryContext(ctx, r.Bind(query), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int
	for rows.Next() {
		var taskID int
		if err = rows.Scan(&taskID); err != nil {
			return nil, err
		}
		ids = append(ids, taskID)
	}
	return ids, rows.Err()
}

type OperationFilter struct {
	State, Kind, Search string
	Page, PageSize      int
}

func placeholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

// Paths are fixed by the public Operation contract, never supplied by HTTP.
// Keep the original JSON body intact, including historical release rows with
// no request.kind. No migration or search index backfill is required.
func (r *Repository) operationField(path string) string {
	switch r.Dialect {
	case "postgres":
		return "json_extract_path_text(cast(body as json),'" + strings.ReplaceAll(path, ".", "','") + "')"
	case "mysql":
		return "json_unquote(json_extract(body,'$." + path + "'))"
	default:
		return "json_extract(body,'$." + path + "')"
	}
}

func (r *Repository) operationComponent() string {
	field := r.operationField
	return "case when " + field("request.kind") + "='service_control' then " +
		field("request.component") + " else " + field("package.component") + " end"
}

const operationOrder = " order by created_at desc,id desc"

// Unicode case folding and literal substring matching must be the same on
// SQLite, MySQL and PostgreSQL. Stream only searchable public columns, never
// stages, acceptance reports, failure text, release notes or private fields.
// Only IDs on the requested page survive the scan.
func (r *Repository) searchOperationIDs(ctx context.Context, tx *sql.Tx, where string, args []any, search string, offset, size int) ([]string, int, error) {
	field := r.operationField
	columns := []string{
		field("package.version"), field("package.release_id"), r.operationComponent(),
		field("request.action"), field("actor"), "id", "task_id",
	}
	for i := 0; i < maxReleaseTargets; i++ {
		path := fmt.Sprintf("targets[%d].", i)
		if r.Dialect == "postgres" {
			path = fmt.Sprintf("targets.%d.", i)
		}
		for _, key := range []string{"name", "address", "host_alias", "device_id"} {
			columns = append(columns, field(path+key))
		}
	}
	query := "select " + strings.Join(columns, ",") + " from rcd_operation" + where + operationOrder
	rows, err := tx.QueryContext(ctx, r.Bind(query), args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	values := make([]sql.NullString, len(columns))
	scans := make([]any, len(columns))
	parts := make([]string, len(columns))
	for i := range values {
		scans[i] = &values[i]
	}
	var ids []string
	total := 0
	for rows.Next() {
		if err := rows.Scan(scans...); err != nil {
			return nil, 0, err
		}
		for i := range values {
			parts[i] = values[i].String
		}
		if strings.Contains(strings.ToLower(strings.Join(parts, " ")), search) {
			if total >= offset && len(ids) < size {
				ids = append(ids, parts[5])
			}
			total++
		}
	}
	return ids, total, rows.Err()
}

func (r *Repository) ListOperations(ctx context.Context, project int, f OperationFilter) ([]Operation, int, error) {
	if f.Page < 1 || f.Page > 1000000 || (f.PageSize != 20 && f.PageSize != 50 && f.PageSize != 100) ||
		(f.Kind != "" && f.Kind != "release" && f.Kind != "service_control") || len(f.Search) > 128 {
		return nil, 0, ErrInvalid
	}
	where := " where project_id=?"
	args := []any{project}
	if f.State != "" {
		where += " and state=?"
		args = append(args, f.State)
	}
	if f.Kind != "" {
		comparison := "="
		if f.Kind == "release" {
			comparison = "<>"
		}
		where += " and coalesce(" + r.operationField("request.kind") + ",'')" + comparison + "'service_control'"
	}

	tx, err := r.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable, ReadOnly: true})
	if err != nil {
		return nil, 0, err
	}
	defer tx.Rollback()
	var total int
	offset := (f.Page - 1) * f.PageSize
	if search := strings.ToLower(strings.TrimSpace(f.Search)); search != "" {
		var ids []string
		ids, total, err = r.searchOperationIDs(ctx, tx, where, args, search, offset, f.PageSize)
		if err != nil {
			return nil, 0, err
		}
		if len(ids) == 0 {
			return []Operation{}, total, tx.Commit()
		}
		where = " where project_id=? and id in (" + placeholders(len(ids)) + ")"
		args = []any{project}
		for _, id := range ids {
			args = append(args, id)
		}
		offset = 0
	} else if err = tx.QueryRowContext(ctx, r.Bind("select count(*) from rcd_operation"+where), args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	query := "select body,state,revision,task_id from rcd_operation" + where + operationOrder + " limit ? offset ?"
	rows, err := tx.QueryContext(ctx, r.Bind(query), append(args, f.PageSize, offset)...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	items := make([]Operation, 0, f.PageSize)
	for rows.Next() {
		item, err := scanOperation(rows)
		if err != nil {
			return nil, 0, err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return items, total, tx.Commit()
}
