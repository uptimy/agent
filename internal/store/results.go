package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/uptimy/agent/internal/monitor"
)

// InsertResult records a healthcheck result.
func (s *Store) InsertResult(ctx context.Context, r monitor.Result) error {
	_, err := s.db.ExecContext(ctx,
		"INSERT INTO results (monitor_id, ts, ok, latency_ms, message, status_code, error_class, status) VALUES (?, ?, ?, ?, ?, ?, ?, ?)",
		r.MonitorID, r.Time.UnixMilli(), r.OK, r.LatencyMS, r.Message, r.StatusCode, r.ErrorClass, r.Status)
	if err != nil {
		return err
	}
	// A check that started before midnight is saved after it.
	return s.changedAt(ctx, r.MonitorID, r.Time)
}

// RecentResults returns the newest limit results, oldest first.
func (s *Store) RecentResults(ctx context.Context, monitorID int64, limit int) ([]monitor.Result, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT monitor_id, ts, ok, latency_ms, message, status_code, error_class FROM (
		SELECT * FROM results WHERE monitor_id = ? ORDER BY ts DESC LIMIT ?
	) ORDER BY ts`, monitorID, limit)
	if err != nil {
		return nil, err
	}
	return scanResults(rows)
}

// ResultsSince returns results newer than since, oldest first.
func (s *Store) ResultsSince(ctx context.Context, monitorID int64, since time.Time) ([]monitor.Result, error) {
	rows, err := s.db.QueryContext(ctx,
		"SELECT monitor_id, ts, ok, latency_ms, message, status_code, error_class FROM results WHERE monitor_id = ? AND ts >= ? ORDER BY ts",
		monitorID, since.UnixMilli())
	if err != nil {
		return nil, err
	}
	return scanResults(rows)
}

func scanResults(rows *sql.Rows) ([]monitor.Result, error) {
	defer rows.Close()
	out := []monitor.Result{}
	for rows.Next() {
		var r monitor.Result
		var ts int64
		if err := rows.Scan(&r.MonitorID, &ts, &r.OK, &r.LatencyMS, &r.Message, &r.StatusCode, &r.ErrorClass); err != nil {
			return nil, err
		}
		r.Time = fromMillis(ts)
		out = append(out, r)
	}
	return out, rows.Err()
}

// Uptime summarizes results newer than since.
type Uptime struct {
	Checks int      `json:"checks"`
	Ratio  *float64 `json:"ratio"` // nil when there are no checks
}

// UptimeSince computes the uptime ratio since a time, from raw results: for
// the last 24 hours. Longer windows use History.
func (s *Store) UptimeSince(ctx context.Context, monitorID int64, since time.Time) (Uptime, error) {
	var u Uptime
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FILTER (WHERE NOT maint), AVG(ok) FILTER (WHERE NOT maint)
		FROM (SELECT x.ok, `+inPublicMaintenance+` AS maint
			FROM results x WHERE x.monitor_id = ? AND x.ts >= ?)`,
		monitorID, since.UnixMilli()).Scan(&u.Checks, &u.Ratio)
	return u, err
}

// Latency is the response times of the checks that were up in a window.
// Pages show the p95 from 20 samples on and the slowest check below that,
// where the p95 would be the slowest anyway.
type Latency struct {
	Samples int    `json:"samples"`
	P95MS   *int64 `json:"p95_ms"` // nearest rank; nil without samples
	MaxMS   *int64 `json:"max_ms"`
}

// LatencySince computes the response times of checks that were up since a
// time, from raw results. One statement, so the count, the slowest and the
// p95 (nearest rank, ceil(0.95 n)) describe the same rows.
func (s *Store) LatencySince(ctx context.Context, monitorID int64, since time.Time) (Latency, error) {
	var l Latency
	var max, p95 int64
	err := s.db.QueryRowContext(ctx, `SELECT n, mx, latency_ms FROM (
			SELECT latency_ms,
				ROW_NUMBER() OVER (ORDER BY latency_ms) AS rn,
				COUNT(*) OVER () AS n,
				MAX(latency_ms) OVER () AS mx
			FROM results WHERE monitor_id = ? AND ts >= ? AND ok)
		WHERE rn = (95 * n + 99) / 100`, monitorID, since.UnixMilli()).Scan(&l.Samples, &max, &p95)
	if errors.Is(err, sql.ErrNoRows) {
		return l, nil
	}
	if err != nil {
		return l, err
	}
	l.MaxMS, l.P95MS = &max, &p95
	return l, nil
}

