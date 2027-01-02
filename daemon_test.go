package main

import (
	"bufio"

	"context"
	"encoding/json"
	"errors"
	tea "github.com/charmbracelet/bubbletea"
	"net"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// fakeBridge stands in for the Hue bridge behind the daemon's read seams.
type fakeBridge struct {
	mu    sync.Mutex
	st    RoomState
	rooms []string
	reads int
	lists int
}

func (f *fakeBridge) read(_ *Bridge, _ context.Context, _ string, _ bool) (RoomState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	return f.st, nil
}

func (f *fakeBridge) roomList(_ *Bridge, _ context.Context) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lists++
	return f.rooms, nil
}

func (f *fakeBridge) listed() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lists
}

func (f *fakeBridge) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads
}

// startDaemonForTest runs a daemon on a socket in a temporary directory,
// with a machine that believes it has a bridge, ticking fast.
func startDaemonForTest(t *testing.T, fake *fakeBridge) (*daemon, string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "d.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	d := newDaemon()
	d.tickEvery = 20 * time.Millisecond
	d.idleAfter = 50 * time.Millisecond
	d.readFn, d.roomsFn = fake.read, fake.roomList
	d.snd.set = func(*Bridge, context.Context, string, SetOpts) error { return nil }
	go d.snd.run()
	d.sm = newMachine(d, filepath.Join(dir, "presets.json"), "", true)
	d.sm.unpaired, d.sm.bridge = false, &Bridge{}
	go d.accept(ln)
	go d.run()
	return d, path
}

// picker is a test client: it connects, reads states and sends commands.
type testPicker struct {
	t  *testing.T
	c  net.Conn
	sc *bufio.Scanner
}

