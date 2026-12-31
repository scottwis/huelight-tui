package main

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// startDaemonForTest runs a daemon on a socket in a temporary directory
// and returns the socket path. With a fake bridge, reads answer from it
// after a moment and sends succeed; without, the daemon runs unpaired.
func startDaemonForTest(t *testing.T, fake *fakeBridge) string {
	t.Helper()
	path, d := newDaemonForTest(t, fake)
	go d.run(false)
	return path
}

func newDaemonForTest(t *testing.T, fake *fakeBridge) (string, *daemon) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", "")
	dir := t.TempDir()
	path := filepath.Join(dir, "huelight.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	d := newDaemon()
	d.snd = newSender(func(*Bridge, context.Context, string, SetOpts) error { return nil }, func(msg any) { d.events <- msg })
	d.snd.spacing, d.snd.retryDelay = 0, 0
	d.staleAfter = 100 * time.Millisecond
	if fake != nil {
		d.readFn = fake.read
		d.roomsFn = func(*Bridge, context.Context) ([]string, error) { return []string{"Basement", "Kitchen"}, nil }
	}
	go d.snd.run()
	d.eng = newEngine(d, filepath.Join(dir, "presets.json"))
	if fake != nil {
		d.eng.bridge = &Bridge{}
		d.eng.placeholder = true
		d.eng.refresh()
	}
	go d.accept(ln)
	t.Cleanup(func() { ln.Close() })
	return path, d
}

// fakeBridge answers reads after a delay: with st, or per room from rooms,
// or with an error when fail is set.
type fakeBridge struct {
	mu    sync.Mutex
	st    RoomState
	rooms map[string]RoomState
	delay time.Duration
	fail  bool
	reads int
}

func (f *fakeBridge) read(_ *Bridge, _ context.Context, room string, _ bool) (RoomState, error) {
	time.Sleep(f.delay)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	if f.fail {
		return RoomState{}, errorString("bridge away")
	}
	if st, ok := f.rooms[room]; ok {
		return st, nil
	}
	return f.st, nil
}

func (f *fakeBridge) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads
}

