package db

import (
	"context"
	"time"
)

type HardlinkRecord struct {
	TimeMs     int64  `json:"timeMs"`
	Source     string `json:"source"`
	Target     string `json:"target"`
	Status     string `json:"status"`
	Reason     string `json:"reason"`
	SavedBytes int64  `json:"savedBytes"`
}

// QueueHardlinks commits the plan before any file is changed. Repeated targets
// have distinct positions so that a later skip cannot overwrite a success.
func (d *DB) QueueHardlinks(job, root string, entries []HardlinkRecord) error {
	tx, err := d.conn.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stmt, err := tx.Prepare(`INSERT INTO hardlink_history(job_id,position,root_path,time_ms,source,target) VALUES(?,?,?,?,?,?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	now := time.Now().UnixMilli()
	for pos, item := range entries {
		if _, err = stmt.Exec(job, pos, root, now, item.Source, item.Target); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (d *DB) FinishHardlink(job string, pos int, status, reason string, savedBytes int64) error {
	_, err := d.conn.Exec(`UPDATE hardlink_history SET time_ms=?,status=?,reason=?,saved_bytes=? WHERE job_id=? AND position=?`, time.Now().UnixMilli(), status, reason, savedBytes, job, pos)
	return err
}

func (d *DB) CancelPendingHardlinks(job string) error {
	_, err := d.conn.Exec(`UPDATE hardlink_history SET time_ms=?,status='cancelled',reason='任务已停止，未完成合并' WHERE job_id=? AND status='pending'`, time.Now().UnixMilli(), job)
	return err
}

type HardlinkPage struct {
	Items []HardlinkRecord `json:"items"`
	Total int              `json:"total"`
	Page  int              `json:"page"`
	Pages int              `json:"pages"`
}

func (d *DB) HardlinkHistory(ctx context.Context, root, status, keyword string, page int) (HardlinkPage, error) {
	const limit = 20
	out := HardlinkPage{Items: []HardlinkRecord{}}
	where := " WHERE root_path=?"
	args := []any{root}
	if status != "" {
		where += " AND status=?"
		args = append(args, status)
	}
	if keyword != "" {
		where += " AND (instr(lower(source),lower(?))>0 OR instr(lower(target),lower(?))>0)"
		args = append(args, keyword, keyword)
	}
	tx, err := d.conn.BeginTx(ctx, nil)
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM hardlink_history"+where, args...).Scan(&out.Total); err != nil {
		return out, err
	}
	out.Pages = max(1, (out.Total+limit-1)/limit)
	out.Page = min(out.Pages, max(1, page))
	rows, err := tx.QueryContext(ctx, "SELECT time_ms,source,target,status,reason,saved_bytes FROM hardlink_history"+where+" ORDER BY id DESC LIMIT ? OFFSET ?", append(args, limit, (out.Page-1)*limit)...)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var item HardlinkRecord
		if err = rows.Scan(&item.TimeMs, &item.Source, &item.Target, &item.Status, &item.Reason, &item.SavedBytes); err != nil {
			return out, err
		}
		out.Items = append(out.Items, item)
	}
	return out, rows.Err()
}
