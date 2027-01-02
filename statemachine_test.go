package main

import (
	"errors"
	"fmt"
	"math"
	"math/rand"
	"os"
	"strings"
	"testing"
	"time"
)

// recorder stands in for the daemon: it keeps what the state machine asks of its
// host, so a test can answer in whatever order it likes.
type recorder struct {
	edits     []roomEdit
	reads     []readReq
	roomLists int
	timers    []timer
	discovers []int
	pairs     []pairReq
}

type pairReq struct {
	ip  string
	seq int
}

type readReq struct {
	room string
	full bool
	gen  int
}

type timer struct {
	d   time.Duration
	msg any
}

func (r *recorder) push(e roomEdit) { r.edits = append(r.edits, e) }
func (r *recorder) read(_ *Bridge, room string, full bool, gen int) {
	r.reads = append(r.reads, readReq{room, full, gen})
}
func (r *recorder) rooms(_ *Bridge)                { r.roomLists++ }
func (r *recorder) discover(seq int)               { r.discovers = append(r.discovers, seq) }
func (r *recorder) pairTry(ip string, seq int)     { r.pairs = append(r.pairs, pairReq{ip, seq}) }
func (r *recorder) after(d time.Duration, msg any) { r.timers = append(r.timers, timer{d, msg}) }
func (r *recorder) lastRead() readReq              { return r.reads[len(r.reads)-1] }

// fire delivers every timer the state machine has set, in order.
func (r *recorder) fire(e *machine) {
	ts := r.timers
	r.timers = nil
	for _, t := range ts {
		e.handle(t.msg)
	}
}

// fresh is a state machine for one room with a bridge, as newMachine leaves it
// before the first read.
func fresh() *machine {
	e := &machine{h: &recorder{}, room: "Basement", bridge: &Bridge{}, selHint: -1, wantFull: true, listening: true,
		observed: lights{hue: 30, sat: 0.2, light: 0.9, brightness: 100, on: true}}
	e.show()
	return e
}

func rec(e *machine) *recorder { return e.h.(*recorder) }

// sendNow is what the debounce running out does.
func sendNow(e *machine) { e.push() }

// queued is how many edits the sender holds.
func queued(e *machine) int { return len(rec(e).edits) }

// last is what the bridge will have once the newest handed-over edit lands.
func last(e *machine) partial {
	es := rec(e).edits
	if len(es) == 0 {
		return partial{}
	}
	_, carried := toSet(es[len(es)-1].want)
	return carried
}

// lastOpts is the bridge request for the newest handed-over edit.
func lastOpts(e *machine) SetOpts {
	es := rec(e).edits
	o, _ := toSet(es[len(es)-1].want)
	return o
}

// result reports the outcome of the oldest handed-over edit, as the sender
// would; ok and failed are its two shapes.
func result(e *machine, err error) {
	r := rec(e)
	if len(r.edits) == 0 {
		panic("no edit to report")
	}
	ed := r.edits[0]
	r.edits = r.edits[1:]
	_, carried := toSet(ed.want)
	e.handle(sentMsg{room: ed.room, carried: carried, gen: ed.gen, via: ed.via, err: err})
}

func ok(e *machine)     { result(e, nil) }
func failed(e *machine) { result(e, errors.New("timeout")) }

// reading is what a read started now against e would return.
func reading(e *machine, st RoomState, full bool) readMsg {
	return readMsg{b: e.bridge, room: e.room, gen: e.writeGen, started: time.Now(), st: st, full: full}
}

func shown(e *machine) lights {
	return lights{e.hue, e.sat, e.light, e.white, e.brightness, e.on}
}

var warmWhite = RoomState{On: true, Brightness: 40, X: 0.4572, Y: 0.4099, HasXY: true} // hue 39

func TestEditsAreNeverTakenAwayByReads(t *testing.T) {
	// Whatever the timing, a read writes only what the bridge reported, and
	// the picker keeps showing the edit until the bridge confirms it.
	cases := []struct {
		name string
		edit func(e *machine)
		read RoomState
		want lights
	}{
		{"colour during startup read", func(e *machine) { e.setHsl(200, 1, 0.5) }, warmWhite,
			lights{hue: 200, sat: 1, light: 0.5, brightness: 40, on: true}},
		{"brightness inside the debounce", func(e *machine) { e.setBrightness(70) }, warmWhite,
			lights{hue: 39, sat: 1, light: 0.5, brightness: 70, on: true}},
		{"off inside the debounce", func(e *machine) { e.setPower(false) }, warmWhite,
			lights{hue: 39, sat: 1, light: 0.5, brightness: 40, on: false}},
		{"edit turns lights on while the bridge says off", func(e *machine) { e.setBrightness(70) },
			RoomState{On: false, Brightness: 40, X: 0.4572, Y: 0.4099, HasXY: true},
			lights{hue: 39, sat: 1, light: 0.5, brightness: 70, on: true}},
	}
	for _, c := range cases {
		e := fresh()
		e.readCmd(true)
		msg := reading(e, c.read, true) // the read began before the edit
		c.edit(e)
		e.handle(msg)
		if math.Round(e.hue) != math.Round(c.want.hue) || e.brightness != c.want.brightness || e.on != c.want.on {
			t.Errorf("%s: shown hue=%.0f brightness=%d on=%v, want %+v", c.name, e.hue, e.brightness, e.on, c.want)
		}
		if e.want.empty() {
			t.Errorf("%s: the edit was dropped", c.name)
		}
		if e.observed.brightness != 40 {
			t.Errorf("%s: observed not updated: %+v", c.name, e.observed)
		}
	}
}

func TestEditSupersedesQueuedOff(t *testing.T) {
	e := fresh()
	e.setPower(false)
	e.setHsl(200, 1, 0.5)
	if !e.on || !e.want.on || !e.want.colour {
		t.Fatalf("edit after off: on=%v want=%+v", e.on, e.want)
	}
	sendNow(e)
	if queued(e) != 1 || last(e).on != true || !last(e).colour {
		t.Fatalf("send should carry On with the colour: %+v", last(e))
	}
	// Off goes alone; a colour edited before it stays shown and waits for
	// the next On.
	e = fresh()
	e.setHsl(200, 1, 0.5)
	e.setPower(false)
	sendNow(e)
	if e.want.on || !e.want.colour || last(e).colour || !last(e).power || math.Round(e.hue) != 200 {
		t.Fatalf("off should send alone and keep the colour: want=%+v sent=%+v", e.want, last(e))
	}
	ok(e)
	if e.observed.on || !e.want.colour || e.want.power || e.unsent() {
		t.Fatalf("after off: observed=%+v want=%+v unsent=%v", e.observed, e.want, e.unsent())
	}
	e.setPower(true)
	sendNow(e)
	if !last(e).colour || !last(e).on || math.Round(last(e).hue) != 200 {
		t.Fatalf("on should carry the waiting colour: %+v", last(e))
	}
}