func TestPollingIsNotResetByTraffic(t *testing.T) {
	// A picker asking for the state many times a second must not keep
	// the poll from ever firing.
	fake := &fakeBridge{st: RoomState{On: true, Brightness: 40}}
	path, d := newDaemonForTest(t, fake)
	d.pollEvery = 100 * time.Millisecond
	go d.run(false)
	c, err := net.DialTimeout("unix", path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.Write(encode(Command{Cmd: cmdOpen}))
	go func() {
		for i := 0; i < 60; i++ {
			c.Write(encode(Command{Cmd: cmdGet}))
			time.Sleep(10 * time.Millisecond)
		}
	}()
	time.Sleep(650 * time.Millisecond)
	if n := fake.count(); n < 4 {
		t.Fatalf("only %d reads in 650ms with a 100ms poll under traffic", n)
	}
}

func TestIdleExitIsNotExtendedByReadRetries(t *testing.T) {
	// The bridge is away and nobody is connected: the reread loop must
	// not keep the daemon from leaving.
	fake := &fakeBridge{fail: true, delay: 10 * time.Millisecond}
	path, d := newDaemonForTest(t, fake)
	d.idleExit = 300 * time.Millisecond
	done := make(chan struct{})
	go func() { d.run(true); close(done) }()
	if _, err := control(path, Command{Cmd: cmdPower, On: true}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("the daemon did not leave while its reads kept failing")
	}
}

func (f *fakeBridge) set(st RoomState) {
	f.mu.Lock()
	f.st = st
	f.mu.Unlock()
}

func TestKnobCommandsRefreshAStaleRoom(t *testing.T) {
	// Nobody has the room open, so nothing polls it; a toggle or a step
	// from a knob reads the room first rather than trusting an old reading.
	fake := &fakeBridge{st: RoomState{On: true, Brightness: 40}, delay: 50 * time.Millisecond}
	path := startDaemonForTest(t, fake)
	if st, _ := control(path, Command{Cmd: cmdGet}); st.Brightness != 40 {
		t.Fatalf("first reading: %+v", st.Brightness)
	}
	fake.set(RoomState{On: false, Brightness: 70}) // another controller turned the room off
	time.Sleep(150 * time.Millisecond)             // past the test daemon's staleAfter
	st, err := control(path, Command{Cmd: cmdToggle})
	if err != nil || !st.On {
		t.Fatalf("toggle on a stale reading: %v on=%v", err, st.On)
	}
	fake.set(RoomState{On: true, Brightness: 70})
	time.Sleep(150 * time.Millisecond)
	if st, _ := control(path, Command{Cmd: cmdBrightness, Delta: 5}); st.Brightness != 75 {
		t.Fatalf("step on a stale reading: %d", st.Brightness)
	}
	// A store saves the room as it is now, not as it was last seen. (A
	// reading inside the settle window after our own send is discarded,
	// so wait that out first.)
	fake.set(RoomState{On: true, Brightness: 20})
	time.Sleep(settleAfterSend + 200*time.Millisecond)
	if st, _ := control(path, Command{Cmd: cmdStore, Slot: 2}); st.Presets[2] == nil || *st.Presets[2].B != 20 {
		t.Fatalf("store on a stale reading: %+v", st.Presets[2])
	}
}

func TestQueuedCommandsSeeTheRoomChangedBeforeThem(t *testing.T) {
	// room Kitchen and brightness +5 arrive before the first reading: the
	// step must wait for Kitchen's reading, not run against Basement's.
	fake := &fakeBridge{rooms: map[string]RoomState{"Basement": {On: true, Brightness: 40}, "Kitchen": {On: true, Brightness: 80}}, delay: 200 * time.Millisecond}
	path := startDaemonForTest(t, fake)
	c, err := net.DialTimeout("unix", path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	c.Write(encode(Command{Cmd: cmdRoom, Room: "Kitchen"}))
	c.Write(encode(Command{Cmd: cmdBrightness, Delta: 5}))
	c.Write(encode(Command{Cmd: cmdGet, ID: 7}))
	c.SetDeadline(time.Now().Add(5 * time.Second))
	sc := bufio.NewScanner(c)
	for sc.Scan() {
		var st State
		if json.Unmarshal(sc.Bytes(), &st) == nil && st.Reply == 7 {
			if st.Room != "Kitchen" || st.Brightness != 85 {
				t.Fatalf("after room change and step: room=%s brightness=%d", st.Room, st.Brightness)
			}
			return
		}
	}
	t.Fatalf("no answer: %v", sc.Err())
}

func TestCommandsWaitForTheFirstReading(t *testing.T) {
	// A knob's step arrives before the room has been read: it must act on
	// the room as it is, not on the engine's starting default.
	path := startDaemonForTest(t, &fakeBridge{st: RoomState{On: true, Brightness: 40}, delay: 300 * time.Millisecond})
	st, err := control(path, Command{Cmd: cmdBrightness, Delta: 5})
	if err != nil || st.Brightness != 45 {
		t.Fatalf("brightness +5 before the first reading: %v %+v", err, st.Brightness)
	}
	if len(st.Rooms) != 2 {
		t.Fatalf("rooms not listed: %v", st.Rooms)
	}
	// The room list landing before the reading is a broadcast, not the
	// answer: a ctl waits for its own answer.
	path = startDaemonForTest(t, &fakeBridge{st: RoomState{On: true, Brightness: 40}, delay: 400 * time.Millisecond})
	st, err = control(path, Command{Cmd: cmdBrightness, Delta: 5})
	if err != nil || st.Brightness != 45 || st.Reply == 0 {
		t.Fatalf("ctl took a broadcast for its answer: %v %+v", err, st)
	}
}

func TestSilentConnectionsAreLetGo(t *testing.T) {
	path := startDaemonForTest(t, nil)
	for i := 0; i < 20; i++ {
		c, err := net.DialTimeout("unix", path, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		c.Close() // like listen()'s probe: connects, says nothing
	}
	before := runtime.NumGoroutine()
	for i := 0; i < 20; i++ {
		c, _ := net.DialTimeout("unix", path, time.Second)
		c.Close()
	}
	time.Sleep(200 * time.Millisecond)
	if after := runtime.NumGoroutine(); after > before+4 {
		t.Fatalf("silent connections leak goroutines: %d -> %d", before, after)
	}
}

func TestADepartingDragIsEnded(t *testing.T) {
	path := startDaemonForTest(t, nil)
	a, err := net.DialTimeout("unix", path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	a.Write(encode(Command{Cmd: cmdBegin}))
	a.Write(encode(Command{Cmd: cmdBrightness, Brightness: 10}))
	time.Sleep(200 * time.Millisecond)
	if st, _ := control(path, Command{Cmd: cmdGet}); st.Brightness != 10 || st.CanUndo {
		t.Fatalf("inside the drag: brightness=%d canUndo=%v", st.Brightness, st.CanUndo)
	}
	a.Close() // the picker quit mid-drag
	deadline := time.Now().Add(5 * time.Second)
	for {
		st, _ := control(path, Command{Cmd: cmdGet})
		if st.CanUndo {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the drag's undo step never closed after its picker left")
		}
		time.Sleep(50 * time.Millisecond)
	}
	// Edits from another picker close their steps again.
	st, _ := control(path, Command{Cmd: cmdBrightness, Brightness: 20})
	time.Sleep(settleAfterNudge + 200*time.Millisecond)
	st, _ = control(path, Command{Cmd: cmdUndo})
	if st.Brightness != 10 {
		t.Fatalf("undo after the departed drag: brightness=%d", st.Brightness)
	}
}

func TestListenRefusesALiveSocket(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", dir)
	t.Setenv("LISTEN_PID", "")
	ln, err := net.Listen("unix", socketPath())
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
	if _, _, err := listen(); err == nil {
		t.Fatal("a second daemon took over a live socket")
	}
	// A stale socket file, with nobody behind it, is replaced.
	ln.Close()
	ln2, _, err := listen()
	if err != nil {
		t.Fatalf("stale socket not replaced: %v", err)
	}
	ln2.Close()
}

func TestDaemonOverTheSocket(t *testing.T) {
	path := startDaemonForTest(t, nil)

	// ctl: one command, the state after it.
	st, err := control(path, Command{Cmd: cmdBrightness, Brightness: 40})
	if err != nil || st.Brightness != 40 || st.Bridge != bridgeUnpaired {
		t.Fatalf("control: %v %+v", err, st)
	}
	if _, err := control(path, Command{Cmd: "nope"}); err == nil {
		t.Fatal("an unknown command should come back as an error")
	}

	// A picker: opening answers with the state, and another picker's edit
	// is broadcast to it.
	got := make(chan tea.Msg, 64)
	k := dial(path, func(msg tea.Msg) { got <- msg })
	var first State
	for first.Presets == nil {
		select {
		case msg := <-got:
			if s, ok := msg.(stateMsg); ok {
				first = s.st
			}
		case <-time.After(5 * time.Second):
			t.Fatal("no state after open")
		}
	}
	if first.Brightness != 40 {
		t.Fatalf("opening picker got %+v", first)
	}
	if _, err := control(path, Command{Cmd: cmdBrightness, Brightness: 70}); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(5 * time.Second)
	for {
		select {
		case msg := <-got:
			if s, ok := msg.(stateMsg); ok && s.st.Brightness == 70 {
				goto sent
			}
		case <-deadline:
			t.Fatal("the other picker's edit was not broadcast")
		}
	}
sent:
	// The picker's own commands go through too.
	k.send(Command{Cmd: cmdPower, On: false})
	deadline = time.After(5 * time.Second)
	for {
		select {
		case msg := <-got:
			if s, ok := msg.(stateMsg); ok && !s.st.On {
				return
			}
		case <-deadline:
			t.Fatal("the picker's own command was not applied")
		}
	}
}
