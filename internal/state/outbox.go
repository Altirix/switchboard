package state

import (
	"context"
	"fmt"
)

// Command is one request to the relay in the outbox. A change writes it in the same transaction as the change, so a
// restart loses no command. The relay reads the commands in order and acknowledges each by its ID when it is done.
type Command struct {
	ID      int64  `json:"id"`
	Type    string `json:"type"`
	Project string `json:"project"`
	Branch  string `json:"branch,omitempty"`
}

// Enqueue adds a command to the outbox and gives its ID.
func (tx *Tx) Enqueue(c Command) (int64, error) {
	res, err := tx.exec("INSERT INTO outbox (type, project, branch) VALUES (?, ?, ?)", c.Type, c.Project, c.Branch)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// Ack removes a command from the outbox. An ID that is not there, such as one acknowledged before, is not an error.
// It reports whether the command was there.
func (tx *Tx) Ack(id int64) (bool, error) {
	res, err := tx.exec("DELETE FROM outbox WHERE id = ?", id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// DropCommands removes every command of a project, such as one that is removed.
func (tx *Tx) DropCommands(project string) error {
	_, err := tx.exec("DELETE FROM outbox WHERE project = ?", project)
	return err
}

// Outbox gives the commands with an ID over after, oldest first.
func (tx *Tx) Outbox(after int64) ([]Command, error) {
	rows, err := tx.query("SELECT id, type, project, branch FROM outbox WHERE id > ? ORDER BY id LIMIT 1000", after)
	if err != nil {
		return nil, fmt.Errorf("state outbox: %w", err)
	}
	defer rows.Close()
	out := []Command{}
	for rows.Next() {
		var c Command
		if err := rows.Scan(&c.ID, &c.Type, &c.Project, &c.Branch); err != nil {
			return nil, fmt.Errorf("state outbox: %w", err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// WaitOutbox gives the commands with an ID over after. When there is none, it waits for one until ctx ends, and then
// gives none.
func (s *Store) WaitOutbox(ctx context.Context, after int64) ([]Command, error) {
	for ctx.Err() == nil {
		changed := s.Changed()
		var out []Command
		err := s.View(ctx, func(tx *Tx) error {
			var err error
			out, err = tx.Outbox(after)
			return err
		})
		if len(out) > 0 || err != nil && ctx.Err() == nil {
			return out, err
		}
		select {
		case <-ctx.Done():
		case <-changed:
		}
	}
	// A long poll that ends with no command is not an error.
	return []Command{}, nil
}