func TestOffSnapshotKeepsColourForOn(t *testing.T) {
	// Blue at 40, off, then red at 80. Undo turns the room off and shows
	// blue at 40 again; On brings blue at 40 back, not red.
	e := fresh()
	e.wantFull = false
	e.edit(func() { e.setHsl(240, 1, 0.5); e.setBrightness(40) })
	sendNow(e)
	ok(e)
	e.edit(func() { e.setPower(false) })
	sendNow(e)
	ok(e)
	e.edit(func() { e.setHsl(0, 1, 0.5); e.setBrightness(80) })
	sendNow(e)
	ok(e)
	if e.observed.hue != 0 || e.observed.brightness != 80 || !e.observed.on {
		t.Fatalf("setup: observed=%+v", e.observed)
	}
	e.undo()
	if e.on || math.Round(e.hue) != 240 || e.brightness != 40 {
		t.Fatalf("undo should show the off step with its colour: on=%v hue=%.0f brightness=%d", e.on, e.hue, e.brightness)
	}
	sendNow(e)
	if last(e).colour || !last(e).power || last(e).on {
		t.Fatalf("undo to off should send Off alone: %+v", last(e))
	}
	ok(e)
	if math.Round(e.hue) != 240 || e.brightness != 40 || e.on {
		t.Fatalf("after Off confirmed: hue=%.0f brightness=%d on=%v", e.hue, e.brightness, e.on)
	}
	e.edit(func() { e.setPower(true) })
	sendNow(e)
	if !last(e).colour || math.Round(last(e).hue) != 240 || last(e).brightness != 40 || !last(e).on {
		t.Fatalf("On should carry blue at 40: %+v", last(e))
	}
}

func TestSendConfirmsAndStaleReadsAreDropped(t *testing.T) {
	e := fresh()
	e.setHsl(200, 1, 0.5)
	e.readCmd(false)
	stale := reading(e, RoomState{On: true, Brightness: 100}, false) // began before the send completes
	sendNow(e)
	if queued(e) != 1 {
		t.Fatal("send should start")
	}
	ok(e)
	if !e.want.empty() || math.Round(e.observed.hue) != 200 || math.Round(e.hue) != 200 || e.pending != 0 {
		t.Fatalf("after confirm: want=%+v observed=%+v shown hue=%.0f", e.want, e.observed, e.hue)
	}
	e.handle(stale)
	if math.Round(e.observed.hue) != 200 || e.readInFlight {
		t.Fatalf("stale read applied or left in flight: %+v", e.observed)
	}
	// A read begun right after the confirmation may still see the old state
	// on the bridge; it is dropped too. One begun after the settle time is
	// taken.
	e.readCmd(true)
	early := reading(e, warmWhite, true)
	e.handle(early)
	if math.Round(e.hue) != 200 || !e.wantFull {
		t.Fatalf("read inside the settle window applied: hue=%.0f wantFull=%v", e.hue, e.wantFull)
	}
	e.confirmedAt = time.Now().Add(-2 * settleAfterSend)
	e.readCmd(true)
	e.handle(reading(e, warmWhite, true))
	if math.Round(e.hue) != 39 || e.wantFull {
		t.Fatalf("settled read not applied: hue=%.0f wantFull=%v", e.hue, e.wantFull)
	}
}

func TestEditDuringSendIsSentAfterwards(t *testing.T) {
	e := fresh()
	e.setBrightness(30)
	sendNow(e)
	e.setBrightness(60) // newer than what is in flight
	sendNow(e)
	if queued(e) != 2 || last(e).brightness != 60 {
		t.Fatal("the newer edit should be handed over behind the first")
	}
	ok(e) // the 30 lands
	if !e.want.bright || e.want.brightness != 60 || e.brightness != 60 {
		t.Fatalf("newer edit lost at confirmation: want=%+v shown=%d", e.want, e.brightness)
	}
	if e.observed.brightness != 30 {
		t.Fatalf("confirmed send not observed: %+v", e.observed)
	}
	ok(e) // the 60 lands
	if !e.want.empty() || e.observed.brightness != 60 {
		t.Fatalf("after both: want=%+v observed=%+v", e.want, e.observed)
	}
}

func TestRoomReplyAndFullReadBookkeeping(t *testing.T) {
	// A reply from the room the picker left is dropped and the new room
	// read; a full read asked for during a partial read follows it; a send
	// confirmed for the old room does not land in the new one.
	e := fresh()
	e.readCmd(false)
	e.setHsl(200, 1, 0.5)
	sendNow(e)
	e.switchRoom("Kitchen")
	if !e.want.empty() || !e.wantFull || math.Round(e.hue) != 200 {
		t.Fatalf("after switch: want=%+v wantFull=%v hue=%.0f", e.want, e.wantFull, e.hue)
	}
	ok(e)
	if e.pending != 0 || !e.want.empty() || !e.wantFull {
		t.Fatalf("old room's send confirmed into the new room: %+v", e)
	}
	reads := len(rec(e).reads)
	e.handle(readMsg{b: e.bridge, room: "Basement", gen: 0, started: time.Now(), st: warmWhite})
	if len(rec(e).reads) != reads+1 || !e.readInFlight || rec(e).lastRead().room != "Kitchen" || e.observed.brightness == 40 {
		t.Fatalf("old-room reply: reads=%+v inFlight=%v observed=%+v", rec(e).reads, e.readInFlight, e.observed)
	}
	e = fresh()
	e.wantFull = false
	e.readCmd(false)
	if e.readCmd(true) || !e.wantFull {
		t.Fatal("full read during a partial read should wait, not overlap")
	}
	e.handle(reading(e, RoomState{On: true, Brightness: 40}, false))
	if !e.readInFlight || !e.wantFull || !rec(e).lastRead().full {
		t.Fatal("pending full read not started after the partial one")
	}
}

func TestExternalChangeRefreshesSelection(t *testing.T) {
	b := 100
	e := fresh()
	e.wantFull = false
	e.observed = lights{hue: 200, sat: 1, light: 0.5, brightness: 100, on: true}
	e.show()
	e.presets = []*Preset{{H: 30, S: 0.2, L: 0.9}, {Key: "a", H: 200, S: 1, L: 0.5, B: &b}}
	if e.selected() != 1 {
		t.Fatalf("setup: selected=%d", e.selected())
	}
	e.readCmd(false)
	e.handle(reading(e, RoomState{On: true, Brightness: 60}, false))
	if e.brightness != 60 || e.selected() != -1 {
		t.Fatalf("after external dim: brightness=%d selected=%d", e.brightness, e.selected())
	}
	e.readCmd(false)
	e.handle(reading(e, RoomState{On: true, Brightness: 100}, false))
	if e.selected() != 1 {
		t.Fatalf("after restore: selected=%d", e.selected())
	}
}

func TestNewMachineWithoutConfigurationRunsUnpaired(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", "")
	r := &recorder{}
	e := newMachine(r, t.TempDir()+"/p.json", "", false)
	if !e.unpaired || e.bridge != nil || e.state().Bridge != bridgeUnpaired {
		t.Fatalf("no configuration: unpaired=%v bridge=%v state=%q", e.unpaired, e.bridge, e.state().Bridge)
	}
	if e.room != "Basement" || len(e.presets) != presetColumns {
		t.Fatalf("defaults: room=%q presets=%d", e.room, len(e.presets))
	}
	// Edits still work, confirming themselves.
	e.setBrightness(40)
	r.fire(e) // the debounce
	if e.observed.brightness != 40 || !e.want.empty() {
		t.Fatalf("unpaired edit: observed=%+v want=%+v", e.observed, e.want)
	}
	// Given a bridge, opening reads the room in full and lists the rooms.
	e.bridge = &Bridge{}
	e.refresh()
	if r.roomLists != 1 || !e.readInFlight || !r.lastRead().full || !e.reading {
		t.Fatalf("refresh: rooms=%d reads=%+v reading=%v", r.roomLists, r.reads, e.reading)
	}
	if e.readCmd(true) {
		t.Fatal("second read started while the first is in flight")
	}
}

