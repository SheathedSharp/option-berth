package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

// RunExitRow is the durable form of one run that has ended. It deliberately
// carries the fields needed to render runs.list and status without importing
// the runtime service's run registry into the store package.
type RunExitRow struct {
	ID         string    `json:"id"`
	PID        int       `json:"pid"`
	Group      string    `json:"group"`
	Name       string    `json:"name"`
	Cmd        string    `json:"cmd"`
	// Argv is the exact vector the run was started with. Old rows read as nil:
	// their command survives only in Cmd, and they cannot be restarted
	// faithfully.
	Argv       []string  `json:"argv,omitempty"`
	Cwd        string    `json:"cwd"`
	PortHint   int       `json:"port_hint"`
	StartedAt  time.Time `json:"started_at"`
	ConfigPath string    `json:"config_path"`
	StartID    string    `json:"start_id"`
	Origin     string    `json:"origin"`
	LogPath    string    `json:"log_path"`
	LogOffset  int64     `json:"log_offset"`
	Code       int       `json:"code"`
	Reason     string    `json:"reason"`
	ExitedAt   time.Time `json:"exited_at"`
	LastLines  []string  `json:"last_lines"`
}

// RunExitLimit is the number of finished runs retained by the runtime.service. The
// registry applies the same bound in memory; keeping it here makes the SQL
// query's retention contract explicit at the storage boundary.
const RunExitLimit = 100

// AppendRunExit records one finished run and prunes older rows so only the
// newest RunExitLimit entries remain.
func (s *Store) AppendRunExit(row RunExitRow) error {
	return s.writeRunExit(row, false)
}

// EnsureRunExit makes recovery idempotent if a mirror survived the SQLite
// commit. An existing outcome for the same generation takes precedence over
// the inferred ending. Ordinary exit events retain their append semantics.
func (s *Store) EnsureRunExit(row RunExitRow) error {
	return s.writeRunExit(row, true)
}

