package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"time"
)

// The daemon runs the engine. One goroutine owns it and takes every event
// from one channel: a picker's command, a picker arriving or leaving, the
// sender's report, a read's result, a timer. Nothing else touches the
// engine, so there is nothing to lock. Pickers connect over the Unix
// socket; systemd holds the socket and starts the daemon on the first
// connection, and the daemon leaves once it has been alone for a while or
// the binary on disk is replaced, so an upgrade takes effect by itself.

const (
	idleExit      = 10 * time.Minute // alone this long with nothing to send: leave
	pollEvery     = 5 * time.Second  // power and brightness while a picker is open
	pollFullEvery = 6                // every sixth poll fetches the colour too
	staleAfter    = 2 * time.Second  // with no picker open, a reading this old is refreshed before a knob acts on it
	eventBuffer   = 64
)

type daemon struct {
	eng     *engine
	snd     *sender
	events  chan any
	clients map[*client]bool
	last    []byte // the state last broadcast
	exe     exeStamp

	// Commands waiting for a reading of the room, in order. A knob's
	// "brightness +5" or "toggle" acts on the room as it is, so against a
	// room never read, or one nobody has had open for a while, it waits
	// for a fresh reading (or the read to fail) and then runs; whatever
	// arrives behind it waits too, so order holds.
	waiting    []clientMsg
	lastRead   time.Time     // when the shown room was last read
	staleAfter time.Duration // a reading older than this, with no picker open, is refreshed first
	holder     *client       // the picker inside a begin/end bracket, whose going ends it
	pollEvery  time.Duration
	idleExit   time.Duration

	readFn  readFunc  // the bridge's Read, or a test's
	roomsFn roomsFunc // the bridge's Rooms, or a test's
}

type (
	readFunc  func(b *Bridge, ctx context.Context, room string, full bool) (RoomState, error)
	roomsFunc func(b *Bridge, ctx context.Context) ([]string, error)
)

func newDaemon() *daemon {
	d := &daemon{events: make(chan any, eventBuffer), clients: map[*client]bool{}, readFn: (*Bridge).Read, roomsFn: (*Bridge).Rooms, staleAfter: staleAfter, pollEvery: pollEvery, idleExit: idleExit}
	d.exe = stampExe()
	d.snd = newSender((*Bridge).Set, func(msg any) { d.events <- msg })
	return d
}

type client struct {
	conn net.Conn
	out  chan []byte // lines to write; closed to end the writer
	open bool        // the picker is on screen
}

type (
	clientMsg struct { // a line from a picker
		c   *client
		cmd Command
	}
	clientGone struct{ c *client }
	pollMsg    struct{}
)

// serve runs the daemon until it decides to leave. The listener is the
// one systemd passed in, or one opened here when run by hand.
func serve() error {
	ln, activated, err := listen()
	if err != nil {
		return err
	}
	defer ln.Close()
	d := newDaemon()
	go d.snd.run()
	d.eng = newEngine(d, statePath())
	d.eng.refresh() // read the room before the first command needs it
	go d.accept(ln)
	d.run(activated)
	return nil
}

// listen takes the socket from systemd (LISTEN_FDS=1, fd 3) or binds the
// path itself, refusing to take it from a daemon that is still answering.
func listen() (ln net.Listener, activated bool, err error) {
	if os.Getenv("LISTEN_PID") == strconv.Itoa(os.Getpid()) && os.Getenv("LISTEN_FDS") == "1" {
		f := os.NewFile(3, "socket")
		ln, err = net.FileListener(f)
		f.Close()
		return ln, true, err
	}
	path := socketPath()
	if c, err := net.DialTimeout("unix", path, time.Second); err == nil {
		c.Close()
		return nil, false, fmt.Errorf("a huelight daemon is already listening on %s", path)
	}
	os.Remove(path) // left by a daemon that did not get to clean up
	ln, err = net.Listen("unix", path)
	return ln, false, err
}

func (d *daemon) accept(ln net.Listener) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		c := &client{conn: conn, out: make(chan []byte, 16)}
		go c.write()
		go d.readFrom(c)
	}
}