func TestUndoRestoresThroughWant(t *testing.T) {
	e := fresh()
	e.wantFull = false
	e.edit(func() { e.setHsl(200, 1, 0.5) })
	e.edit(func() { e.setPower(false) })
	if e.on {
		t.Fatal("setup: should be off")
	}
	e.undo()
	if !e.on || !e.want.on || !e.want.colour || math.Round(e.want.hue) != 200 {
		t.Fatalf("undo of Off should ask for the colour on again: on=%v want=%+v", e.on, e.want)
	}
}

func TestFailedSendKeepsNewerEdits(t *testing.T) {
	e := fresh()
	e.setBrightness(30)
	sendNow(e)
	e.setBrightness(60)
	sendNow(e) // behind the first
	failed(e)
	if !e.want.bright || e.want.brightness != 60 || e.brightness != 60 || queued(e) != 1 {
		t.Fatalf("newer edit dropped by the failure: want=%+v shown=%d", e.want, e.brightness)
	}
	// With nothing newer, the failed edit is dropped and the display
	// returns to what the bridge has.
	e = fresh()
	e.setBrightness(30)
	sendNow(e)
	failed(e)
	if !e.want.empty() || e.brightness != 100 || !e.unreachable {
		t.Fatalf("failed edit kept: want=%+v shown=%d", e.want, e.brightness)
	}
	// A failure for the room left does not touch the new room's edits.
	e = fresh()
	e.setBrightness(30)
	sendNow(e)
	e.switchRoom("Kitchen")
	e.setBrightness(80)
	failed(e)
	if e.want.brightness != 80 || e.brightness != 80 {
		t.Fatalf("other room's failure cleared edits: want=%+v shown=%d", e.want, e.brightness)
	}
}

// TestInterleavings drives random orderings of edits, sends, confirmations,
// failures, reads and room switches against a simulated bridge, and checks
// on every step what the split is meant to guarantee:
//   - what is shown is always observed with want over it;
//   - a read never changes want;
//   - want changes only through an edit, a confirmed or failed send with
//     nothing edited since, or a room switch;
//   - once everything is sent and confirmed, the bridge has the latest
//     edit of every field, and shows the same as the picker.
func TestInterleavings(t *testing.T) {
	rooms := []string{"Basement", "Kitchen"}
	for seed := int64(0); seed < 3000; seed++ {
		rng := rand.New(rand.NewSource(seed))
		bridge := map[string]lights{}
		for _, r := range rooms {
			bridge[r] = lights{hue: 30, sat: 0.2, light: 0.9, brightness: 100, on: true}
		}
		// The latest edit of each field, per room, that must reach the bridge.
		type expect struct {
			colour *lights
			bright *int
			on     *bool
		}
		want := map[string]*expect{}
		for _, r := range rooms {
			want[r] = &expect{}
		}
		e := fresh()
		e.observed = bridge[e.room]
		e.show()
		var pendingRead *readMsg
		sessionGen := 0 // editGen when the room was last entered

		check := func(step string) {
			t.Helper()
			if l := e.want.over(e.observed); shown(e) != l {
				t.Fatalf("seed %d %s: shown %+v is not want over observed %+v", seed, step, shown(e), l)
			}
		}
		apply := func(o SetOpts, r string) {
			l := bridge[r]
			if o.Off {
				l.on = false
			} else {
				l.on = true
				if o.Colour != nil {
					l.hue, l.sat, l.light = rgbToHSL(*o.Colour)
				}
				if o.Brightness > 0 {
					l.brightness = o.Brightness
				}
			}
			bridge[r] = l
		}
		// The recorder is the sender's queue; the simulated bridge takes the
		// oldest edit when the test says so.
		startSend := func() { sendNow(e) }
		finishSend := func(ok bool) {
			r := rec(e)
			if len(r.edits) == 0 {
				return
			}
			ed := r.edits[0]
			r.edits = r.edits[1:]
			o, carried := toSet(ed.want)
			var err error
			if ok {
				apply(o, ed.room)
			} else {
				err = errors.New("bridge away")
			}
			// The bridge refused (and its retry): with nothing newer for the
			// room, or the edit from before the room was left, it is gone and
			// the picker shows what the bridge has (the status line says so).
			dropped := !ok && (ed.room != e.room || ed.gen < sessionGen || e.editGen == ed.gen)
			e.handle(sentMsg{room: ed.room, carried: carried, gen: ed.gen, via: ed.via, err: err})
			if dropped {
				want[ed.room] = &expect{}
			}
		}
		// replyFor builds the reply to the read the state machine just asked for,
		// from the bridge as it is now, to be delivered later: a slow read.
		replyFor := func() *readMsg {
			req := rec(e).lastRead()
			l := bridge[req.room]
			r := RoomState{On: l.on, Brightness: l.brightness}
			if req.full {
				x, y := rgbToXY(hslToRGB(l.hue, l.sat, l.light))
				r.X, r.Y, r.HasXY = x, y, true
			}
			msg := readMsg{b: e.bridge, room: req.room, gen: req.gen, started: time.Now(), st: r, full: req.full}
			return &msg
		}
		startRead := func(full bool) {
			if e.readCmd(full) {
				pendingRead = replyFor()
			}
		}
		finishRead := func() {
			if pendingRead == nil {
				return
			}
			msg := *pendingRead
			pendingRead = nil
			before := e.want
			e.handle(msg)
			if before != e.want {
				// The one change a read may make: colour and brightness
				// waiting for the next On are moot once it finds the lights
				// on without them (an Off that failed, or another controller).
				moot := !before.power && (before.colour || before.bright) && e.observed.on && e.want.empty()
				if !moot {
					t.Fatalf("seed %d: a read changed want from %+v to %+v", seed, before, e.want)
				}
				want[e.room].colour, want[e.room].bright = nil, nil
			}
			if e.readInFlight { // a follow-up read started
				pendingRead = replyFor()
			}
		}

		for step := 0; step < 40; step++ {
			r := e.room
			k := rng.Intn(12)
			switch {
			case k < 2:
				h, s, l := float64(rng.Intn(360)), 1.0, 0.5
				e.setHsl(h, s, l)
				want[r].colour = &lights{hue: h, sat: s, light: l}
				on := true
				want[r].on = &on
			case k < 4:
				b := 1 + rng.Intn(100)
				e.setBrightness(b)
				want[r].bright = &b
				on := true
				want[r].on = &on
			case k < 5:
				on := rng.Intn(2) == 0
				e.setPower(on)
				want[r].on = &on
			case k < 7:
				startSend()
			case k < 9:
				finishSend(rng.Intn(4) != 0)
			case k < 10:
				startRead(rng.Intn(3) == 0)
			case k < 11:
				finishRead()
			default:
				// Rooms are left at any time: unsent edits go with the switch,
				// but colour and brightness waiting behind an Off are forgotten,
				// as the display will show the bridge's state on return.
				if next := rooms[rng.Intn(len(rooms))]; next != e.room {
					if w := e.want; (w.colour || w.bright) && (!w.power || !w.on) {
						want[r].colour, want[r].bright = nil, nil
					}
					e.switchRoom(next)
					sessionGen = e.editGen
					startRead(true)
				}
			}
			e.confirmedAt = time.Time{} // the simulated bridge has no lag
			check(fmt.Sprintf("step %d", step))
			if os.Getenv("TRACE_SEED") == fmt.Sprint(seed) {
				t.Logf("step %2d k=%2d room=%s want=%+v obs=%+v queue=%d gen=%d pushed=%d bridgeK=%+v expK=%v", step, k, e.room, e.want, e.observed, queued(e), e.editGen, e.pushedGen, bridge["Kitchen"], want["Kitchen"].bright)
			}
		}
		// Flush: send and confirm until nothing is pending, then read.
		for i := 0; i < 100 && (e.unsent() || queued(e) > 0); i++ {
			startSend()
			finishSend(true)
		}
		if e.unsent() || queued(e) > 0 {
			t.Fatalf("seed %d: could not flush: want=%+v", seed, e.want)
		}
		pendingRead = nil
		e.readInFlight = false
		e.confirmedAt = time.Time{} // long settled
		startRead(true)
		finishRead()
		check("flushed")
		for _, r := range rooms {
			x, l := want[r], bridge[r]
			if x.on != nil && l.on != *x.on {
				t.Fatalf("seed %d: room %s power: bridge %v, last edit %v", seed, r, l.on, *x.on)
			}
			if x.on != nil && !*x.on {
				continue // colour and brightness wait for the next On
			}
			if x.bright != nil && l.brightness != *x.bright {
				t.Fatalf("seed %d: room %s brightness: bridge %d, last edit %d", seed, r, l.brightness, *x.bright)
			}
			if x.colour != nil && math.Abs(l.hue-x.colour.hue) > 1.5 {
				t.Fatalf("seed %d: room %s hue: bridge %.0f, last edit %.0f", seed, r, l.hue, x.colour.hue)
			}
		}
		// The colour comes back through the bridge's xy gamut, so compare
		// with what a read of the bridge's colour yields. The picker keeps
		// its exact value when the reading is only that round trip, so
		// either matches.
		l := bridge[e.room]
		rt := roundTrip(l)
		if e.on != l.on || (l.on && (e.brightness != l.brightness || (math.Abs(e.hue-l.hue) > 1.5 && math.Abs(e.hue-rt.hue) > 1.5))) {
			t.Fatalf("seed %d: after flush the picker shows %+v but the bridge has %+v", seed, shown(e), l)
		}
	}
}

