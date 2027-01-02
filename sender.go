package main

import (
	"context"
	"sync"
	"time"
)

// The sender owns writes to the bridge. The model hands it room edits and
// forgets them; it sends one at a time, in order, merging edits that pile
// up for a room, pacing consecutive writes, retrying a failure once, and
// reports each edit's outcome as a sentMsg. Whatever happens in the model
// while a send is out (more edits, a room switch, quitting) is just
// another push.

// roomEdit is a room's unconfirmed edits, handed to the sender.
type roomEdit struct {
	room string
	want partial
	gen  int     // the model's editGen when it was handed over
	via  *Bridge // the bridge to write to
}

// sentMsg is the outcome of one roomEdit.
type sentMsg struct {
	room    string
	carried partial // what the bridge now has: Off goes alone, colour and brightness wait
	gen     int
	via     *Bridge // the bridge written to
	err     error
}

// outbox is where the model hands edits: the sender in the program, a
// recorder in tests.
type outbox interface {
	push(roomEdit)
}

const (
	sendSpacing    = 250 * time.Millisecond // between consecutive sends: the bridge rate-limits writes
	sendRetryDelay = 500 * time.Millisecond // before the one retry of a failed send
	sendTimeout    = 8 * time.Second
)

type setFunc func(b *Bridge, ctx context.Context, room string, o SetOpts) error

// sender holds the queue under a mutex, so a push never blocks the model:
// the program's update loop must stay free to take the results.
type sender struct {
	set        setFunc
	emit       func(any)
	spacing    time.Duration
	retryDelay time.Duration

	mu     sync.Mutex
	queue  []*batch // one per room, in arrival order
	closed bool
	wake   chan struct{} // a nudge that the queue has something
}

func newSender(set setFunc, emit func(any)) *sender {
	return &sender{set: set, emit: emit, spacing: sendSpacing, retryDelay: sendRetryDelay, wake: make(chan struct{}, 1)}
}

// batch is a room's queued edits, merged: the later ones over the earlier.
type batch struct {
	room     string
	want     partial
	gens     []int
	via      *Bridge
	attempts int
}

func (s *sender) push(e roomEdit) {
	s.mu.Lock()
	s.enqueue(e)
	s.mu.Unlock()
	s.nudge()
}

// close lets run return once the queue is empty.
func (s *sender) close() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.nudge()
}

func (s *sender) nudge() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// enqueue adds an edit to its room's batch, or starts one. Caller holds mu.
func (s *sender) enqueue(e roomEdit) {
	for _, b := range s.queue {
		if b.room == e.room {
			b.want, b.gens, b.via = e.want.onto(b.want), append(b.gens, e.gen), e.via
			return
		}
	}
	s.queue = append(s.queue, &batch{room: e.room, want: e.want, gens: []int{e.gen}, via: e.via})
}

// pop takes the first batch; nil when the queue is empty, with closed
// saying whether more can come.
func (s *sender) pop() (b *batch, closed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.queue) == 0 {
		return nil, s.closed
	}
	b = s.queue[0]
	s.queue = s.queue[1:]
	return b, false
}

// requeue puts a failed batch back at the front for its retry. Edits for
// the room pushed while it was out join it, and it keeps the attempt.
func (s *sender) requeue(b *batch) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, n := range s.queue {
		if n.room == b.room {
			n.want, n.gens, n.attempts = n.want.onto(b.want), append(b.gens, n.gens...), b.attempts
			s.queue = append(s.queue[:i], s.queue[i+1:]...)
			s.queue = append([]*batch{n}, s.queue...)
			return
		}
	}
	s.queue = append([]*batch{b}, s.queue...)
}

// run sends until close is called and the queue is empty.
func (s *sender) run() {
	for {
		b, closed := s.pop()
		if b == nil {
			if closed {
				return
			}
			<-s.wake
			continue
		}
		o, carried := toSet(b.want)
		ctx, cancel := context.WithTimeout(context.Background(), sendTimeout)
		err := s.set(b.via, ctx, b.room, o)
		cancel()
		if err != nil && b.attempts < 1 {
			// Nothing on the bridge changed. Try once more after a pause.
			b.attempts++
			s.requeue(b)
			s.pause(s.retryDelay)
			continue
		}
		for _, g := range b.gens {
			s.emit(sentMsg{room: b.room, carried: carried, gen: g, via: b.via, err: err})
		}
		s.pause(s.spacing)
	}
}

func (s *sender) pause(d time.Duration) {
	if d > 0 {
		time.Sleep(d)
	}
}

// toSet is the bridge request for an edit, and what the bridge has once it
// takes it. Off goes alone: colour and brightness with it would turn the
// lights back on, so they wait in want for the next On.
func toSet(w partial) (SetOpts, partial) {
	o := SetOpts{}
	if w.power && !w.on {
		o.Off = true
		return o, partial{power: true}
	}
	if w.colour {
		if w.white {
			o.Mirek = defaultMirek
		} else {
			c := hslToRGB(w.hue, w.sat, w.light)
			o.Colour = &c
		}
	}
	if w.bright {
		o.Brightness = w.brightness
	}
	return o, w
}