// readFrom turns a picker's lines into events, and its going into one.
func (d *daemon) readFrom(c *client) {
	sc := bufio.NewScanner(c.conn)
	sc.Buffer(make([]byte, 64*1024), 64*1024)
	for sc.Scan() {
		var cmd Command
		if err := decodeCommand(sc.Bytes(), &cmd); err != nil {
			c.send(encode(map[string]string{"error": err.Error()}))
			continue
		}
		d.events <- clientMsg{c: c, cmd: cmd}
	}
	d.events <- clientGone{c: c}
}

// write drains a client's lines. A picker that stops reading falls behind
// in its channel and is dropped, so it cannot stall the others.
func (c *client) write() {
	for line := range c.out {
		c.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
		if _, err := c.conn.Write(line); err != nil {
			break
		}
	}
	c.conn.Close()
}

func (c *client) send(line []byte) {
	select {
	case c.out <- line:
	default:
		c.conn.Close() // the reader sees EOF and reports it gone
	}
}

// run is the loop that owns the engine. The room is polled while a picker
// is open; the idle clock counts from the last picker's arrival or
// departure, not from the daemon's own reads and timers, so a bridge that
// is away does not keep it alive.
func (d *daemon) run(activated bool) {
	poll := time.NewTicker(d.pollEvery)
	poll.Stop()
	polling := false
	polls := 0
	idle := time.NewTimer(d.idleExit)
	for {
		select {
		case ev := <-d.events:
			switch ev := ev.(type) {
			case clientMsg:
				d.onCommand(ev.c, ev.cmd)
				resetTimer(idle, d.idleExit)
			case clientGone:
				d.onGone(ev.c)
				resetTimer(idle, d.idleExit)
			default:
				if r, ok := ev.(readMsg); ok && r.err == nil && r.room == d.eng.room {
					d.lastRead = time.Now()
				}
				d.eng.handle(ev)
				d.release()
			}
		case <-poll.C:
			polls++
			d.eng.poll(polls%pollFullEvery == 0)
		case <-idle.C:
			// Alone, with nothing in flight: leave if systemd will bring
			// the daemon back, or if the binary has been replaced. Without
			// activation a hand-run daemon stays.
			if len(d.clients) == 0 && d.eng.pending == 0 && (activated || d.exe.changed()) {
				d.snd.close()
				return
			}
			idle.Reset(d.idleExit)
			continue
		}
		if open := d.anyOpen(); open != polling {
			polling = open
			if open {
				poll.Reset(d.pollEvery)
			} else {
				poll.Stop()
			}
		}
		d.broadcast()
	}
}

// resetTimer restarts a timer that may or may not have fired.
func resetTimer(t *time.Timer, d time.Duration) {
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}
	t.Reset(d)
}

// onCommand applies a picker's command, or queues it behind a reading of
// the room (see waiting). open and close never wait.
func (d *daemon) onCommand(c *client, cmd Command) {
	if !d.clients[c] {
		d.clients[c] = true
	}
	switch cmd.Cmd {
	case cmdOpen, cmdClose:
	default:
		if len(d.waiting) > 0 || d.mustWait(cmd) {
			d.waiting = append(d.waiting, clientMsg{c: c, cmd: cmd})
			return
		}
	}
	d.do(c, cmd)
}

// mustWait reports whether a command needs a reading of the room first,
// starting one if so: the room has never been read, or the command acts
// on the room's current state and nobody has had it open to keep the
// reading fresh.
func (d *daemon) mustWait(cmd Command) bool {
	if d.eng.bridge == nil {
		return false
	}
	stale := !d.anyOpen() && time.Since(d.lastRead) > d.staleAfter
	if !d.eng.placeholder && !(stale && dependsOnState(cmd)) {
		return false
	}
	d.eng.readCmd(true)
	return d.eng.readInFlight
}

// dependsOnState lists the commands whose effect is relative to what the
// room shows now.
func dependsOnState(cmd Command) bool {
	switch cmd.Cmd {
	case cmdToggle, cmdNudge, cmdGet:
		return true
	case cmdBrightness:
		return cmd.Delta != 0
	}
	return false
}