func TestFailedSendRevertsSelection(t *testing.T) {
	b := 50
	e := fresh()
	e.presets = []*Preset{{H: 30, S: 0.2, L: 0.9}, {Key: "a", H: 200, S: 1, L: 0.5, B: &b}}
	e.applyPreset(1)
	if e.selected() != 1 {
		t.Fatalf("setup: selected=%d", e.selected())
	}
	sendNow(e)
	failed(e)
	if e.selected() == 1 || math.Round(e.hue) != 30 {
		t.Fatalf("failed preset still selected: selected=%d hue=%.0f", e.selected(), e.hue)
	}
}

func TestOnlyEditsStartTheDebounce(t *testing.T) {
	// The first edit starts the debounce; more edits inside it ride along
	// rather than restarting it, and the one that runs out hands them all
	// over at once.
	e := fresh()
	e.setHsl(200, 1, 0.5)
	e.setBrightness(40)
	if n := len(rec(e).timers); n != 1 {
		t.Fatalf("two edits set %d timers, want one debounce", n)
	}
	rec(e).fire(e)
	if queued(e) != 1 || !last(e).colour || last(e).brightness != 40 {
		t.Fatalf("the debounce should hand both edits over as one: %+v", last(e))
	}
	e.setBrightness(60)
	if n := len(rec(e).timers); n != 1 {
		t.Fatalf("a newer edit should start the debounce again: %d timers", n)
	}
}

func TestPresetKeyTurnsLightsOn(t *testing.T) {
	e := fresh()
	e.wantFull = false
	e.presets = []*Preset{{H: 30, S: 0.2, L: 0.9}, {Key: "a", H: 200, S: 1, L: 0.5}}
	e.pressKey("a")
	e.edit(func() { e.setPower(false) })
	if e.on || e.selected() != 1 {
		t.Fatalf("setup: on=%v selected=%d", e.on, e.selected())
	}
	e.pressKey("a")
	if !e.on || !e.want.on || math.Round(e.hue) != 200 {
		t.Fatalf("the selected preset's key should turn the lights on: on=%v want=%+v", e.on, e.want)
	}
	// With the lights on it stays a no-op, so nothing is recorded or sent.
	gen := e.editGen
	e.pressKey("a")
	if e.editGen != gen {
		t.Fatal("re-pressing the showing preset should not edit")
	}
}

func TestWaitingColourIsDroppedWhenLightsAreOnWithoutIt(t *testing.T) {
	// A colour picked and then Off: the Off fails, the lights are still on
	// with the old colour, and the picker shows that rather than a colour
	// that will not be sent.
	e := fresh()
	e.wantFull = false
	e.setHsl(200, 1, 0.5)
	e.setPower(false)
	sendNow(e)
	failed(e)
	if !e.want.empty() || math.Round(e.hue) != 30 || !e.on {
		t.Fatalf("after failed Off: want=%+v hue=%.0f on=%v", e.want, e.hue, e.on)
	}
	// Off succeeds, the colour waits; a read then finds the lights on
	// (another controller): the waiting colour is dropped too.
	e = fresh()
	e.wantFull = false
	e.setHsl(200, 1, 0.5)
	e.setPower(false)
	sendNow(e)
	ok(e)
	if !e.want.colour || e.on {
		t.Fatalf("after Off: want=%+v on=%v", e.want, e.on)
	}
	e.confirmedAt = time.Time{}
	e.readCmd(false)
	e.handle(reading(e, RoomState{On: true, Brightness: 100}, false))
	if e.want.colour || !e.on || math.Round(e.hue) != 30 {
		t.Fatalf("after lights found on: want=%+v on=%v hue=%.0f", e.want, e.on, e.hue)
	}
}

func TestRoomBounceKeepsSettleWindow(t *testing.T) {
	// Basement edit confirmed, bounce to Kitchen and back inside the settle
	// time: the first Basement reading may still be the pre-send colour and
	// must be dropped, as it would be without the bounce.
	e := fresh()
	e.wantFull = false
	e.setHsl(200, 1, 0.5)
	sendNow(e)
	ok(e)
	e.switchRoom("Kitchen")
	e.switchRoom("Basement")
	e.readCmd(true)
	e.handle(reading(e, warmWhite, true))
	if math.Round(e.hue) != 200 || !e.wantFull {
		t.Fatalf("stale reading applied after a room bounce: hue=%.0f wantFull=%v", e.hue, e.wantFull)
	}
}

func TestRoomSwitchSendsPendingEdits(t *testing.T) {
	e := fresh()
	e.wantFull = false
	e.setHsl(200, 1, 0.5) // inside the debounce
	e.setRoom("Kitchen")
	if ed := rec(e).edits; len(ed) != 1 || ed[0].room != "Basement" || !ed[0].want.colour || e.room != "Kitchen" {
		t.Fatalf("pending edit not sent to the room it was made in: edits=%+v room=%q", ed, e.room)
	}
	if !e.readInFlight || !rec(e).lastRead().full || len(e.undoStack) != 1 {
		t.Fatalf("room change should read the new room and be one undo step: inFlight=%v undo=%d", e.readInFlight, len(e.undoStack))
	}
}

