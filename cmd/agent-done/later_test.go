package main

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLaterSurvivesFocusUntilLeaveAndReturn(t *testing.T) {
	fixture := newLaterFixture(t)
	fixture.focus(2)
	fixture.mark(false)
	fixture.complete("first")
	fixture.mark(true)
	sequence := fixture.session("second").Later.Sequence
	fixture.mark(false)
	applyEvent(t, fixture.state, Request{Op: "ack", Session: "first"})

	// A direct snapshot can arrive ahead of the subscription. It shouldn't
	// mark the session as having left focus.
	if err := fixture.state.observe(Observation{
		Backend: "niri", Windows: fixture.desktop.Windows, Focused: &fixture.desktop.Windows[0].ID, snapshotOnly: true,
	}); err != nil {
		t.Fatal(err)
	}
	fixture.focus(2)
	if row := fixture.session("second"); row.Later == nil || !row.Later.Promoted || row.Later.Sequence != sequence {
		t.Fatalf("promotion or retained focus changed the mark: %+v", row)
	}
	fixture.focus(1)
	fixture.focus(2)
	if row := fixture.session("second"); row.Later != nil || row.Pending {
		t.Fatalf("refocusing did not consume Later: %+v", row)
	}
}

func TestLaterBatchAndNormalEvents(t *testing.T) {
	fixture := newLaterFixture(t)
	fixture.focus(2)
	fixture.complete("first")
	fixture.mark(true)
	fixture.focus(3)
	fixture.mark(true)
	fixture.complete("second")
	firstMark := fixture.session("second")
	secondMark := fixture.session("third")
	if firstMark.Later == nil || secondMark.Later == nil || firstMark.Pending || secondMark.Pending ||
		firstMark.Later.Promoted || secondMark.Later.Promoted || firstMark.Later.Sequence >= secondMark.Later.Sequence {
		t.Fatalf("ordinary completion changed the deferred queue: %+v, %+v", firstMark, secondMark)
	}

	fixture.focus(1)
	for _, deferred := range []Session{firstMark, secondMark} {
		row := fixture.session(deferred.ID)
		if row.Later == nil || !row.Later.Promoted || !row.Pending || row.Later.Sequence != deferred.Later.Sequence {
			t.Fatalf("expected whole batch to be promoted in place: %+v", row)
		}
	}
	applyEvent(t, fixture.state, Request{Op: "request_open", Session: "second", Connection: "second",
		Turn: "new-turn", Key: "question", Kind: "question"})
	if row := fixture.session("second"); row.Later != nil || !row.Pending || row.Reason != "question" {
		t.Fatalf("new question did not restore its ordinary reminder: %+v", row)
	}
	applyEvent(t, fixture.state, Request{Op: "unbind", Connection: "third"})
	var marks int
	if err := fixture.state.db.QueryRow("SELECT COUNT(*) FROM later_queue").Scan(&marks); err != nil || marks != 0 {
		t.Fatalf("unbound session left stored Later marks: %d, %v", marks, err)
	}
}

func TestLaterSurvivesDelayedFocusObservation(t *testing.T) {
	fixture := newLaterFixture(t)
	fixture.focus(1)
	fixture.complete("third")
	fixture.desktop.Focused = &fixture.desktop.Windows[1].ID
	fixture.mark(true)

	// The mark used the current desktop snapshot, while the event stream
	// still had window 1 focused until its next focus event.
	fixture.focus(1)
	fixture.focus(2)
	if row := fixture.session("second"); row.Later == nil {
		t.Fatalf("an old focus observation cleared a new mark: %+v", row)
	}
	fixture.focus(1)
	fixture.focus(2)
	if row := fixture.session("second"); row.Later != nil {
		t.Fatalf("returning after a confirmed departure left the mark: %+v", row)
	}
}

func TestLaterIgnoresUnjumpableDoneAndAllowsEarlyReview(t *testing.T) {
	fixture := newLaterFixture(t)
	pid := os.Getpid()
	applyEvent(t, fixture.state, Request{Op: "bind", Session: "headless", Connection: "headless",
		Identity: &Identity{PID: pid, StartTicks: startTicks(pid)}})
	fixture.focus(2)
	fixture.complete("headless")
	fixture.mark(false)
	fixture.complete("first")
	fixture.focus(4)
	fixture.mark(false)
	fixture.focus(2)
	fixture.mark(true)
	fixture.focus(3)
	fixture.focus(2)
	if row := fixture.session("second"); row.Later != nil || row.Pending {
		t.Fatalf("early review did not consume Later: %+v", row)
	}
	if row := fixture.session("first"); !row.Pending {
		t.Fatalf("early review consumed the unrelated Done item: %+v", row)
	}
}

