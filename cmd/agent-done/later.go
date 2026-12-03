package main

import "database/sql"

func jumpableView(view View, backend string, focused *int64) bool {
	return view.Active && view.Backend == backend && view.WindowID != nil &&
		(focused == nil || *view.WindowID != *focused) &&
		sameProcess(view.PID, view.StartTicks) && sameProcess(view.OwnerPID, view.OwnerStart)
}

func matchesWindow(view View, window Window) bool {
	return view.WindowID != nil && *view.WindowID == window.ID &&
		(view.WindowPID == 0 || (view.WindowPID == window.PID && view.WindowStart == window.Start))
}

func hasJumpTarget(sessions []Session, desktop Observation, windows map[int64]Window) bool {
	for _, session := range sessions {
		if !session.Pending {
			continue
		}
		for _, view := range session.Views {
			if !jumpableView(view, desktop.Backend, desktop.Focused) {
				continue
			}
			if window, exists := windows[*view.WindowID]; exists && matchesWindow(view, window) {
				return true
			}
		}
	}
	return false
}

func indexDesktopWindows(desktop Observation) map[int64]Window {
	windows := make(map[int64]Window, len(desktop.Windows))
	for _, window := range desktop.Windows {
		windows[window.ID] = window
	}
	return windows
}

func (s *State) markLater(desktop Observation) (bool, error) {
	if desktop.Focused == nil {
		return false, nil
	}
	windows := indexDesktopWindows(desktop)
	focused, exists := windows[*desktop.Focused]
	if !exists {
		return false, nil
	}
	var marked bool
	err := withTransaction(s.db, func(tx *sql.Tx) error {
		sessions, err := readSessions(tx, desktop.Backend, windows)
		if err != nil {
			return err
		}
		var target *Session
		for i := range sessions {
			session := &sessions[i]
			for _, view := range session.Views {
				if jumpableView(view, desktop.Backend, nil) && matchesWindow(view, focused) {
					if target != nil {
						return nil
					}
					target = session
					break
				}
			}
		}
		if target == nil || target.Later != nil || !hasJumpTarget(sessions, desktop, windows) {
			return nil
		}
		if err := ack(tx, target.ID); err != nil {
			return err
		}
		if err := execSQL(tx, "INSERT INTO later_queue(session) VALUES (?)", target.ID); err != nil {
			return err
		}
		marked = true
		return nil
	})
	return marked, err
}

func observeLaterFocus(tx *sql.Tx, desktop Observation, previous *int64, initial bool) error {
	const visible = "SELECT session FROM views WHERE active=1 AND backend=? AND window_id=?"
	if err := execSQL(tx, "DELETE FROM later_queue WHERE left_focus=1 AND session IN ("+visible+")",
		desktop.Backend, desktop.Focused); err != nil {
		return err
	}
	// Repeated observations of a different window may precede the first
	// observation of the marked window. Arm on departure from a visible view.
	// The initial observation also reconciles marks recovered from SQLite.
	return execSQL(tx, `UPDATE later_queue SET left_focus=1 WHERE left_focus=0
		AND session IN (SELECT session FROM views
			WHERE active=1 AND backend=? AND window_id IS NOT NULL AND (? OR window_id=?))
		AND session NOT IN (`+visible+`)`, desktop.Backend, initial, previous, desktop.Backend, desktop.Focused)
}

func promoteLater(tx *sql.Tx, desktop Observation, windows map[int64]Window) error {
	var deferred bool
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM later_queue WHERE promoted=0)").Scan(&deferred); err != nil || !deferred {
		return err
	}
	sessions, err := readSessions(tx, desktop.Backend, windows)
	if err != nil {
		return err
	}
	if hasJumpTarget(sessions, desktop, windows) {
		return nil
	}
	return execSQL(tx, "UPDATE later_queue SET promoted=1 WHERE promoted=0")
}