func TestASlideIsItsOwnUndoStep(t *testing.T) {
	e := fresh()
	e.wantFull = false
	e.observed.brightness = 60
	e.show()
	e.slide(func() { e.setBrightness(61) }) // step still settling
	e.presets = []*Preset{{H: 30, S: 0.2, L: 0.9}, {Key: "a", H: 200, S: 1, L: 0.5}}
	e.pressKey("a")
	e.undo()
	if e.brightness != 61 || math.Round(e.hue) != 30 {
		t.Fatalf("undo should revert only the preset: brightness=%d hue=%.0f", e.brightness, e.hue)
	}
}

func TestSlidesSettleIntoOneStep(t *testing.T) {
	e := fresh()
	e.wantFull = false
	e.statePath = t.TempDir() + "/p.json"
	e.slide(func() { e.setBrightness(61) })
	e.slide(func() { e.setBrightness(62) })
	e.slide(func() { e.setBrightness(63) })
	if len(e.undoStack) != 0 {
		t.Fatal("a step closed while still nudging")
	}
	rec(e).fire(e) // every settle timer; only the last one counts
	if len(e.undoStack) != 1 || *e.undoStack[0].Brightness != 100 {
		t.Fatalf("three slides should settle into one step: %d", len(e.undoStack))
	}
	e.slide(func() { e.setBrightness(70) })
	rec(e).fire(e)
	if len(e.undoStack) != 2 {
		t.Fatalf("a slide after settling is a new step: %d", len(e.undoStack))
	}
	// A drag is bracketed: it stays one step however long it pauses.
	e.apply(Command{Cmd: cmdBegin})
	e.apply(Command{Cmd: cmdBrightness, Brightness: 10})
	e.apply(Command{Cmd: cmdBrightness, Brightness: 20})
	rec(e).fire(e) // the debounce only; no settle timers were set
	if len(e.undoStack) != 2 {
		t.Fatalf("a held step closed early: %d", len(e.undoStack))
	}
	e.apply(Command{Cmd: cmdEnd})
	if len(e.undoStack) != 3 || *e.undoStack[2].Brightness != 70 {
		t.Fatalf("end should close the drag as one step: %d", len(e.undoStack))
	}
}

func TestMoveReportsWhereThePresetLanded(t *testing.T) {
	e := fresh()
	e.wantFull = false
	ps := make([]*Preset, 18)
	ps[7] = &Preset{H: 100, S: 1, L: 0.5}
	ps[12] = &Preset{H: 200, S: 1, L: 0.5}
	e.presets = normalizePresets(ps)
	// Moving slot 7 down a row empties the second row, which collapses.
	at := e.movePreset(7, 13)
	if at < 0 || e.presets[at] == nil || e.presets[at].H != 100 {
		t.Fatalf("moved preset not found: at=%d of %d", at, len(e.presets))
	}
	if at == 13 {
		t.Fatal("the empty row should have collapsed")
	}
}

func TestStoreSelectsStoredSlot(t *testing.T) {
	e := fresh()
	e.wantFull = false
	e.presets = normalizePresets([]*Preset{nil, {H: 30, S: 0.2, L: 0.9, B: intp(100)}, nil, nil})
	if e.selected() != 1 {
		t.Fatalf("setup: selected=%d", e.selected())
	}
	e.storePreset(3)
	if e.selected() != 3 {
		t.Fatalf("stored slot not selected: %d", e.selected())
	}
	// Applying the selected, showing preset records nothing.
	n := len(e.undoStack)
	e.applyPreset(3)
	if len(e.undoStack) != n {
		t.Fatal("re-applying the showing preset recorded a step")
	}
}

func TestSwitchingANewRoomOnLeavesThePlaceholderUnselected(t *testing.T) {
	// Entering a room and pressing On before its first read lands: the
	// colour shown is still the old room's, so a preset matching it is not
	// selected, and applying that preset does apply it.
	e := fresh()
	e.observed = lights{hue: 200, sat: 1, light: 0.5, brightness: 100, on: false}
	e.show()
	e.presets = []*Preset{{H: 30, S: 0.2, L: 0.9}, {Key: "k", H: 200, S: 1, L: 0.5}}
	e.switchRoom("Kitchen")
	e.presets = []*Preset{{H: 30, S: 0.2, L: 0.9}, {Key: "k", H: 200, S: 1, L: 0.5}}
	e.edit(func() { e.setPower(true) })
	if e.selected() != -1 {
		t.Fatalf("on alone does not make the placeholder a preset: selected=%d", e.selected())
	}
	e.applyPreset(1)
	if !e.want.colour || e.selected() != 1 {
		t.Fatalf("the preset should apply: want=%+v selected=%d", e.want, e.selected())
	}
}

func TestSelectionAfterEnteringRoomWithSameLights(t *testing.T) {
	e := fresh()
	e.observed = lights{hue: 200, sat: 1, light: 0.5, brightness: 100, on: true}
	e.show()
	e.presets = []*Preset{{H: 30, S: 0.2, L: 0.9}, {Key: "k", H: 200, S: 1, L: 0.5}}
	e.switchRoom("Kitchen")
	e.presets = []*Preset{{H: 30, S: 0.2, L: 0.9}, {Key: "k", H: 200, S: 1, L: 0.5}}
	if e.selected() != -1 {
		t.Fatalf("the placeholder is nobody's preset: selected=%d", e.selected())
	}
	e.readCmd(true)
	x, y := rgbToXY(hslToRGB(200, 1, 0.5))
	e.handle(reading(e, RoomState{On: true, Brightness: 100, X: x, Y: y, HasXY: true}, true))
	if e.selected() != 1 {
		t.Fatalf("matching preset not selected after room entry: %d", e.selected())
	}
}

func TestFullReadRoundTripDoesNotDrift(t *testing.T) {
	e := fresh()
	e.setHsl(8, 1, 0.5)
	sendNow(e)
	ok(e)
	e.confirmedAt = time.Time{}
	e.readCmd(true)
	x, y := rgbToXY(hslToRGB(8, 1, 0.5))
	e.handle(reading(e, RoomState{On: true, Brightness: 100, X: x, Y: y, HasXY: true}, true))
	if e.hue != 8 {
		t.Fatalf("the bridge's round trip moved the slider: hue=%.1f", e.hue)
	}
}

func TestRoomSwitchDuringSendKeepsNewerEdit(t *testing.T) {
	e := fresh()
	e.wantFull = false
	e.setBrightness(30)
	sendNow(e)
	e.setBrightness(60) // newer, still inside the debounce
	e.switchRoom("Kitchen")
	if ed := rec(e).edits; len(ed) != 2 || ed[1].room != "Basement" || ed[1].want.brightness != 60 {
		t.Fatalf("newer edit not handed over for the room left: %+v", ed)
	}
	// Basement's confirmations do not touch Kitchen.
	e.setBrightness(80)
	before := e.observed
	ok(e)
	ok(e)
	if e.want.brightness != 80 || e.observed != before || e.pending != 0 {
		t.Fatalf("Basement's confirmation landed in Kitchen: want=%+v observed=%+v", e.want, e.observed)
	}
}

func TestDepartingEditsKeepTheirRoomAndMode(t *testing.T) {
	e := fresh()
	e.wantFull = false
	e.presets = normalizePresets([]*Preset{{H: 30, S: 0.2, L: 0.9}, {Key: "a", H: 200, S: 1, L: 0.5}})
	e.applyPreset(0) // the default preset: a colour temperature
	e.switchRoom("Kitchen")
	e.setBrightness(70)
	e.switchRoom("Dining")
	ed := rec(e).edits
	if len(ed) != 2 || ed[0].room != "Basement" || !ed[0].want.white || ed[1].room != "Kitchen" || ed[1].want.brightness != 70 {
		t.Fatalf("departures handed over as %+v", ed)
	}
	if o, _ := toSet(ed[0].want); o.Mirek != defaultMirek || o.Colour != nil {
		t.Fatalf("departing default preset would be sent as %+v, want mirek %d", o, defaultMirek)
	}
}

