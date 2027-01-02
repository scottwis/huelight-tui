package main

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"os"
	"strconv"
	"time"

	openhue "github.com/openhue/openhue-go"
)

// The daemon runs the state machine for every picker. One goroutine owns
// it and takes every event from one channel: a picker's command, a picker
// arriving or leaving, the sender's report, a read's result, a timer, a
// tick. Nothing else touches the machine, so there is nothing to lock.
// Pickers connect over the Unix socket; systemd holds the socket and
// starts the daemon on the first connection. While a picker is connected
// the daemon does what the terminal picker did on its own: every fifth
// second it reads the room, every thirtieth in full.

const (
	tickEvery   = time.Second
	pollTicks   = 5
	fullTicks   = 30
	idleAfter   = 30 * time.Second // how long the last picker must be gone before the room is left alone
	eventBuffer = 64
)

type daemon struct {
	sm      *machine
	snd     *sender
	events  chan any
	clients map[*client]bool
	holders map[*client]bool // the pickers inside a begin/end bracket
	last    []byte           // the state last broadcast

	readFn    readFunc  // the bridge's Read, or a test's
	roomsFn   roomsFunc // the bridge's Rooms, or a test's
	tickEvery time.Duration
	idleAfter time.Duration
}

type (
	readFunc  func(b *Bridge, ctx context.Context, room string, full bool) (RoomState, error)
	roomsFunc func(b *Bridge, ctx context.Context) ([]string, error)
)

func newDaemon() *daemon {
	d := &daemon{events: make(chan any, eventBuffer), clients: map[*client]bool{}, holders: map[*client]bool{}, readFn: (*Bridge).Read, roomsFn: (*Bridge).Rooms, tickEvery: tickEvery, idleAfter: idleAfter}
	d.snd = newSender((*Bridge).Set, func(msg any) { d.events <- msg })
	return d
}

type client struct {
	conn net.Conn
	out  chan []byte // lines to write; closed to end the writer
}

type (
	clientNew struct{ c *client } // a picker connected
	clientMsg struct {            // a line from a picker
		c   *client
		cmd Command
	}
	clientGone struct{ c *client } // a picker's connection ended
)

// serve runs the daemon. The listener is the one systemd passed in, or
// one opened here when run by hand.
func serve() error {
	ln, err := listen()
	if err != nil {
		return err
	}
	defer ln.Close()
	d := newDaemon()
	go d.snd.run()
	d.sm = newMachine(d, statePath(), "", false)
	go d.accept(ln)
	d.run()
	return nil
}

// listen takes the socket from systemd (LISTEN_FDS=1, fd 3) or binds the
// path itself, refusing to take it from a daemon that is still answering.
func listen() (net.Listener, error) {
	if os.Getenv("LISTEN_PID") == strconv.Itoa(os.Getpid()) && os.Getenv("LISTEN_FDS") == "1" {
		f := os.NewFile(3, "socket")
		defer f.Close()
		return net.FileListener(f)
	}
	path := socketPath()
	if c, err := net.DialTimeout("unix", path, time.Second); err == nil {
		c.Close()
		return nil, fmt.Errorf("a huelight daemon is already listening on %s", path)
	}
	os.Remove(path) // left by a daemon that did not get to clean up
	return net.Listen("unix", path)
}

func (d *daemon) accept(ln net.Listener) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		c := &client{conn: conn, out: make(chan []byte, 16)}
		go c.write()
		d.events <- clientNew{c: c}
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

