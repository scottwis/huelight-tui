package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"net"
	"sync"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// A picker's end of the wire. The terminal picker talks to the daemon
// through a link: the real one is a socket connection that redials when
// it drops; tests wire a link straight to a state machine.

// link is where the picker sends its commands.
type link interface {
	send(Command)
}

type (
	stateMsg struct{ st State }  // the daemon published its state
	linkMsg  struct{ err error } // the connection came up (nil) or went down
)

// conn is a connection to the daemon that keeps itself alive. Commands
// sent while it is down wait and go out when it is up, so what the
// picker asked for right after starting (or pairing) is not lost.
type conn struct {
	path string
	emit func(tea.Msg)

	mu      sync.Mutex
	c       net.Conn
	pending []Command
}

func dial(path string, emit func(tea.Msg)) *conn {
	k := &conn{path: path, emit: emit}
	go k.keep()
	return k
}

// keep connects and reads until the connection drops, then tries again
// once a second. The daemon answers each connection with its state.
func (k *conn) keep() {
	for {
		c, err := net.DialTimeout("unix", k.path, 3*time.Second)
		if err != nil {
			k.emit(linkMsg{err: err})
			time.Sleep(time.Second)
			continue
		}
		k.mu.Lock()
		k.c = c
		for len(k.pending) > 0 && k.write(k.pending[0]) {
			k.pending = k.pending[1:]
		}
		k.mu.Unlock()
		k.emit(linkMsg{})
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
		err = sc.Err()
		if err == nil {
			err = errors.New("the daemon closed the connection") // a plain EOF is a disconnect too
		}
		k.emit(linkMsg{err: err})
		time.Sleep(time.Second)
	}
}

// send writes a command, or keeps it for when the connection is up.
func (k *conn) send(c Command) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.c == nil || !k.write(c) {
		k.pending = append(k.pending, c)
	}
}

// write puts a command on the connection; false if that failed, in which
// case the connection is closed and keep dials again, with the command
// still pending.
func (k *conn) write(c Command) bool {
	k.c.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if _, err := k.c.Write(encode(c)); err != nil {
		k.c.Close()
		k.c = nil
		return false
	}
	return true
}
