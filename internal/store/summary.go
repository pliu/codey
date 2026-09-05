package store

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/pliu/codey/internal/session"
)

// The projection names public fields explicitly; adding a checkpoint field
// to Session cannot silently expose it through list or detail responses.
const summaryQuery = `SELECT json_object(
 'id', json_extract(s.data, '$.id'),
 'mode', json_extract(s.data, '$.mode'),
 'repo_url', json_extract(s.data, '$.repo_url'),
 'provider', json_extract(s.data, '$.provider'),
 'agent', json_extract(s.data, '$.agent'),
 'owner', json_extract(s.data, '$.owner'),
 'repo', json_extract(s.data, '$.repo'),
 'prompt', json_extract(s.data, '$.prompt'),
 'base_branch', json_extract(s.data, '$.base_branch'),
 'branch', json_extract(s.data, '$.branch'),
 'pr_number', json_extract(s.data, '$.pr_number'),
 'pr_url', json_extract(s.data, '$.pr_url'),
 'issue_number', json_extract(s.data, '$.issue_number'),
 'issue_url', json_extract(s.data, '$.issue_url'),
 'status', json_extract(s.data, '$.status'),
 'consecutive_errors', json_extract(s.data, '$.consecutive_errors'),
 'error', json_extract(s.data, '$.error'),
 'created_at', json_extract(s.data, '$.created_at'),
 'updated_at', json_extract(s.data, '$.updated_at'),
 'agent_auto_selected', json(CASE WHEN json_extract(s.data, '$.agent_auto_selected') THEN 'true' ELSE 'false' END),
 'new_repo', json(CASE WHEN json_extract(s.data, '$.new_repo') THEN 'true' ELSE 'false' END),
 'private', json(CASE WHEN json_extract(s.data, '$.private') THEN 'true' ELSE 'false' END)
), COALESCE(r.n, 0), COALESCE(r.cost, 0), COALESCE(r.duration, 0)
FROM sessions s LEFT JOIN (
 SELECT session_id, COUNT(*) n, SUM(cost_usd) cost, SUM(duration_seconds) duration
 FROM agent_runs GROUP BY session_id
) r ON r.session_id = s.id `

func (st *SQLite) ListSummaries() ([]session.Summary, error) {
	return st.summaries("ORDER BY s.created_at, s.id")
}
func (st *SQLite) GetSummary(id string) (session.Summary, bool, error) {
	summaries, err := st.summaries("WHERE s.id = ?", id)
	if err != nil || len(summaries) == 0 {
		return session.Summary{}, false, err
	}
	return summaries[0], true, nil
}
func (st *SQLite) summaries(suffix string, args ...any) ([]session.Summary, error) {
	rows, err := st.db.Query(summaryQuery+suffix, args...)
	if err != nil {
		return nil, fmt.Errorf("session summaries: %w", err)
	}
	defer rows.Close()
	out := make([]session.Summary, 0)
	for rows.Next() {
		var raw string
		var s session.Summary
		if err := rows.Scan(&raw, &s.AgentRunCount, &s.TotalCostUSD, &s.TotalTimeSeconds); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(raw), &s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// Store exact elapsed durations once so summary queries never load prompts
// or outputs. Old records are backfilled with the same Go timestamp math as
// the run-detail reader; the migration is atomic and only runs once.
func (st *SQLite) migrateRunDurations() error {
	present, err := st.hasColumn("agent_runs", "duration_seconds")
	if err != nil || present {
		return err
	}
	tx, err := st.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec("ALTER TABLE agent_runs ADD COLUMN duration_seconds REAL NOT NULL DEFAULT 0"); err != nil {
		return err
	}
	rows, err := tx.Query("SELECT id, started_at, completed_at FROM agent_runs")
	if err != nil {
		return err
	}
	type duration struct {
		id      int64
		seconds float64
	}
	var durations []duration
	for rows.Next() {
		var id int64
		var start, end string
		if err = rows.Scan(&id, &start, &end); err != nil {
			rows.Close()
			return err
		}
		started, e := time.Parse(time.RFC3339Nano, start)
		if e != nil {
			rows.Close()
			return e
		}
		completed, e := time.Parse(time.RFC3339Nano, end)
		if e != nil {
			rows.Close()
			return e
		}
		durations = append(durations, duration{id, max(0, completed.Sub(started).Seconds())})
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, d := range durations {
		if _, err = tx.Exec("UPDATE agent_runs SET duration_seconds=? WHERE id=?", d.seconds, d.id); err != nil {
			return err
		}
	}
	return tx.Commit()
}