func (s *Store) writeRunExit(row RunExitRow, recovery bool) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("store: run exit store is not open")
	}
	if row.StartedAt.IsZero() {
		row.StartedAt = row.ExitedAt
	}
	if row.ExitedAt.IsZero() {
		row.ExitedAt = time.Now()
	}
	lines := row.LastLines
	if lines == nil {
		lines = []string{}
	}
	raw, err := json.Marshal(lines)
	if err != nil {
		return fmt.Errorf("store: encoding run exit log: %w", err)
	}
	argv := row.Argv
	if argv == nil {
		argv = []string{}
	}
	rawArgv, err := json.Marshal(argv)
	if err != nil {
		return fmt.Errorf("store: encoding run exit argv: %w", err)
	}

	s.wmu.Lock()
	defer s.wmu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: beginning run exit transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if recovery {
		var exists bool
		err := tx.QueryRow(`SELECT EXISTS(
			SELECT 1 FROM run_exits WHERE run_id = ? AND pid = ? AND started_at = ?
		)`, row.ID, row.PID, timeToString(row.StartedAt)).Scan(&exists)
		if err != nil {
			return fmt.Errorf("store: checking recovered exit: %w", err)
		}
		if exists {
			return nil
		}
	}
	_, err = tx.Exec(`
		INSERT INTO run_exits(
			run_id, pid, group_name, service_name, cmd, argv, cwd, port_hint,
			started_at, config_path, start_id, origin, log_path, log_offset,
			code, reason, exited_at, last_lines
		) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		row.ID, row.PID, row.Group, row.Name, row.Cmd, string(rawArgv), row.Cwd, row.PortHint,
		timeToString(row.StartedAt), row.ConfigPath, row.StartID, row.Origin,
		row.LogPath, row.LogOffset, row.Code, row.Reason, timeToString(row.ExitedAt),
		string(raw),
	)
	if err != nil {
		return fmt.Errorf("store: recording run exit: %w", err)
	}
	_, err = tx.Exec(`
		DELETE FROM run_exits
		WHERE id NOT IN (SELECT id FROM run_exits ORDER BY exited_at DESC, id DESC LIMIT ?)`, RunExitLimit)
	if err != nil {
		return fmt.Errorf("store: pruning run exits: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: committing run exit: %w", err)
	}
	return nil
}

// RunExits returns finished runs newest first. A non-positive limit uses the
// registry's bounded history size.
func (s *Store) RunExits(limit int) ([]RunExitRow, error) {
	return s.RunExitsContext(context.Background(), limit)
}

func scanRunExit(scanner interface{ Scan(dest ...any) error }) (RunExitRow, error) {
	var (
		row    RunExitRow
		argv   sql.NullString
		start  string
		exited string
		lines  string
	)
	if err := scanner.Scan(
		&row.ID, &row.PID, &row.Group, &row.Name, &row.Cmd, &argv, &row.Cwd, &row.PortHint,
		&start, &row.ConfigPath, &row.StartID, &row.Origin, &row.LogPath, &row.LogOffset,
		&row.Code, &row.Reason, &exited, &lines,
	); err != nil {
		return RunExitRow{}, err
	}
	if argv.Valid && strings.TrimSpace(argv.String) != "" {
		if err := json.Unmarshal([]byte(argv.String), &row.Argv); err != nil {
			return RunExitRow{}, fmt.Errorf("store: reading run exit argv: %w", err)
		}
	}
	if len(row.Argv) == 0 {
		// No recorded vector and an empty vector are the same fact: this
		// run cannot be restarted faithfully. Do not make a reader
		// distinguish nil from [].
		row.Argv = nil
	}
	row.StartedAt = timeOrZero(start)
	row.ExitedAt = timeOrZero(exited)
	if strings.TrimSpace(lines) == "" {
		row.LastLines = []string{}
	} else if err := json.Unmarshal([]byte(lines), &row.LastLines); err != nil {
		return RunExitRow{}, fmt.Errorf("store: reading run exit log: %w", err)
	}
	if row.LastLines == nil {
		row.LastLines = []string{}
	}
	return row, nil
}

// RunExitByID returns the most recent recorded exit for one run id, if present.
func (s *Store) RunExitByID(runID string) (RunExitRow, bool, error) {
	if s == nil || s.db == nil {
		return RunExitRow{}, false, fmt.Errorf("store: run exit store is not open")
	}
	if strings.TrimSpace(runID) == "" {
		return RunExitRow{}, false, nil
	}
	row, err := scanRunExit(s.db.QueryRow(`
		SELECT run_id, pid, group_name, service_name, cmd, argv, cwd, port_hint,
		       started_at, config_path, start_id, origin, log_path, log_offset,
		       code, reason, exited_at, last_lines
		  FROM run_exits
		 WHERE run_id = ?
		 ORDER BY exited_at DESC, id DESC LIMIT 1`, runID))
	if err == sql.ErrNoRows {
		return RunExitRow{}, false, nil
	}
	if err != nil {
		return RunExitRow{}, false, fmt.Errorf("store: reading run exit %q: %w", runID, err)
	}
	return row, true, nil
}

func (s *Store) RunExitsContext(ctx context.Context, limit int) ([]RunExitRow, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("store: run exit store is not open")
	}
	if limit <= 0 {
		limit = RunExitLimit
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT run_id, pid, group_name, service_name, cmd, argv, cwd, port_hint,
		       started_at, config_path, start_id, origin, log_path, log_offset,
		       code, reason, exited_at, last_lines
		  FROM run_exits
		 ORDER BY exited_at DESC, id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("store: reading run exits: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]RunExitRow, 0, limit)
	for rows.Next() {
		row, err := scanRunExit(rows)
		if err != nil {
			return nil, fmt.Errorf("store: reading run exit: %w", err)
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: reading run exits: %w", err)
	}
	return out, nil
}

// CorrectLatestRunExit changes the latest recent exit for pid. A stop request
// can race with the child reaper, so the registry may first record a crash and
// then correct it to stopped.
func (s *Store) CorrectLatestRunExit(pid int, since time.Time, reason string) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("store: run exit store is not open")
	}
	s.wmu.Lock()
	defer s.wmu.Unlock()
	var id int64
	err := s.db.QueryRow(`
		SELECT id FROM run_exits
		 WHERE pid = ? AND exited_at >= ?
		 ORDER BY exited_at DESC, id DESC LIMIT 1`, pid, timeToString(since)).Scan(&id)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil
		}
		return fmt.Errorf("store: finding run exit to correct: %w", err)
	}
	if _, err := s.db.Exec(`UPDATE run_exits SET reason = ? WHERE id = ?`, reason, id); err != nil {
		return fmt.Errorf("store: correcting run exit: %w", err)
	}
	return nil
}

// CorrectRunExit changes only the exact event the registry observed. The
// legacy PID-only helper above remains for compatibility, but production reap
// correction must not select a different generation after PID reuse.
func (s *Store) CorrectRunExit(row RunExitRow) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("store: run exit store is not open")
	}
	s.wmu.Lock()
	defer s.wmu.Unlock()
	_, err := s.db.Exec(`UPDATE run_exits SET reason = ?
		WHERE run_id = ? AND pid = ? AND started_at = ? AND exited_at = ?`,
		row.Reason, row.ID, row.PID, timeToString(row.StartedAt), timeToString(row.ExitedAt))
	if err != nil {
		return fmt.Errorf("store: correcting run exit generation: %w", err)
	}
	return nil
}

// RenameRunExitGroups follows a project rename in the durable history.
func (s *Store) RenameRunExitGroups(renames map[string]string) error {
	if len(renames) == 0 {
		return nil
	}
	if s == nil || s.db == nil {
		return fmt.Errorf("store: run exit store is not open")
	}
	keys := make([]string, 0, len(renames))
	for from, to := range renames {
		if strings.TrimSpace(from) != "" && strings.TrimSpace(to) != "" {
			keys = append(keys, from)
		}
	}
	if len(keys) == 0 {
		return nil
	}
	sort.Strings(keys)
	var query strings.Builder
	query.WriteString("UPDATE run_exits SET group_name = CASE group_name")
	args := make([]any, 0, len(keys)*3)
	for _, from := range keys {
		query.WriteString(" WHEN ? THEN ?")
		args = append(args, from, renames[from])
	}
	query.WriteString(" ELSE group_name END WHERE group_name IN (")
	for i, from := range keys {
		if i > 0 {
			query.WriteByte(',')
		}
		query.WriteByte('?')
		args = append(args, from)
	}
	query.WriteByte(')')
	s.wmu.Lock()
	defer s.wmu.Unlock()
	if _, err := s.db.Exec(query.String(), args...); err != nil {
		return fmt.Errorf("store: renaming run exits: %w", err)
	}
	return nil
}
