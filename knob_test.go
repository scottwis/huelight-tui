package main

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
)

func TestKnobCommands(t *testing.T) {
	on := State{On: true, Brightness: 40}
	off := State{On: false, Brightness: 40}
	cases := []struct {
		dir  string
		step int
		st   State
		want Command
		send bool
	}{
		{"up", 5, on, Command{Cmd: cmdBrightness, Brightness: 45}, true},
		{"up", 5, State{On: true, Brightness: 98}, Command{Cmd: cmdBrightness, Brightness: 100}, true},
		{"up", 5, off, Command{Cmd: cmdBrightness, Brightness: 5}, true}, // from off: on, at one step
		{"down", 5, on, Command{Cmd: cmdBrightness, Brightness: 35}, true},
		{"down", 5, State{On: true, Brightness: 5}, Command{Cmd: cmdPower, On: false}, true},
		{"down", 5, State{On: true, Brightness: 6}, Command{Cmd: cmdBrightness, Brightness: 1}, true},
		{"down", 5, off, Command{}, false},
		{"toggle", 5, on, Command{Cmd: cmdPower, Toggle: true}, true},
		{"toggle", 5, off, Command{Cmd: cmdPower, Toggle: true}, true},
	}
	for _, c := range cases {
		got, send := knobCommand(c.dir, c.step, c.st)
		if got != c.want || send != c.send {
			t.Errorf("%s by %d from on=%v %d: got %+v %v, want %+v %v", c.dir, c.step, c.st.On, c.st.Brightness, got, send, c.want, c.send)
		}
	}
}

func TestKnobOverTheSocket(t *testing.T) {
	fake := &fakeBridge{st: RoomState{On: true, Brightness: 40}, rooms: []string{"Basement"}}
	_, path := startDaemonForTest(t, fake)
	run := func(args ...string) (string, error) {
		var out bytes.Buffer
		err := knob(args, path, &out)
		return strings.TrimSpace(out.String()), err
	}
	// The first click is the first picker: the daemon's state is from
	// before any reading, and the knob waits for the room to be read so it
	// steps from what the lights are at, not from the default.
	if got, err := run("up"); err != nil || got != "45" {
		t.Fatalf("up: %q %v", got, err)
	}
	p := connect(t, path)
	p.until(func(st State) bool { return st.Brightness == 45 })
	if got, err := run("-step", "10", "down"); err != nil || got != "35" {
		t.Fatalf("down by 10: %q %v", got, err)
	}
	if got, err := run("-step", "50", "down"); err != nil || got != "0" {
		t.Fatalf("down past the bottom should turn the room off: %q %v", got, err)
	}
	if got, err := run("down"); err != nil || got != "0" {
		t.Fatalf("down while off sends nothing and shows off: %q %v", got, err)
	}
	if got, err := run("toggle"); err != nil || got != "35" {
		t.Fatalf("toggle back on shows the brightness the room was left at: %q %v", got, err)
	}
	if got, err := run("toggle"); err != nil || got != "0" {
		t.Fatalf("toggle off: %q %v", got, err)
	}
	if got, err := run("up"); err != nil || got != "5" {
		t.Fatalf("up from off lands at one step: %q %v", got, err)
	}
	// The other picker saw every change, as the daemon's state.
	p.until(func(st State) bool { return st.On && st.Brightness == 5 })

	for _, bad := range [][]string{{}, {"sideways"}, {"up", "down"}, {"-step", "0", "up"}, {"-step", "x", "up"}} {
		if _, err := run(bad...); err == nil {
			t.Errorf("%v should be refused", bad)
		}
	}
}

func TestOverlappingClicksEachCount(t *testing.T) {
	fake := &fakeBridge{st: RoomState{On: true, Brightness: 40}, rooms: []string{"Basement"}}
	_, path := startDaemonForTest(t, fake)
	// A spun knob: twelve clicks started at once, all before the first
	// reading lands. Each must step from the one before it, not from the
	// same state.
	const n = 12
	errs := make(chan error, n)
	for range n {
		go func() {
			var out bytes.Buffer
			errs <- knob([]string{"up"}, path, &out)
		}()
	}
	for range n {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	p := connect(t, path)
	if st := p.next(); st.Brightness != 40+5*n {
		t.Fatalf("%d clicks from 40 should land at %d, not %d", n, 40+5*n, st.Brightness)
	}
}

func TestKnobWithoutADaemon(t *testing.T) {
	var out bytes.Buffer
	err := knob([]string{"up"}, filepath.Join(t.TempDir(), "none.sock"), &out)
	if err == nil || out.Len() != 0 {
		t.Fatalf("no daemon should be an error and print nothing: %v %q", err, out.String())
	}
}