// run is the loop that owns the state machine. The room is read while a
// picker is connected, and for idleAfter once the last one has gone: a
// knob is a picker per click, and a burst of them is one visit, not a
// room list and a full reading each.
func (d *daemon) run() {
	tick := time.NewTicker(d.tickEvery)
	tick.Stop()
	ticks := 0
	idle := time.NewTimer(d.idleAfter)
	idle.Stop()
	for {
		var asker *client // the picker whose command this turn applied, answered with its id
		var id int
		select {
		case ev := <-d.events:
			switch ev := ev.(type) {
			case clientNew:
				if len(d.clients) == 0 {
					idle.Stop()
					if !d.sm.listening {
						d.sm.start() // the room list and a full reading, as the picker did on start
						ticks = 0
						tick.Reset(d.tickEvery)
					}
				}
				d.clients[ev.c] = true
				ev.c.send(encode(d.sm.state()))
			case clientMsg:
				d.onCommand(ev.c, ev.cmd)
				asker, id = ev.c, ev.cmd.ID
			case clientGone:
				d.onGone(ev.c)
				if len(d.clients) == 0 {
					idle.Reset(d.idleAfter)
				}
			case probe:
				ev.f()
			default:
				d.sm.handle(ev)
			}
		case <-idle.C:
			if len(d.clients) == 0 {
				tick.Stop()
				d.sm.idle()
			}
		case <-tick.C:
			ticks++
			if ticks%pollTicks == 0 {
				d.sm.poll(ticks%fullTicks == 0)
			}
		}
		d.broadcast(asker, id)
	}
}

// onCommand applies a picker's command and tells it when the command was
// not one. The machine has one begin/end bracket; the daemon keeps it
// open while any picker is inside one, so one picker's end (or going)
// does not cut another's drag into pieces.
func (d *daemon) onCommand(c *client, cmd Command) {
	switch cmd.Cmd {
	case cmdBegin:
		if d.holders[c] {
			return
		}
		d.holders[c] = true
		if len(d.holders) > 1 {
			return // already open
		}
	case cmdEnd:
		if !d.release(c) {
			return
		}
	}
	if err := d.sm.apply(cmd); err != nil {
		c.send(encode(map[string]string{"error": err.Error()}))
	}
}

// release takes a picker out of the bracket; true if it was the last one
// in, so the bracket itself should end.
func (d *daemon) release(c *client) bool {
	if !d.holders[c] {
		return false
	}
	delete(d.holders, c)
	return len(d.holders) == 0
}

// onGone forgets a picker and ends the drag it was inside.
func (d *daemon) onGone(c *client) {
	delete(d.clients, c)
	close(c.out)
	if d.release(c) {
		d.sm.apply(Command{Cmd: cmdEnd})
	}
}

// broadcast sends the state to every picker when it changed, and to the
// asker, with its command's id as reply, whether it changed or not.
func (d *daemon) broadcast(asker *client, id int) {
	st := d.sm.state()
	line := encode(st)
	changed := string(line) != string(d.last)
	d.last = line
	for c := range d.clients {
		if c == asker && id != 0 {
			st.Reply = id
			c.send(encode(st))
		} else if changed {
			c.send(line)
		}
	}
}

// ---- host ----

func (d *daemon) push(e roomEdit) { d.snd.push(e) }

func (d *daemon) read(b *Bridge, room string, full bool, gen int) {
	started := time.Now()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), readTimeout)
		defer cancel()
		st, err := d.readFn(b, ctx, room, full)
		d.events <- readMsg{b: b, room: room, gen: gen, started: started, st: st, err: err, full: full}
	}()
}

func (d *daemon) rooms(b *Bridge) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), readTimeout)
		defer cancel()
		names, err := d.roomsFn(b, ctx)
		d.events <- roomsMsg{b: b, names: names, err: err}
	}()
}

func (d *daemon) after(dur time.Duration, msg any) {
	time.AfterFunc(dur, func() { d.events <- msg })
}

// probe runs a function on the daemon's goroutine, where the machine may
// be looked at; tests use it.
type probe struct{ f func() }

// discover looks for a bridge on the network.
func (d *daemon) discover(seq int) {
	go func() {
		b, err := openhue.NewBridgeDiscovery(openhue.WithTimeout(3 * time.Second)).Discover()
		msg := discoverMsg{seq: seq, err: err}
		if err == nil {
			msg.ip = b.IpAddress
		}
		d.events <- msg
	}()
}

// pairTry asks the bridge for a key once. Until the link button is pressed
// the bridge says so, which comes back with retry set.
func (d *daemon) pairTry(ip string, seq int) {
	go func() {
		a, err := openhue.NewAuthenticator(ip, openhue.WithDeviceType(deviceType()))
		if err != nil {
			d.events <- pairMsg{seq: seq, err: err}
			return
		}
		key, retry, err := a.Authenticate()
		d.events <- pairMsg{seq: seq, key: key, retry: retry, err: err}
	}()
}