func TestDefaultWhiteSurvivesABrightnessEdit(t *testing.T) {
	e := fresh()
	e.wantFull = false
	e.presets = normalizePresets([]*Preset{{H: 30, S: 0.2, L: 0.9, B: intp(100)}, {Key: "a", H: 200, S: 1, L: 0.5}})
	e.applyPreset(0)    // default preset, inside the debounce
	e.setBrightness(40) // no longer matches the preset's 100%
	if e.selected() == 0 {
		t.Fatal("setup: the brightness edit should deselect the preset")
	}
	sendNow(e)
	if lastOpts(e).Mirek != defaultMirek || lastOpts(e).Colour != nil {
		t.Fatalf("default preset sent as %+v, want mirek %d", lastOpts(e), defaultMirek)
	}
	// A colour of the user's own is xy again.
	e.setHsl(200, 1, 0.5)
	ok(e)
	sendNow(e)
	if lastOpts(e).Colour == nil || lastOpts(e).Mirek != 0 {
		t.Fatalf("own colour sent as %+v", lastOpts(e))
	}
}

func TestUndoRestoresDefaultWhite(t *testing.T) {
	e := fresh()
	e.wantFull = false
	e.presets = normalizePresets([]*Preset{{H: 30, S: 0.2, L: 0.9, B: intp(100)}, {Key: "a", H: 200, S: 1, L: 0.5}})
	e.applyPreset(0)
	sendNow(e)
	ok(e)
	if !e.white {
		t.Fatal("confirmed default preset should show as white")
	}
	e.pressKey("a") // another colour
	sendNow(e)
	ok(e)
	e.undo()
	sendNow(e)
	if lastOpts(e).Mirek != defaultMirek || lastOpts(e).Colour != nil {
		t.Fatalf("undo sent the default as %+v, want mirek %d", lastOpts(e), defaultMirek)
	}
	// Off then undo: the deferred colour keeps its mode too.
	ok(e)
	e.edit(func() { e.setPower(false) })
	sendNow(e)
	ok(e)
	e.undo()
	sendNow(e)
	if lastOpts(e).Mirek != defaultMirek || lastOpts(e).Off {
		t.Fatalf("undo of Off sent %+v, want on with mirek %d", lastOpts(e), defaultMirek)
	}
}

func TestReadOfDefaultTemperatureShowsTheDefaultExactly(t *testing.T) {
	e := fresh()
	e.observed = lights{hue: 200, sat: 1, light: 0.5, brightness: 40, on: true}
	e.show()
	e.readCmd(true)
	// The bridge renders 366 mirek as an xy that is near, not at, the preset.
	e.handle(reading(e, RoomState{On: true, Brightness: 40, X: 0.4572, Y: 0.4099, HasXY: true, Mirek: 366}, true))
	d := e.presetAt(0)
	if e.hue != d.H || e.sat != d.S || e.light != d.L || !e.white {
		t.Fatalf("default temperature read shows %.2f/%.2f/%.2f white=%v, want the default preset", e.hue, e.sat, e.light, e.white)
	}
	// Undo later sends it back as the temperature, brightness and all.
	e.edit(func() { e.setHsl(120, 1, 0.5) })
	sendNow(e)
	ok(e)
	e.undo()
	sendNow(e)
	if lastOpts(e).Mirek != defaultMirek || lastOpts(e).Colour != nil {
		t.Fatalf("undo sent %+v, want mirek %d", lastOpts(e), defaultMirek)
	}
	// An xy colour read afterwards ends the white mode.
	ok(e)
	e.confirmedAt = time.Time{}
	e.readCmd(true)
	x, y := rgbToXY(hslToRGB(120, 1, 0.5))
	e.handle(reading(e, RoomState{On: true, Brightness: 40, X: x, Y: y, HasXY: true}, true))
	if e.white {
		t.Fatal("an xy reading should end the white mode")
	}
}

func TestFirstReadOfARoomReplacesThePlaceholder(t *testing.T) {
	// On entering a room the old room's colour is shown until the read
	// lands; a reading near its round trip is still this room's colour.
	e := fresh()
	e.observed = lights{hue: 106, sat: 1, light: 0.5, brightness: 38, on: true}
	e.show()
	e.switchRoom("Kitchen")
	e.readCmd(true)
	x, y := rgbToXY(hslToRGB(104, 1, 0.5))
	e.handle(reading(e, RoomState{On: true, Brightness: 38, X: x, Y: y, HasXY: true}, true))
	if math.Abs(e.hue-roundTrip(lights{hue: 104, sat: 1, light: 0.5}).hue) > 0.01 {
		t.Fatalf("placeholder kept: hue=%.1f", e.hue)
	}
}

func TestNoBridgeEditsConfirmThemselves(t *testing.T) {
	e := fresh()
	e.bridge = nil // configuration present but unusable; the picker still works locally
	e.setBrightness(40)
	sendNow(e)
	if queued(e) != 0 || !e.want.empty() || e.observed.brightness != 40 || e.pending != 0 {
		t.Fatalf("edit without a bridge: queued=%d want=%+v observed=%+v", queued(e), e.want, e.observed)
	}
}

func TestRoomsOwnPresets(t *testing.T) {
	e := fresh()
	e.bridge = nil
	e.statePath = t.TempDir() + "/p.json"
	e.observed = lights{hue: 200, sat: 1, light: 0.5, brightness: 60, on: true}
	e.show()
	e.presets = normalizePresets(nil)
	e.storePreset(1)
	e.assignKey(1, "k")
	e.setRoom("Kitchen")
	if e.room != "Kitchen" || e.presets[1] != nil || len(e.undoStack) != 3 {
		t.Fatalf("switch: room %q slot1 %v undo %d", e.room, e.presets[1], len(e.undoStack))
	}
	e.storePreset(2)
	st, err := loadStateFile(e.statePath)
	if err != nil || st.Room != "Kitchen" || st.Rooms["Kitchen"].Presets[2] == nil || st.Rooms["Basement"].Presets[1].Key != "k" || st.Rooms["Basement"].Presets[2] != nil {
		t.Fatalf("file: %v %+v", err, st.Rooms)
	}
	e.undo() // Kitchen slot 2
	e.undo() // back to Basement
	if e.room != "Basement" || e.presets[1] == nil || e.presets[1].Key != "k" || e.byRoom["Kitchen"].Presets[2] != nil {
		t.Fatalf("undo room: room %q slot1 %+v kitchen %+v", e.room, e.presets[1], e.byRoom["Kitchen"].Presets)
	}
	e.redo()
	if e.room != "Kitchen" || e.presets[1] != nil {
		t.Fatalf("redo room: %q %+v", e.room, e.presets[1])
	}
}

