package main

import (
	"context"
	"net"
	"path/filepath"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// startDaemonForTest runs a daemon without a bridge on a socket in a
// temporary directory and returns the socket path.
func startDaemonForTest(t *testing.T) string {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", "")
	dir := t.TempDir()
	path := filepath.Join(dir, "huelight.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	d := &daemon{events: make(chan any, eventBuffer), clients: map[*client]bool{}}
	d.snd = newSender(func(*Bridge, context.Context, string, SetOpts) error { return nil }, func(msg any) { d.events <- msg })
	go d.snd.run()
	d.eng = newEngine(d, filepath.Join(dir, "presets.json"))
	go d.accept(ln)
	go d.run(false)
	t.Cleanup(func() { ln.Close() })
	return path
}

func TestDaemonOverTheSocket(t *testing.T) {
	path := startDaemonForTest(t)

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
