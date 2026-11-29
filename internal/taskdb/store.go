// Package taskdb persists task state and arbitrates the single execution slot.
package taskdb

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"

	"github.com/hszjj221/troupe/internal/taskflow"
	_ "modernc.org/sqlite"
)

var (
	ErrNoTask        = errors.New("no runnable task")
	ErrNotFound      = errors.New("task not found")
	ErrSlotOwned     = errors.New("execution slot is owned by another step")
	ErrPendingReply  = errors.New("user input must be applied first")
	ErrStopping      = errors.New("task has a pending pause or cancel")
	ErrStaleDecision = errors.New("action does not match the recorded decision")
)

type Store struct{ db *sql.DB }

type projection struct {
	Task      taskflow.Task
	Candidate *taskflow.Candidate
	Pending   *taskflow.Decision
}

type queryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func Open(path string) (*Store, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	var uri = url.URL{Scheme: "file", Path: path}
	uri.RawQuery = "_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_txlock=immediate"
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	for _, query := range []string{"PRAGMA journal_mode=WAL", "PRAGMA synchronous=FULL", schema} {
		if _, err := db.Exec(query); err != nil {
			db.Close()
			return nil, err
		}
	}
	return &Store{db: db}, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) write(ctx context.Context, f func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := f(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) Create(ctx context.Context, t taskflow.Task) error {
	if t.ID == "" || t.CriteriaVersion < 1 {
		return errors.New("task ID and initial criteria version are required")
	}
	t.State = taskflow.Queued
	b, err := json.Marshal(projection{Task: t})
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, "INSERT INTO tasks(id,state,projection) VALUES(?,?,?)", t.ID, t.State, b)
	return err
}

func (s *Store) View(ctx context.Context, id string) (taskflow.View, error) {
	var v taskflow.View
	err := s.write(ctx, func(tx *sql.Tx) error {
		var err error
		v, err = view(ctx, tx, id)
		return err
	})
	return v, err
}

func (s *Store) Next(ctx context.Context) (taskflow.View, error) {
	var v taskflow.View
	err := s.write(ctx, func(tx *sql.Tx) error {
		var id string
		err := tx.QueryRowContext(ctx, `SELECT id FROM tasks WHERE state='queued' AND NOT EXISTS(SELECT 1 FROM execution_slot) ORDER BY rowid LIMIT 1`).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNoTask
		}
		if err != nil {
			return err
		}
		v, err = view(ctx, tx, id)
		return err
	})
	return v, err
}

func load(ctx context.Context, q queryer, id string) (projection, error) {
	var p projection
	var b []byte
	err := q.QueryRowContext(ctx, "SELECT projection FROM tasks WHERE id=?", id).Scan(&b)
	if errors.Is(err, sql.ErrNoRows) {
		return p, ErrNotFound
	}
	if err != nil {
		return p, err
	}
	return p, json.Unmarshal(b, &p)
}

func save(ctx context.Context, tx *sql.Tx, p projection) error {
	b, err := json.Marshal(p)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "UPDATE tasks SET state=?, projection=? WHERE id=?", p.Task.State, b, p.Task.ID)
	return err
}

func view(ctx context.Context, q queryer, id string) (taskflow.View, error) {
	p, err := load(ctx, q, id)
	if err != nil {
		return taskflow.View{}, err
	}
	v := taskflow.View{Task: p.Task, Candidate: p.Candidate, PendingDecision: p.Pending}
	if v.Steps, err = records[taskflow.Step](ctx, q, "steps", id); err != nil {
		return v, err
	}
	if v.Evidence, err = records[taskflow.Evidence](ctx, q, "evidence", id); err != nil {
		return v, err
	}
	v.Deliveries, err = records[taskflow.Delivery](ctx, q, "deliveries", id)
	return v, err
}

func records[T any](ctx context.Context, q queryer, table, id string) ([]T, error) {
	rows, err := q.QueryContext(ctx, fmt.Sprintf("SELECT record FROM %s WHERE task_id=? ORDER BY rowid", table), id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var all []T
	for rows.Next() {
		var b []byte
		if err := rows.Scan(&b); err != nil {
			return nil, err
		}
		var record T
		if err := json.Unmarshal(b, &record); err != nil {
			return nil, err
		}
		all = append(all, record)
	}
	return all, rows.Err()
}
