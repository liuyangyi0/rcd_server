package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"rcd_manager/internal/domain"
	"reflect"
)

// ErrHistoryConflict leaves the original evidence and its gap intact. It is
// specific to one identity, so unrelated candidates can still be examined.
var ErrHistoryConflict = errors.New("command history evidence conflict")

// Old ambiguous flags remain until the lower's full retained event stream can
// prove recovery. Merely reading a terminal snapshot is never sufficient.
func (r *Repository) CommandHistoryRepairCandidates(ctx context.Context, gateway string, before domain.PendingCommand, limit int) ([]domain.CommandDetail, error) {
	if limit < 1 || limit > 32 {
		return nil, domain.ErrInvalid
	}
	rows, err := r.db.QueryContext(ctx, `SELECT t.command_id FROM command_trace t JOIN command_audit c ON c.id=t.command_id
	 WHERE t.gateway=? AND t.history_gap=1 AND t.snapshot IS NOT NULL
	 AND COALESCE(json_extract(t.snapshot,'$.audit_incomplete'),1)=0
	 AND json_extract(t.snapshot,'$.phase') IN ('AckReceived','Failed','Expired','Unknown','SentUnconfirmed')
	 AND (?='' OR (c.started_at,c.id)<(?,?))
	 ORDER BY c.started_at DESC,c.id DESC LIMIT ?`, gateway, before.ID, encodeTime(before.StartedAt), before.ID, limit)
	if err != nil {
		return nil, err
	}
	ids := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	result := make([]domain.CommandDetail, 0, len(ids))
	for _, id := range ids {
		d, err := r.CommandDetail(ctx, id)
		if errors.Is(err, domain.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		result = append(result, d)
	}
	return result, nil
}

// Caller has scanned from cursor zero, without a gap, through this command's
// terminal revision. Repair events and clear the flag in the same transaction.
// Do not alter the result already returned to the OPC client, audit identity,
// unrelated commands, source cursor or the lower's own incomplete flag.
func (r *Repository) RestoreCommandHistory(ctx context.Context, source, manager string, events []domain.TrackedCommand) (bool, error) {
	if len(events) < 2 || len(events) > 256 || events[0].Phase != "Accepted" {
		return false, domain.ErrInvalid
	}
	last := events[len(events)-1]
	if !last.Terminal() || last.AuditIncomplete || last.ManagerInstanceID != manager {
		return false, domain.ErrInvalid
	}
	previous := uint64(0)
	size := 0
	for _, v := range events {
		if err := v.Validate(); err != nil {
			return false, err
		}
		if v.CommandID != last.CommandID || v.ManagerInstanceID != manager || v.GatewayInstanceID != last.GatewayInstanceID || v.BootID != last.BootID || v.PortID != last.PortID || v.RequestHash != last.RequestHash || v.Revision <= previous {
			return false, domain.ErrInvalid
		}
		previous = v.Revision
		raw, _ := json.Marshal(v)
		size += len(raw)
	}
	if size > 2<<20 {
		return false, domain.ErrInvalid
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var owner, gateway, boot, port, hash string
	var revision uint64
	var raw sql.NullString
	var gap bool
	err = tx.QueryRowContext(ctx, `SELECT c.source_id,t.gateway,t.boot,t.port,t.request_hash,t.revision,t.snapshot,t.history_gap FROM command_trace t JOIN command_audit c ON c.id=t.command_id WHERE t.command_id=?`, last.CommandID).Scan(&owner, &gateway, &boot, &port, &hash, &revision, &raw, &gap)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if owner != source || gateway != last.GatewayInstanceID || boot != last.BootID || port != last.PortID || hash != last.RequestHash {
		return false, fmt.Errorf("%w: history repair pinned target mismatch", ErrHistoryConflict)
	}
	if !gap || revision > last.Revision {
		return false, nil
	}
	if revision == last.Revision && raw.Valid {
		var current domain.TrackedCommand
		if err = json.Unmarshal([]byte(raw.String), &current); err != nil {
			return false, err
		}
		if !reflect.DeepEqual(current, last) {
			return false, fmt.Errorf("%w: history repair snapshot differs at the same revision", ErrHistoryConflict)
		}
	}
	for _, v := range events {
		encoded, _ := json.Marshal(v)
		var existing string
		err = tx.QueryRowContext(ctx, `SELECT snapshot FROM command_trace_events WHERE command_id=? AND revision=?`, v.CommandID, v.Revision).Scan(&existing)
		if err == nil {
			var prior domain.TrackedCommand
			if err = json.Unmarshal([]byte(existing), &prior); err != nil {
				return false, err
			}
			if !reflect.DeepEqual(prior, v) {
				return false, fmt.Errorf("%w: history event differs at the same revision", ErrHistoryConflict)
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
		if _, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO command_trace_events VALUES(?,?,?)`, v.CommandID, v.Revision, string(encoded)); err != nil {
			return false, err
		}
	}
	encoded, _ := json.Marshal(last)
	if _, err = tx.ExecContext(ctx, `UPDATE command_trace SET history_gap=0,snapshot=?,revision=? WHERE command_id=?`, string(encoded), last.Revision, last.CommandID); err != nil {
		return false, err
	}
	if err = tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}