// InsertEvent records a status transition.
func (s *Store) InsertEvent(ctx context.Context, e monitor.Event) (monitor.Event, error) {
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		var err error
		e.ID, err = insertEvent(ctx, tx, e)
		return err
	})
	return e, err
}

// insertEvent records a status transition. Acknowledgements and reminders
// are about one outage, so any change ends them: a reminder still waiting
// to go out would now be wrong.
func insertEvent(ctx context.Context, tx *sql.Tx, e monitor.Event) (int64, error) {
	res, err := tx.ExecContext(ctx, "INSERT INTO events (monitor_id, ts, status, message) VALUES (?, ?, ?, ?)",
		e.MonitorID, e.Time.UnixMilli(), e.Status, e.Message)
	if err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM acknowledgements WHERE monitor_id = ?", e.MonitorID); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE alert_deliveries SET state = 'suppressed', detail = ?, done_at = ?
		WHERE state = 'pending' AND alert_id IN
			(SELECT id FROM alerts WHERE monitor_id = ? AND type IN ('reminder', 'acknowledged'))`,
		"its status changed first", e.Time.UnixMilli(), e.MonitorID); err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// ListEvents returns the newest events, newest first. monitorID 0 means all monitors.
func (s *Store) ListEvents(ctx context.Context, monitorID int64, limit int) ([]monitor.Event, error) {
	q := "SELECT id, monitor_id, ts, status, message FROM events"
	args := []any{}
	if monitorID != 0 {
		q += " WHERE monitor_id = ?"
		args = append(args, monitorID)
	}
	q += " ORDER BY ts DESC, id DESC LIMIT ?"
	args = append(args, limit)
	return s.queryEvents(ctx, q, args...)
}

// ListOutageEvents returns the newest outages of the given monitors and
// their recoveries, newest first: the newest limit downs (by index, however
// much up ↔ degraded flapping there is), each with the up or degraded right
// after it (pauses between don't count).
func (s *Store) ListOutageEvents(ctx context.Context, monitorIDs []int64, limit int) ([]monitor.Event, error) {
	if len(monitorIDs) == 0 {
		return []monitor.Event{}, nil
	}
	ids := strings.TrimSuffix(strings.Repeat("?,", len(monitorIDs)), ",")
	args := make([]any, 0, len(monitorIDs)+2)
	for _, id := range monitorIDs {
		args = append(args, id)
	}
	args = append(args, limit, limit)
	return s.queryEvents(ctx, `WITH downs AS (
			SELECT id, monitor_id, ts FROM events WHERE status = 'down' AND monitor_id IN (`+ids+`)
			ORDER BY ts DESC, id DESC LIMIT ?),
		recoveries AS (
			SELECT (SELECT n.id FROM events n
				WHERE n.monitor_id = d.monitor_id AND n.ts >= d.ts AND (n.ts > d.ts OR n.id > d.id)
					AND n.status IN ('up', 'degraded', 'down')
				ORDER BY n.ts, n.id LIMIT 1) AS id
			FROM downs d)
		SELECT id, monitor_id, ts, status, message FROM events
		WHERE id IN (SELECT id FROM downs)
			OR (id IN (SELECT id FROM recoveries) AND status != 'down')
		ORDER BY ts DESC, id DESC LIMIT ?`, args...)
}

func (s *Store) queryEvents(ctx context.Context, q string, args ...any) ([]monitor.Event, error) {
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []monitor.Event{}
	for rows.Next() {
		var e monitor.Event
		var ts int64
		if err := rows.Scan(&e.ID, &e.MonitorID, &ts, &e.Status, &e.Message); err != nil {
			return nil, err
		}
		e.Time = fromMillis(ts)
		out = append(out, e)
	}
	return out, rows.Err()
}

// LastEvent returns the newest event for a monitor, or ErrNotFound.
func (s *Store) LastEvent(ctx context.Context, monitorID int64) (monitor.Event, error) {
	events, err := s.ListEvents(ctx, monitorID, 1)
	if err != nil {
		return monitor.Event{}, err
	}
	if len(events) == 0 {
		return monitor.Event{}, ErrNotFound
	}
	return events[0], nil
}

// IsNotFound reports whether err is ErrNotFound.
func IsNotFound(err error) bool { return errors.Is(err, ErrNotFound) }