func TestNewMachineTakesTheRoomAndCanStayUnpaired(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", "")
	dir := t.TempDir()
	if err := saveStateFile(dir+"/p.json", StateFile{Room: "Kitchen", Rooms: map[string]RoomPresets{
		"Kitchen": {Presets: normalizePresets([]*Preset{nil, {H: 10, S: 1, L: 0.5}})},
		"Attic":   {Presets: normalizePresets([]*Preset{nil, nil, {H: 20, S: 1, L: 0.5}})},
	}}); err != nil {
		t.Fatal(err)
	}
	// -room enters that room before the room list is seeded, so the list
	// names the room shown until the bridge answers.
	e := newMachine(&recorder{}, dir+"/p.json", "Attic", false)
	if e.room != "Attic" || len(e.rooms) != 1 || e.rooms[0] != "Attic" || e.presets[2] == nil || e.presets[2].H != 20 {
		t.Fatalf("-room Attic: room=%q rooms=%v presets=%+v", e.room, e.rooms, e.presets)
	}
	// -setup leaves the bridge closed even when one is configured: no
	// reads run against the old bridge while a new one is paired.
	e = newMachine(&recorder{}, dir+"/p.json", "", true)
	if !e.unpaired || e.bridge != nil {
		t.Fatal("pairing should start unpaired")
	}
	e.start()
	if len(rec(e).reads) != 0 {
		t.Fatal("nothing should be read while pairing")
	}
}

func TestReadSaysTheRoomShownHasAnswered(t *testing.T) {
	e := fresh()
	e.rooms = []string{"Basement", "Kitchen"}
	e.start()
	if e.state().Read {
		t.Fatal("a visit starts before its reading")
	}
	e.handle(reading(e, RoomState{On: true, Brightness: 40}, true))
	if !e.state().Read {
		t.Fatal("the reading landed")
	}
	// Another room: what is shown is the old room's placeholder until the
	// new room answers, and read says so.
	e.apply(Command{Cmd: cmdRoom, Room: "Kitchen"})
	if e.state().Read {
		t.Fatal("a room just entered has not answered")
	}
	e.handle(reading(e, RoomState{On: true, Brightness: 10}, true))
	if st := e.state(); !st.Read || st.Brightness != 10 {
		t.Fatalf("the new room's reading: %+v", st)
	}
	// Undo back to the first room: the same wait.
	e.apply(Command{Cmd: cmdUndo})
	if e.state().Read {
		t.Fatal("the room undone into has not answered")
	}
	// A reading a send overtook is discarded, and does not count as an
	// answer; a failed one does, so a knob can report the bridge.
	stale := reading(e, RoomState{On: true, Brightness: 40}, true)
	stale.gen = e.writeGen - 1
	e.handle(stale)
	if e.state().Read {
		t.Fatal("a discarded reading is not an answer")
	}
	e.handle(readMsg{b: e.bridge, room: e.room, gen: e.writeGen, err: errors.New("down"), full: true})
	if st := e.state(); !st.Read || !st.Unreachable {
		t.Fatalf("a failed reading answers: %+v", st)
	}
}

func TestStartReadsWithoutSayingReading(t *testing.T) {
	// At startup the header shows the readout from the file while the
	// first read is out; only a refresh after pairing says "reading".
	e := fresh()
	e.wantFull = true
	e.start()
	if !e.readInFlight || e.reading || rec(e).roomLists != 1 || !rec(e).lastRead().full {
		t.Fatalf("start: inFlight=%v reading=%v rooms=%d", e.readInFlight, e.reading, rec(e).roomLists)
	}
	if e.readCmd(true) {
		t.Fatal("second read started while the first is in flight")
	}
}

func TestQuitSendsPendingEdit(t *testing.T) {
	e := fresh()
	e.wantFull = false
	e.setBrightness(40)
	e.quit()
	if e.pending != 1 || last(e).brightness != 40 {
		t.Fatalf("quit should hand over what the debounce held: pending=%d last=%+v", e.pending, last(e))
	}
	ok(e)
	if e.pending != 0 || e.state().Pending {
		t.Fatal("the confirmation should leave nothing pending")
	}
}

func TestQuitWaitsForOutstandingSends(t *testing.T) {
	e := fresh()
	e.wantFull = false
	e.setBrightness(30)
	sendNow(e)
	e.setBrightness(60)
	e.quit()
	if e.pending != 2 || queued(e) != 2 {
		t.Fatalf("quit should hand the newer edit over too: pending=%d queued=%d", e.pending, queued(e))
	}
	ok(e)
	if e.pending != 1 || !e.state().Pending {
		t.Fatal("one still out")
	}
	ok(e)
	if e.pending != 0 || e.state().Pending {
		t.Fatal("all confirmed")
	}
}

func TestAPresetAppliedBeforeTheFirstReadStaysSelected(t *testing.T) {
	// The room shows a placeholder while its first read is out; a preset
	// applied or stored then is selected through the send and until the
	// read lands, as it was before the split.
	e := fresh()
	e.wantFull = true
	e.placeholder = true
	e.presets = normalizePresets([]*Preset{nil, {H: 100, S: 1, L: 0.5, B: intp(40)}})
	e.start()
	e.applyPreset(1)
	rec(e).fire(e) // debounce and settle
	if e.selected() != 1 {
		t.Fatalf("applied: selected=%d", e.selected())
	}
	ok(e)
	if e.selected() != 1 || !e.placeholder {
		t.Fatalf("confirmed, read still out: selected=%d placeholder=%v", e.selected(), e.placeholder)
	}
	e = fresh()
	e.placeholder = true
	e.presets = normalizePresets(nil)
	e.statePath = t.TempDir() + "/p.json"
	e.storePreset(2)
	if e.selected() != 2 {
		t.Fatalf("stored: selected=%d", e.selected())
	}
	// The default preset (slot 0) too.
	e = fresh()
	e.wantFull = true
	e.placeholder = true
	e.presets = normalizePresets(nil)
	e.start()
	e.applyPreset(0)
	rec(e).fire(e)
	ok(e)
	if e.selected() != 0 {
		t.Fatalf("default applied before the read: selected=%d", e.selected())
	}
}

func TestSaveStateWritesWhatIsInMemory(t *testing.T) {
	// The machine is the file's only writer: a save replaces the file with
	// every room it knows, nothing is read back first.
	dir := t.TempDir()
	e := fresh()
	e.statePath = dir + "/p.json"
	e.byRoom = map[string]RoomPresets{"Attic": {Presets: normalizePresets([]*Preset{nil, {H: 20, S: 1, L: 0.5}})}}
	e.presets = normalizePresets([]*Preset{nil, nil, {H: 99, S: 1, L: 0.5}})
	e.saveState()
	back, err := loadStateFile(e.statePath)
	if err != nil || back.Room != "Basement" || back.Rooms["Attic"].Presets[1].H != 20 || back.Rooms["Basement"].Presets[2].H != 99 {
		t.Fatalf("saved: %v %+v", err, back)
	}
}

func TestIdleStopsReadsAndRetries(t *testing.T) {
	// The last picker went while a full read was failing: the retry it
	// scheduled must not read, nor may a poll, until a picker starts again.
	e := fresh()
	e.readCmd(true)
	e.handle(readMsg{b: e.bridge, room: e.room, gen: e.writeGen, err: errors.New("down"), full: true})
	if len(rec(e).timers) == 0 {
		t.Fatal("a failed full read schedules a retry")
	}
	e.idle()
	before := len(rec(e).reads)
	e.handle(rereadMsg(e.readRetry))
	e.poll(true)
	if len(rec(e).reads) != before {
		t.Fatalf("idle should stop reads: %d -> %d", before, len(rec(e).reads))
	}
	e.start()
	if len(rec(e).reads) != before+1 {
		t.Fatal("start should read again")
	}
}