func (d *daemon) anyOpen() bool {
	for c := range d.clients {
		if c.open {
			return true
		}
	}
	return false
}

// release runs the waiting commands once no reading is out: the one they
// waited for landed or failed. It stops again if a command starts a
// reading (a room change), so the ones behind it see that room.
func (d *daemon) release() {
	for len(d.waiting) > 0 {
		if d.eng.bridge != nil && d.eng.readInFlight {
			return
		}
		w := d.waiting[0]
		d.waiting = d.waiting[1:]
		if d.clients[w.c] {
			d.do(w.c, w.cmd)
		} else {
			d.eng.apply(w.cmd) // the asker left; what it asked still happens
		}
	}
}

// onGone forgets a picker, and ends the drag it was inside. A connection
// that never sent a command is not in clients but still has a writer to
// let go of.
func (d *daemon) onGone(c *client) {
	if !d.clients[c] {
		close(c.out)
		return
	}
	delete(d.clients, c)
	close(c.out)
	if d.holder == c {
		d.holder = nil
		d.eng.apply(Command{Cmd: cmdEnd})
	}
}

// do applies one command now.
func (d *daemon) do(c *client, cmd Command) {
	switch cmd.Cmd {
	case cmdOpen:
		wasOpen := false
		for o := range d.clients {
			wasOpen = wasOpen || o.open
		}
		c.open = true
		if !wasOpen {
			d.eng.refresh() // the first picker on screen gets a fresh reading
		}
		c.send(encode(d.eng.state()))
	case cmdClose:
		c.open = false
	case cmdGet:
		st := d.eng.state()
		st.Reply = cmd.ID
		c.send(encode(st))
	default:
		switch cmd.Cmd {
		case cmdBegin:
			d.holder = c
		case cmdEnd:
			d.holder = nil
		}
		if err := d.eng.apply(cmd); err != nil {
			c.send(encode(map[string]string{"error": err.Error()}))
		}
	}
}

// broadcast sends the state to every picker when it changed.
func (d *daemon) broadcast() {
	line := encode(d.eng.state())
	if string(line) == string(d.last) {
		return
	}
	d.last = line
	for c := range d.clients {
		c.send(line)
	}
}

// ---- host ----

func (d *daemon) push(e roomEdit) { d.snd.push(e) }

func (d *daemon) read(room string, full bool, gen int) {
	bridge := d.eng.bridge
	started := time.Now()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), readTimeout)
		defer cancel()
		st, err := d.readFn(bridge, ctx, room, full)
		d.events <- readMsg{room: room, gen: gen, started: started, st: st, err: err, full: full}
	}()
}

func (d *daemon) rooms() {
	bridge := d.eng.bridge
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), readTimeout)
		defer cancel()
		names, err := d.roomsFn(bridge, ctx)
		d.events <- roomsMsg{names: names, err: err}
	}()
}

func (d *daemon) after(dur time.Duration, msg any) {
	time.AfterFunc(dur, func() { d.events <- msg })
}

// ---- The binary on disk ----

// exeStamp remembers the binary the daemon started from, so it can tell
// when a package upgrade has replaced it.
type exeStamp struct {
	path string
	mod  time.Time
	size int64
}

func stampExe() exeStamp {
	path, err := os.Executable()
	if err != nil {
		return exeStamp{}
	}
	fi, err := os.Stat(path)
	if err != nil {
		return exeStamp{path: path}
	}
	return exeStamp{path: path, mod: fi.ModTime(), size: fi.Size()}
}

func (s exeStamp) changed() bool {
	if s.path == "" {
		return false
	}
	fi, err := os.Stat(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return true
	}
	return err == nil && (!fi.ModTime().Equal(s.mod) || fi.Size() != s.size)
}

// decodeCommand parses one line, refusing anything but an object with cmd.
func decodeCommand(line []byte, c *Command) error {
	*c = Command{}
	if err := unmarshalStrict(line, c); err != nil {
		return fmt.Errorf("bad command: %v", err)
	}
	if c.Cmd == "" {
		return fmt.Errorf("bad command: no cmd")
	}
	return nil
}