func connect(t *testing.T, path string) *testPicker {
	t.Helper()
	c, err := net.DialTimeout("unix", path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	sc := bufio.NewScanner(c)
	sc.Buffer(make([]byte, 256*1024), 256*1024)
	return &testPicker{t: t, c: c, sc: sc}
}

func (p *testPicker) send(c Command) {
	p.t.Helper()
	if _, err := p.c.Write(encode(c)); err != nil {
		p.t.Fatal(err)
	}
}

// next reads the next line as a state, or fails on an error line.
func (p *testPicker) next() State {
	p.t.Helper()
	p.c.SetReadDeadline(time.Now().Add(3 * time.Second))
	if !p.sc.Scan() {
		p.t.Fatalf("no line: %v", p.sc.Err())
	}
	var st State
	if err := json.Unmarshal(p.sc.Bytes(), &st); err != nil || st.Presets == nil {
		p.t.Fatalf("not a state: %s", p.sc.Bytes())
	}
	return st
}

// until reads states until one satisfies ok.
func (p *testPicker) until(ok func(State) bool) State {
	p.t.Helper()
	for {
		if st := p.next(); ok(st) {
			return st
		}
	}
}

func TestDaemonOverTheSocket(t *testing.T) {
	fake := &fakeBridge{st: RoomState{On: true, Brightness: 40}, rooms: []string{"Basement", "Kitchen"}}
	_, path := startDaemonForTest(t, fake)
	a := connect(t, path)
	// A picker is answered with the state as soon as it connects, then
	// with the reading the daemon started for it.
	if st := a.next(); st.Room != "Basement" || st.Bridge != bridgeOK {
		t.Fatalf("first state: %+v", st)
	}
	a.until(func(st State) bool { return st.Brightness == 40 && len(st.Rooms) == 2 })
	// A command changes the state for everyone.
	b := connect(t, path)
	b.next()
	a.send(Command{Cmd: cmdBrightness, Brightness: 45})
	a.until(func(st State) bool { return st.Brightness == 45 })
	b.until(func(st State) bool { return st.Brightness == 45 })
	// A command with an id is answered, to its sender only, with a state
	// carrying the id; the others see the change without it.
	a.send(Command{Cmd: cmdBrightness, Brightness: 50, ID: 7})
	if st := a.until(func(st State) bool { return st.Reply == 7 }); st.Brightness != 50 {
		t.Fatalf("the answer should carry the command's effect: %+v", st)
	}
	if st := b.until(func(st State) bool { return st.Brightness == 50 }); st.Reply != 0 {
		t.Fatalf("another picker should not see the reply id: %+v", st)
	}
	// A command that changes nothing is still answered.
	a.send(Command{Cmd: cmdPower, On: true, ID: 8})
	a.until(func(st State) bool { return st.Reply == 8 })
	// A line that is not a command is answered with an error, not a state.
	a.c.Write([]byte("{\"slot\":1}\n"))
	a.c.SetReadDeadline(time.Now().Add(3 * time.Second))
	if !a.sc.Scan() || !json.Valid(a.sc.Bytes()) || !errors.Is(errLine(a.sc.Bytes()), errBad) {
		t.Fatalf("bad line should be answered with an error: %s", a.sc.Bytes())
	}
	a.send(Command{Cmd: "nope"})
	a.c.SetReadDeadline(time.Now().Add(3 * time.Second))
	if !a.sc.Scan() || !errors.Is(errLine(a.sc.Bytes()), errBad) {
		t.Fatalf("unknown command should be answered with an error: %s", a.sc.Bytes())
	}
}

var errBad = errors.New("error line")

func errLine(b []byte) error {
	var e struct{ Error string }
	if json.Unmarshal(b, &e) == nil && e.Error != "" {
		return errBad
	}
	return nil
}

func TestTheRoomIsPolledOnlyWhileAPickerIsConnected(t *testing.T) {
	fake := &fakeBridge{st: RoomState{On: true, Brightness: 40}, rooms: []string{"Basement"}}
	_, path := startDaemonForTest(t, fake)
	time.Sleep(150 * time.Millisecond)
	if n := fake.count(); n != 0 {
		t.Fatalf("nothing should be read before a picker connects: %d", n)
	}
	a := connect(t, path)
	a.next()
	time.Sleep(300 * time.Millisecond) // ~15 ticks: the start read plus ~3 polls
	if n := fake.count(); n < 3 {
		t.Fatalf("the room should be polled while a picker is connected: %d reads", n)
	}
	a.c.Close()
	time.Sleep(150 * time.Millisecond) // past the idle grace
	n := fake.count()
	time.Sleep(200 * time.Millisecond)
	if fake.count() != n {
		t.Fatalf("polling should stop with the last picker: %d then %d", n, fake.count())
	}
	// The next picker gets a fresh reading on arrival.
	b := connect(t, path)
	b.next()
	time.Sleep(60 * time.Millisecond)
	if fake.count() != n+1 {
		t.Fatalf("a new picker should start a reading: %d then %d", n, fake.count())
	}
}

func TestPickersComingAndGoingWithinTheGraceAreOneVisit(t *testing.T) {
	fake := &fakeBridge{st: RoomState{On: true, Brightness: 40}, rooms: []string{"Basement"}}
	_, path := startDaemonForTest(t, fake)
	a := connect(t, path)
	a.until(func(st State) bool { return st.Brightness == 40 })
	a.c.Close()
	// A knob's clicks: each a picker that connects, acts and leaves.
	for range 5 {
		b := connect(t, path)
		if st := b.next(); !st.Read {
			t.Fatal("a picker arriving within the grace should find the room read")
		}
		b.c.Close()
		time.Sleep(5 * time.Millisecond)
	}
	if n := fake.listed(); n != 1 {
		t.Fatalf("the room list should have been fetched once for the visit, not %d times", n)
	}
	time.Sleep(150 * time.Millisecond) // the grace passes with nobody connected
	c := connect(t, path)
	c.next()
	time.Sleep(60 * time.Millisecond)
	if n := fake.listed(); n != 2 {
		t.Fatalf("a picker after the grace is a new visit: %d room lists", n)
	}
}

func TestADepartingDragIsEnded(t *testing.T) {
	fake := &fakeBridge{st: RoomState{On: true, Brightness: 40}, rooms: []string{"Basement"}}
	d, path := startDaemonForTest(t, fake)
	a := connect(t, path)
	a.until(func(st State) bool { return st.Brightness == 40 })
	a.send(Command{Cmd: cmdBegin})
	a.send(Command{Cmd: cmdBrightness, Brightness: 10})
	a.until(func(st State) bool { return st.Brightness == 10 && !st.CanUndo })
	a.c.Close() // the picker quits mid-drag
	b := connect(t, path)
	b.until(func(st State) bool { return st.CanUndo })
	// Another picker's edits settle into steps of their own again.
	b.send(Command{Cmd: cmdBrightness, Brightness: 20})
	time.Sleep(settleAfterSlide + 100*time.Millisecond)
	done := make(chan int, 1)
	d.events <- probe{func() { done <- len(d.sm.undoStack) }}
	if n := <-done; n != 2 {
		t.Fatalf("later edits should close their own steps: %d", n)
	}
}

func TestTwoPickersDraggingShareOneBracket(t *testing.T) {
	fake := &fakeBridge{st: RoomState{On: true, Brightness: 40}, rooms: []string{"Basement"}}
	d, path := startDaemonForTest(t, fake)
	held := func() bool {
		done := make(chan bool, 1)
		d.events <- probe{func() { done <- d.sm.held }}
		return <-done
	}
	a := connect(t, path)
	b := connect(t, path)
	a.until(func(st State) bool { return st.Brightness == 40 })
	a.send(Command{Cmd: cmdBegin, ID: 1})
	a.until(func(st State) bool { return st.Reply == 1 })
	b.send(Command{Cmd: cmdBegin, ID: 2})
	b.until(func(st State) bool { return st.Reply == 2 })
	// a's drag ends; b is still dragging, so the bracket stays open.
	a.send(Command{Cmd: cmdEnd, ID: 3})
	a.until(func(st State) bool { return st.Reply == 3 })
	if !held() {
		t.Fatal("ending one picker's drag should not end another's")
	}
	// An end from a picker that never began changes nothing.
	a.send(Command{Cmd: cmdEnd, ID: 4})
	a.until(func(st State) bool { return st.Reply == 4 })
	if !held() {
		t.Fatal("a stray end should not end the bracket")
	}
	b.c.Close() // b goes mid-drag: the last one in, so the bracket ends
	time.Sleep(50 * time.Millisecond)
	if held() {
		t.Fatal("the last dragging picker leaving should end the bracket")
	}
}

func TestListenRefusesALiveSocket(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", dir)
	t.Setenv("LISTEN_PID", "")
	ln, err := listen()
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	if _, err := listen(); err == nil {
		t.Fatal("a second daemon should not take a live socket")
	}
	// A path nobody answers is stale and is taken over.
	ln.Close()
	ln2, err := listen()
	if err != nil {
		t.Fatalf("a stale socket should be replaced: %v", err)
	}
	ln2.Close()
}

func TestCommandsSentBeforeTheConnectionIsUpAreDelivered(t *testing.T) {
	// The picker sends -room, or reconnect after pairing, before the dial
	// has finished; the command waits and goes out first thing.
	path := filepath.Join(t.TempDir(), "d.sock")
	msgs := make(chan tea.Msg, 16)
	k := dial(path, func(m tea.Msg) { msgs <- m })
	k.send(Command{Cmd: cmdRoom, Room: "Kitchen"})
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	ln.(*net.UnixListener).SetDeadline(time.Now().Add(5 * time.Second))
	c, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetReadDeadline(time.Now().Add(3 * time.Second))
	var got Command
	if err := decodeCommand(mustLine(t, c), &got); err != nil || got.Cmd != cmdRoom || got.Room != "Kitchen" {
		t.Fatalf("queued command: %v %+v", err, got)
	}
	k.send(Command{Cmd: cmdUndo})
	if err := decodeCommand(mustLine(t, c), &got); err != nil || got.Cmd != cmdUndo {
		t.Fatalf("live command: %v %+v", err, got)
	}
}

func mustLine(t *testing.T, c net.Conn) []byte {
	t.Helper()
	sc := bufio.NewScanner(c)
	if !sc.Scan() {
		t.Fatalf("no line: %v", sc.Err())
	}
	return append([]byte(nil), sc.Bytes()...)
}

// badConn is a connection whose writes fail.
type badConn struct{ net.Conn }

func (badConn) Write([]byte) (int, error)        { return 0, errors.New("broken pipe") }
func (badConn) Close() error                     { return nil }
func (badConn) SetWriteDeadline(time.Time) error { return nil }

func TestAFailedWriteKeepsTheCommand(t *testing.T) {
	// The daemon went away between the reader noticing and a send: the
	// command is kept for the next connection, not lost.
	k := &conn{c: badConn{}}
	k.send(Command{Cmd: cmdUndo})
	if k.c != nil || len(k.pending) != 1 || k.pending[0].Cmd != cmdUndo {
		t.Fatalf("after a failed write: c=%v pending=%+v", k.c, k.pending)
	}
}

func TestTheDaemonClosingTheSocketIsReportedAsADisconnect(t *testing.T) {
	path := filepath.Join(t.TempDir(), "d.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	msgs := make(chan tea.Msg, 16)
	dial(path, func(m tea.Msg) { msgs <- m })
	ln.(*net.UnixListener).SetDeadline(time.Now().Add(5 * time.Second))
	c, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	next := func() linkMsg {
		select {
		case m := <-msgs:
			lm, ok := m.(linkMsg)
			if !ok {
				t.Fatalf("not a link message: %T", m)
			}
			return lm
		case <-time.After(5 * time.Second):
			t.Fatal("no link message")
		}
		return linkMsg{}
	}
	if lm := next(); lm.err != nil {
		t.Fatalf("connecting should report no error: %v", lm.err)
	}
	c.Close() // the daemon goes away without a word
	if lm := next(); lm.err == nil {
		t.Fatal("a closed socket should be reported as a disconnect")
	}
}