func TestJumpConsumesPromotedLaterInMarkOrder(t *testing.T) {
	fixture := newLaterFixture(t)
	fixture.focus(3)
	fixture.complete("first")
	fixture.mark(true)
	fixture.focus(2)
	fixture.mark(true)
	fixture.focus(1)

	window := fixture.desktop.Windows[3]
	applyEvent(t, fixture.state, Request{Op: "bind", Session: "newest", Connection: "newest", Identity: &Identity{
		PID: window.PID, StartTicks: window.Start, WindowID: &window.ID, WindowPID: window.PID, WindowStart: window.Start,
	}})
	fixture.complete("newest")
	fixture.service.desktop.focus = func(_ context.Context, window Window) error {
		fixture.desktop.Focused = &window.ID
		return fixture.service.observe(fixture.desktop)
	}

	runtime, err := os.MkdirTemp("", "ad-later-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(runtime) })
	t.Setenv("AGENT_DONE_RUNTIME_DIR", runtime)
	listener, err := net.Listen("unix", controlSocket())
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			fixture.service.client(context.Background(), conn)
		}
	}()
	t.Cleanup(func() {
		listener.Close()
		<-done
	})

	for _, want := range []int64{3, 2, 4} {
		if err := jump(); err != nil {
			t.Fatal(err)
		}
		status, err := localRequest(Request{Op: "status"}, time.Second)
		if err != nil || status.Snapshot == nil || status.Snapshot.FocusedWindow == nil || *status.Snapshot.FocusedWindow != want {
			t.Fatalf("jump did not reach window %d: %+v, %v", want, status.Snapshot, err)
		}
	}
}

type laterFixture struct {
	t       *testing.T
	state   *State
	service *Service
	desktop Observation
}

func newLaterFixture(t *testing.T) *laterFixture {
	t.Helper()
	state, err := openState(filepath.Join(t.TempDir(), "state.sqlite3"), "niri")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { state.db.Close() })
	pid := os.Getpid()
	start := startTicks(pid)
	fixture := &laterFixture{t: t, state: state, desktop: Observation{Backend: "niri"}}
	for id := int64(1); id <= 4; id++ {
		fixture.desktop.Windows = append(fixture.desktop.Windows, Window{ID: id, PID: pid, Start: start})
	}
	fixture.service = &Service{state: state, desktop: desktopBackend{
		name: "niri",
		snapshot: func(context.Context) (Observation, error) {
			return fixture.desktop, nil
		},
	}}
	for index, name := range []string{"first", "second", "third"} {
		window := fixture.desktop.Windows[index]
		applyEvent(t, state, Request{Op: "bind", Session: name, Connection: name, Identity: &Identity{
			PID: pid, StartTicks: start, WindowID: &window.ID, WindowPID: pid, WindowStart: start,
		}})
	}
	return fixture
}

func (fixture *laterFixture) focus(id int64) {
	fixture.t.Helper()
	fixture.desktop.Focused = &id
	if err := fixture.service.observe(fixture.desktop); err != nil {
		fixture.t.Fatal(err)
	}
}

func (fixture *laterFixture) mark(want bool) {
	fixture.t.Helper()
	response, err := fixture.service.dispatch(context.Background(), Request{Op: "later"})
	if err != nil || response.Marked == nil || *response.Marked != want {
		fixture.t.Fatalf("later response %+v, want marked=%v, error=%v", response, want, err)
	}
}

func (fixture *laterFixture) complete(id string) {
	fixture.t.Helper()
	applyEvent(fixture.t, fixture.state, Request{Op: "running", Session: id, Turn: "turn"})
	applyEvent(fixture.t, fixture.state, Request{Op: "complete", Session: id, Turn: "turn", Status: "completed"})
}

func (fixture *laterFixture) session(id string) Session {
	fixture.t.Helper()
	status, err := fixture.state.snapshot()
	if err != nil {
		fixture.t.Fatal(err)
	}
	for _, session := range status.Sessions {
		if session.ID == id {
			return session
		}
	}
	fixture.t.Fatalf("session %s missing", id)
	return Session{}
}