func TestAReadOfAReplacedBridgeIsIgnored(t *testing.T) {
	// Pairing replaced the bridge while a read of the old one was out: its
	// answer is not this bridge's, and the new bridge is read in full.
	e := fresh()
	old := e.bridge
	e.readCmd(true)
	e.useBridge(&Bridge{}, nil)
	e.handle(readMsg{b: old, room: e.room, gen: e.writeGen, started: time.Now(), st: RoomState{On: true, Brightness: 7}, full: true})
	if e.brightness == 7 || !e.wantFull {
		t.Fatalf("the old bridge's read should be ignored: brightness=%d wantFull=%v", e.brightness, e.wantFull)
	}
	if !e.readCmd(true) || rec(e).lastRead().full != true {
		t.Fatal("the new bridge should be read in full")
	}
}

func TestARoomListOfAReplacedBridgeIsIgnored(t *testing.T) {
	e := fresh()
	e.rooms = []string{"Basement"}
	old := e.bridge
	e.useBridge(&Bridge{}, nil)
	e.handle(roomsMsg{b: e.bridge, names: []string{"Basement", "Loft"}})
	e.handle(roomsMsg{b: old, names: []string{"Shed"}}) // the old bridge answering late
	if len(e.rooms) != 2 || e.rooms[1] != "Loft" {
		t.Fatalf("the old bridge's rooms should be ignored: %v", e.rooms)
	}
}

func TestASendToAReplacedBridgeConfirmsNothing(t *testing.T) {
	// An edit went to the old bridge; pairing replaced it before the
	// answer came. The new bridge has none of it: observed stays, the edit
	// is dropped, and the answer is not a confirmation.
	e := fresh()
	e.setBrightness(40)
	sendNow(e)
	ed := rec(e).edits[len(rec(e).edits)-1]
	gen := e.writeGen
	e.useBridge(&Bridge{}, nil)
	e.handle(sentMsg{room: ed.room, carried: ed.want, gen: ed.gen, via: ed.via})
	if e.observed.brightness == 40 || e.writeGen != gen || e.pending != 0 || !e.want.empty() {
		t.Fatalf("old bridge's answer: observed=%d writeGen=%d pending=%d want=%+v", e.observed.brightness, e.writeGen, e.pending, e.want)
	}
}

func TestPairingFindsABridgeAndWaitsForTheButton(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", "")
	e := fresh()
	e.bridge, e.unpaired = nil, true
	e.apply(Command{Cmd: cmdPair})
	if e.pairing.phase != pairDiscovering || len(rec(e).discovers) != 1 {
		t.Fatalf("pair should look for a bridge: %+v", e.pairing)
	}
	e.handle(discoverMsg{seq: e.pairing.seq - 1, ip: "10.0.0.1"}) // an earlier run's answer
	if e.pairing.phase != pairDiscovering {
		t.Fatal("another run's answer should be ignored")
	}
	e.handle(discoverMsg{seq: e.pairing.seq, ip: "10.0.0.9"})
	if e.pairing.phase != pairButton || e.pairing.ip != "10.0.0.9" || len(rec(e).pairs) != 1 {
		t.Fatalf("a bridge found is asked for a key: %+v pairs=%v", e.pairing, rec(e).pairs)
	}
	e.handle(pairMsg{seq: e.pairing.seq, retry: true, err: errors.New("link button not pressed")}) // as the bridge answers
	if len(rec(e).timers) != 1 || e.state().PairWait != pairAttempts-1 {
		t.Fatalf("a retry waits a second: timers=%d wait=%d", len(rec(e).timers), e.state().PairWait)
	}
	rec(e).fire(e)
	if len(rec(e).pairs) != 2 {
		t.Fatal("the bridge is asked again")
	}
	e.handle(pairMsg{seq: e.pairing.seq, key: "k"})
	if e.pairing.phase != "" || e.unpaired || e.bridge == nil || !strings.Contains(e.pairing.note, "saved in") {
		t.Fatalf("the key pairs: %+v unpaired=%v bridge=%v", e.pairing, e.unpaired, e.bridge != nil)
	}
	if _, key, err := loadOpenHueConfig(); err != nil || key != "k" {
		t.Fatalf("configuration: %v %q", err, key)
	}
	// A picker is listening, so the new bridge is read at once.
	if !e.reading || rec(e).roomLists != 1 || len(rec(e).reads) != 1 {
		t.Fatalf("after pairing: reading=%v rooms=%d reads=%d", e.reading, rec(e).roomLists, len(rec(e).reads))
	}
	st := e.state()
	if st.Bridge != bridgeOK || st.Pairing != "" || !strings.Contains(st.PairNote, "Paired") {
		t.Fatalf("state after pairing: %+v", st)
	}
}

func TestPairingGivesUpWhenTheButtonIsNotPressed(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", "")
	e := fresh()
	e.bridge, e.unpaired = nil, true
	e.apply(Command{Cmd: cmdPair, Bridge: " 10.0.0.9 "})
	if e.pairing.phase != pairButton || e.pairing.ip != "10.0.0.9" || len(rec(e).discovers) != 0 {
		t.Fatalf("an address skips discovery: %+v", e.pairing)
	}
	for i := 0; i < pairAttempts; i++ {
		e.handle(pairMsg{seq: e.pairing.seq, retry: true, err: errors.New("link button not pressed")})
	}
	if e.pairing.phase != pairFailed || !strings.Contains(e.pairing.note, "button") {
		t.Fatalf("should give up: %+v", e.pairing)
	}
	e.handle(pairMsg{seq: e.pairing.seq, key: "late"})
	if e.bridge != nil {
		t.Fatal("a key after giving up is ignored")
	}
}

func TestPairingFailsWhenNoBridgeAnswersOrRefuses(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", "")
	e := fresh()
	e.bridge, e.unpaired = nil, true
	e.apply(Command{Cmd: cmdPair})
	e.handle(discoverMsg{seq: e.pairing.seq, err: errors.New("timeout")})
	if e.pairing.phase != pairFailed || !strings.Contains(e.pairing.note, "address") {
		t.Fatalf("no bridge: %+v", e.pairing)
	}
	e.apply(Command{Cmd: cmdPair, Bridge: "10.0.0.9"})
	e.handle(pairMsg{seq: e.pairing.seq, err: errors.New("connection refused")})
	if e.pairing.phase != pairFailed || !strings.Contains(e.pairing.note, "refused") {
		t.Fatalf("refused: %+v", e.pairing)
	}
}

func TestCancelledPairingIgnoresItsReplies(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", "")
	e := fresh()
	e.bridge, e.unpaired = nil, true
	e.apply(Command{Cmd: cmdPair, Bridge: "10.0.0.9"})
	run := e.pairing.seq
	e.apply(Command{Cmd: cmdPair, Cancel: true})
	if e.pairing.phase != "" || e.state().Pairing != "" {
		t.Fatalf("cancel: %+v", e.pairing)
	}
	e.handle(pairMsg{seq: run, key: "k"})
	e.handle(pairAgainMsg(run))
	if e.bridge != nil || !e.unpaired || len(rec(e).pairs) != 1 {
		t.Fatal("the cancelled run's replies should do nothing")
	}
}

// TestMain keeps every test's home in a scratch directory: pairing writes
// the OpenHue configuration, and a test must never touch the real one.
func TestMain(m *testing.M) {
	home, err := os.MkdirTemp("", "huelight-test-home")
	if err != nil {
		panic(err)
	}
	os.Setenv("HOME", home)
	os.Setenv("XDG_CONFIG_HOME", "")
	code := m.Run()
	os.RemoveAll(home)
	os.Exit(code)
}
