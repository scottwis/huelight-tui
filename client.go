package main

import (
	"bufio"
	"encoding/json"
	"net"
	"os/exec"
	"sync"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// A picker's end of the wire. The terminal picker talks to the daemon
// through a link: the real one is a socket connection that redials when
// it drops (the daemon leaves when idle and when upgraded, and systemd
// starts it again on the next connection); tests wire a link straight to
// an engine.

// link is where the picker sends its commands.
type link interface {
	send(Command)
}

type (
	stateMsg struct{ st State }  // the daemon published its state
	linkMsg  struct{ err error } // the connection came up (nil) or went down
)

// conn is a connection to the daemon that keeps itself alive.
type conn struct {
	path string
	emit func(tea.Msg)

	mu sync.Mutex
	c  net.Conn
}

func dial(path string, emit func(tea.Msg)) *conn {
	k := &conn{path: path, emit: emit}
	go k.keep()
	return k
}

// keep connects and reads until the connection drops, then tries again
// once a second. Each connection opens the picker, so the daemon reads
// the room and answers with the state.
func (k *conn) keep() {
	for {
		c, err := net.DialTimeout("unix", k.path, 3*time.Second)
		if err != nil {
			startDaemon()
			k.emit(linkMsg{err: err})
			time.Sleep(time.Second)
			continue
		}
		k.mu.Lock()
		k.c = c
		k.mu.Unlock()
		k.emit(linkMsg{})
		k.send(Command{Cmd: cmdOpen})
		sc := bufio.NewScanner(c)
		sc.Buffer(make([]byte, 256*1024), 256*1024)
		for sc.Scan() {
			var st State
			if err := json.Unmarshal(sc.Bytes(), &st); err == nil && st.Presets != nil {
				k.emit(stateMsg{st: st})
			}
		}
		k.mu.Lock()
		k.c = nil
		k.mu.Unlock()
		c.Close()
		k.emit(linkMsg{err: sc.Err()})
		time.Sleep(time.Second)
	}
}

// send writes a command; one sent while the connection is down is lost,
// which the picker shows by being unable to connect.
func (k *conn) send(c Command) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.c == nil {
		return
	}
	k.c.SetWriteDeadline(time.Now().Add(5 * time.Second))
	k.c.Write(encode(c))
}

// startDaemon asks systemd for the socket unit, for a login where it is
// installed but not yet active. Failing is fine: the dial just retries.
func startDaemon() {
	exec.Command("systemctl", "--user", "start", "huelight.socket").Run()
}

// control sends one command to the daemon and returns the state after it,
// for `huelight ctl`.
func control(path string, c Command) (State, error) {
	k, err := net.DialTimeout("unix", path, 3*time.Second)
	if err != nil {
		startDaemon()
		if k, err = net.DialTimeout("unix", path, 3*time.Second); err != nil {
			return State{}, err
		}
	}
	defer k.Close()
	k.SetDeadline(time.Now().Add(10 * time.Second))
	if c.Cmd != cmdGet {
		if _, err := k.Write(encode(c)); err != nil {
			return State{}, err
		}
	}
	// The answer carries this id; states broadcast meanwhile do not.
	const id = 1
	if _, err := k.Write(encode(Command{Cmd: cmdGet, ID: id})); err != nil {
		return State{}, err
	}
	sc := bufio.NewScanner(k)
	sc.Buffer(make([]byte, 256*1024), 256*1024)
	for sc.Scan() {
		var reply struct {
			State
			Error string `json:"error"`
		}
		if err := json.Unmarshal(sc.Bytes(), &reply); err != nil {
			return State{}, err
		}
		if reply.Error != "" {
			return State{}, errorString(reply.Error)
		}
		if reply.Reply == id {
			return reply.State, nil
		}
	}
	if err := sc.Err(); err != nil {
		return State{}, err
	}
	return State{}, errorString("daemon closed the connection")
}

type errorString string

func (e errorString) Error() string { return string(e) }
