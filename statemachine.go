package main

import (
	"errors"
	"os"
	"sort"
	"strings"
	"time"
)

// The picker's state machine: a room's lights as the bridge last reported
// them, the edits waiting to reach it, the presets and their keys, the
// undo history and the state file. The pickers (the terminal one now, the
// shell panel later) are views of it: they send it commands and draw the
// state it reports. Nothing here knows about terminals or goroutines; I/O
// and timing go through the host.

// host is what the state machine asks of its surroundings: the program in main.go,
// a recorder in tests. Everything it asks for comes back later
// as a message to handle.
type host interface {
	push(roomEdit)                                   // hand an edit to the sender; a sentMsg follows
	read(b *Bridge, room string, full bool, gen int) // read the room; a readMsg follows
	rooms(b *Bridge)                                 // list the rooms; a roomsMsg follows
	after(d time.Duration, msg any)                  // deliver msg after d
	discover(seq int)                                // look for a bridge on the network; a discoverMsg follows
	pairTry(ip string, seq int)                      // ask the bridge for a key once; a pairMsg follows
}

type machine struct {
	h host

	bridge    *Bridge
	bridgeErr string // why there is no bridge; "" when there is one
	unpaired  bool   // no bridge because there is no OpenHue configuration yet
	statePath string
	stateBad  bool                   // the state file did not parse; back it up before the first save
	byRoom    map[string]RoomPresets // presets of the rooms not shown

	room  string
	rooms []string

	// What the pickers show: observed, with want laid over it. Edits write
	// want and reads write observed; nothing writes these directly except
	// show(), so a read can never take an edit away and an edit never has
	// to guard against a read.
	hue, sat, light float64
	white           bool // the shown colour is the default preset's temperature
	brightness      int
	on              bool

	observed lights  // the room as the bridge last reported it
	want     partial // edits the bridge has not confirmed yet

	reading     bool
	unreachable bool
	status      string

	presets    []*Preset
	defaultKey string
	undoStack  []Snapshot
	redoStack  []Snapshot
	selHint    int // the slot last applied or stored; selected() prefers it while its colour shows

	// Undo steps. A step opens with the first edit and closes on end, on
	// the settle timer after a lone slide, or when something else is done.
	editBase  *Snapshot
	held      bool // begin was sent: the step closes on end, not on the settle timer
	settleSeq int

	// Sends. An edit bumps editGen and starts the debounce; when it runs
	// out, want goes to the sender as one roomEdit stamped with editGen and
	// the state machine forgets it until the sentMsg comes back. The sender orders,
	// merges, paces and retries; nothing here tracks what it is doing.
	editGen    int  // bumped by every edit
	pushedGen  int  // editGen last handed to the sender; a sentMsg with it has confirmed all of want
	debouncing bool // the debounce is running
	pending    int  // edits handed over and not yet reported

	writeGen     int       // bumped when a send completes; a read begun before that is stale
	confirmedAt  time.Time // when the bridge last confirmed a send
	wantFull     bool      // the next read fetches the colour too
	placeholder  bool      // observed is the room left, until this room is read in full
	readInFlight bool
	listening    bool // a picker is connected: the room is read; idle stops reads until start
	read         bool // the room shown has answered a read since the visit began or the room changed
	pairing      pairing
	readRetry    int
}

type (
	debounceMsg struct{} // the debounce after an edit ran out: hand want to the sender
	settleMsg   int      // a lone slide settled: close its undo step
	rereadMsg   int      // a dropped full read is tried again once sends settle
	readMsg     struct {
		b       *Bridge // the bridge read; one since replaced is ignored
		room    string
		gen     int       // writeGen when the read began
		started time.Time // when it began
		st      RoomState
		err     error
		full    bool
	}
	discoverMsg struct {
		seq int
		ip  string
		err error
	}
	pairMsg struct {
		seq   int
		key   string
		retry bool // the link button has not been pressed yet
		err   error
	}
	pairAgainMsg int // ask the bridge again, a second after a retry
	roomsMsg     struct {
		b     *Bridge // the bridge asked; one since replaced is ignored
		names []string
		err   error
	}
)

// lights is a room's colour, brightness and power.
type lights struct {
	hue, sat, light float64
	white           bool // the colour is the default preset's temperature, not an xy colour
	brightness      int
	on              bool
}

// partial is some of a room's lights fields: the edits waiting for the
// bridge, or the ones a send carried.
type partial struct {
	colour, bright, power bool // which fields are set
	lights                     // white travels with colour
}

func (p partial) empty() bool { return !p.colour && !p.bright && !p.power }

// onto lays the set fields of p over q: a later edit over an earlier one.
func (p partial) onto(q partial) partial {
	if p.colour {
		q.colour, q.hue, q.sat, q.light, q.white = true, p.hue, p.sat, p.light, p.white
	}
	if p.bright {
		q.bright, q.brightness = true, p.brightness
	}
	if p.power {
		q.power, q.on = true, p.on
	}
	return q
}

// without clears the fields q has set.
func (p partial) without(q partial) partial {
	p.colour = p.colour && !q.colour
	p.white = p.white && p.colour
	p.bright = p.bright && !q.bright
	p.power = p.power && !q.power
	return p
}

// over lays the set fields of p over l.
func (p partial) over(l lights) lights {
	if p.colour {
		l.hue, l.sat, l.light, l.white = p.hue, p.sat, p.light, p.white
	}
	if p.bright {
		l.brightness = p.brightness
	}
	if p.power {
		l.on = p.on
	}
	return l
}

const (
	// settleAfterSend is how long after a confirmed send a read may still
	// report the state from before it; such reads are discarded.
	settleAfterSend = 1500 * time.Millisecond
	// debounce is how long after an edit the send waits for more of them.
	debounce = 120 * time.Millisecond
	// settleAfterSlide is how long after a lone slide its undo step closes.
	settleAfterSlide = 700 * time.Millisecond
	readTimeout      = 8 * time.Second
)

// newMachine loads the state file and opens the bridge. With no OpenHue
// configuration it runs unpaired: everything works but nothing reaches
// the lights, and a picker offers to pair.
// newMachine loads the state file, enters room (the file's room when
// ""), and opens the bridge; with pair set it stays unpaired, for pairing
// a new bridge while an old one is configured.
func newMachine(h host, statePath, room string, pair bool) *machine {
	e := &machine{
		h:         h,
		statePath: statePath,
		observed:  lights{hue: 30, sat: 0.2, light: 0.9, brightness: 100, on: true},
		selHint:   -1,
		wantFull:  true,
	}
	e.show()
	st, err := loadStateFile(e.statePath)
	if err != nil {
		if _, statErr := os.Stat(e.statePath); statErr == nil {
			e.stateBad = true
		}
	}
	e.applyFile(st)
	if e.room == "" {
		// No room named: take Basement, or the first room the file has.
		pick := "Basement"
		if _, ok := e.byRoom[pick]; !ok && len(e.byRoom) > 0 {
			keys := make([]string, 0, len(e.byRoom))
			for k := range e.byRoom {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			pick = keys[0]
		}
		e.room = pick
		if next, ok := e.byRoom[pick]; ok {
			delete(e.byRoom, pick)
			e.presets, e.defaultKey = normalizePresets(next.Presets), next.DefaultKey
		}
	}
	if room != "" && room != e.room {
		e.switchRoom(room)
	}
	e.rooms = []string{e.room}
	if pair {
		e.unpaired = true
	} else {
		e.connect()
	}
	return e
}

// quit records an open edit step and sends what the debounce still
// holds, so the lights match what the screen showed; pending says when
// the bridge has it all.
func (e *machine) quit() {
	e.endEdit()
	e.push()
}

// connect opens the bridge from the OpenHue configuration. It reads
// nothing: the room is read when a picker opens.
func (e *machine) connect() {
	b, err := newBridge()
	e.useBridge(b, err)
}

// useBridge takes the bridge newBridge gave, or its error. A read of the
// bridge replaced may still be out; its answer will be ignored, so it no
// longer counts as in flight.
func (e *machine) useBridge(b *Bridge, err error) {
	e.bridge, e.bridgeErr, e.unpaired = nil, "", false
	e.readInFlight = false
	switch {
	case errors.Is(err, errNoConfig):
		e.unpaired = true
		e.bridgeErr = err.Error()
	case err != nil:
		e.bridgeErr = err.Error()
		e.unreachable = true
	default:
		e.bridge = b
		e.unreachable = false
	}
}

func (e *machine) applyFile(st StateFile) {
	room := st.Room
	if room == "" {
		room = e.room
	}
	e.byRoom = map[string]RoomPresets{}
	for k, v := range st.Rooms {
		if k != room {
			e.byRoom[k] = v
		}
	}
	st.Room = room
	cur := st.current()
	e.presets = cur.Presets
	e.defaultKey = cur.DefaultKey
	e.undoStack = st.Undo
	e.redoStack = st.Redo
	if room != e.room {
		e.enterRoom(room)
	}
}

// refresh reads the room in full and lists the rooms: what a picker
// opening wants.
func (e *machine) refresh() {
	if e.bridge == nil {
		return
	}
	e.reading = true
	e.start()
}

// start lists the rooms and reads the shown one, and keeps reading (polls
// and retries) until idle.
func (e *machine) start() {
	e.listening = true
	if e.bridge == nil {
		return
	}
	e.read = false
	e.h.rooms(e.bridge)
	e.readCmd(true)
}

// idle is no picker being connected: nothing reads the bridge, retries
// included, until start. Sends on their way still complete.
func (e *machine) idle() {
	e.listening = false
}

// poll is the periodic read while a picker is open; every sixth one
// fetches the colour too, so changes made elsewhere show.
func (e *machine) poll(full bool) {
	e.readCmd(full)
}

// ---- Presets ----

func (e *machine) presetAt(i int) *Preset {
	if i == 0 {
		return &defaultPreset
	}
	if i < 0 || i >= len(e.presets) {
		return nil
	}
	return e.presets[i]
}

func (e *machine) samePreset(p *Preset, h, s, l float64) bool {
	if p == nil {
		return false
	}
	if p.B != nil && abs(float64(*p.B-e.brightness)) > 1 {
		return false
	}
	dh := abs(p.H - h)
	if 360-dh < dh {
		dh = 360 - dh
	}
	return (dh <= 1.5 || p.S < 0.02) && abs(p.S-s) <= 0.015 && abs(p.L-l) <= 0.015
}

func abs(v float64) float64 {
	if v < 0 {
		return -v
	}
	return v
}

func (e *machine) findPreset(h, s, l float64) int {
	for i := range e.presets {
		if e.samePreset(e.presetAt(i), h, s, l) {
			return i
		}
	}
	return -1
}

// selected is the slot whose preset is showing: the one last applied or
// stored while its colour and brightness still show, else the first that
// matches; -1 for none. A room just entered shows a placeholder, which
// is nobody's preset until a colour or brightness is chosen for the room
// (switching it on chooses neither) or one is applied or stored.
func (e *machine) selected() int {
	if e.selHint >= 0 && e.selHint < len(e.presets) && e.samePreset(e.presetAt(e.selHint), e.hue, e.sat, e.light) {
		return e.selHint
	}
	if e.placeholder && !e.want.colour && !e.want.bright {
		return -1
	}
	return e.findPreset(e.hue, e.sat, e.light)
}

func (e *machine) keyFor(i int) string {
	if i == 0 {
		return e.defaultKey
	}
	if p := e.presetAt(i); p != nil {
		return p.Key
	}
	return ""
}

// ---- Colour, brightness and power ----

// show derives what the pickers display: the bridge's state with the
// unconfirmed edits over it. It is the only writer of those fields.
func (e *machine) show() {
	// Colour and brightness waiting for the next On are moot once the
	// lights are on without them: an Off that failed, or something else
	// turning them on.
	if e.observed.on && !e.want.power {
		e.want.colour, e.want.white, e.want.bright = false, false, false
	}
	l := e.want.over(e.observed)
	e.hue, e.sat, e.light, e.white, e.brightness, e.on = l.hue, l.sat, l.light, l.white, l.brightness, l.on
}

// edited records that want changed, shows it, and starts the debounce
// once; more edits inside it go with it.
func (e *machine) edited() {
	e.editGen++
	e.show()
	if !e.debouncing {
		e.debouncing = true
		e.h.after(debounce, debounceMsg{})
	}
}

func (e *machine) setHsl(h, s, l float64) {
	e.want.colour, e.want.white = true, false
	e.want.hue, e.want.sat, e.want.light = wrapHue(h), clamp(s, 0, 1), clamp(l, 0, 1)
	e.want.power, e.want.on = true, true // an edit turns the lights on, and supersedes a queued Off
	e.edited()
}

func (e *machine) setBrightness(v int) {
	e.want.bright = true
	e.want.brightness = int(clamp(float64(v), 1, 100))
	e.want.power, e.want.on = true, true
	e.edited()
}

// setPower turns the lights on or off. Colour and brightness edits stay
// in want while off: they are shown, and sent with the next On.
func (e *machine) setPower(on bool) {
	e.want.power, e.want.on = true, on
	e.edited()
}

// ---- History ----

func (e *machine) snapshot() Snapshot {
	ps := make([]*Preset, len(e.presets))
	for i, p := range e.presets {
		ps[i] = p.clone()
	}
	dk, h, s, l, b, on := e.defaultKey, e.hue, e.sat, e.light, e.brightness, e.on
	return Snapshot{Room: e.room, Presets: ps, DefaultKey: &dk, H: &h, S: &s, L: &l, White: e.white, Brightness: &b, On: &on}
}

func (e *machine) beginEdit() {
	if e.editBase == nil {
		snap := e.snapshot()
		e.editBase = &snap
	}
}

func (e *machine) endEdit() {
	if e.editBase == nil {
		return
	}
	before := *e.editBase
	e.editBase = nil
	if before.equal(e.snapshot()) {
		return
	}
	e.undoStack = append(e.undoStack, before)
	if len(e.undoStack) > historyLimit {
		e.undoStack = e.undoStack[len(e.undoStack)-historyLimit:]
	}
	e.redoStack = []Snapshot{}
	e.saveState()
}

// edit does change as one undo step of its own.
func (e *machine) edit(change func()) {
	e.endEdit() // a slide still settling is its own step, not part of this one
	e.beginEdit()
	change()
	e.endEdit()
}

// slide is a value set from a picker's slider or field: part of the open
// step if one is held, else a step that closes once the sliding stops.
func (e *machine) slide(change func()) {
	e.beginEdit()
	change()
	if e.held {
		return
	}
	e.settleSeq++
	e.h.after(settleAfterSlide, settleMsg(e.settleSeq))
}

// applySnapshot restores a step. One taken in another room switches back to
// that room and reports true: the caller reads that room's lights instead of
// sending the snapshot's colour to them.
func (e *machine) applySnapshot(snap Snapshot) bool {
	if snap.Room != "" && snap.Room != e.room {
		e.switchRoom(snap.Room)
		e.presets = normalizePresets(snap.Presets)
		if snap.DefaultKey != nil {
			e.defaultKey = *snap.DefaultKey
		}
		return true
	}
	e.presets = normalizePresets(snap.Presets)
	if snap.DefaultKey != nil {
		e.defaultKey = *snap.DefaultKey
	}
	on := e.on
	if snap.On != nil {
		on = *snap.On
	}
	// An off step keeps its colour and brightness too: shown now, and sent
	// when the lights next go on.
	e.want = partial{}
	e.want.power, e.want.on = true, on
	if snap.H != nil && snap.S != nil && snap.L != nil {
		e.want.colour = true
		e.want.hue, e.want.sat, e.want.light, e.want.white = *snap.H, *snap.S, *snap.L, snap.White
	}
	if snap.Brightness != nil {
		e.want.bright = true
		e.want.brightness = *snap.Brightness
	}
	e.edited()
	return false
}

// afterHistory is what follows an undo or redo: a read of the room it
// moved to; the colour it restored is sent by the edit itself.
func (e *machine) afterHistory(roomChanged bool) {
	if roomChanged {
		e.reading, e.read = true, false
		e.readCmd(true)
	}
}

func (e *machine) undo() {
	e.endEdit()
	if len(e.undoStack) == 0 {
		return
	}
	e.redoStack = append(e.redoStack, e.snapshot())
	if len(e.redoStack) > historyLimit {
		e.redoStack = e.redoStack[len(e.redoStack)-historyLimit:]
	}
	snap := e.undoStack[len(e.undoStack)-1]
	e.undoStack = e.undoStack[:len(e.undoStack)-1]
	moved := e.applySnapshot(snap)
	e.saveState()
	e.afterHistory(moved)
}

func (e *machine) redo() {
	e.endEdit()
	if len(e.redoStack) == 0 {
		return
	}
	e.undoStack = append(e.undoStack, e.snapshot())
	if len(e.undoStack) > historyLimit {
		e.undoStack = e.undoStack[len(e.undoStack)-historyLimit:]
	}
	snap := e.redoStack[len(e.redoStack)-1]
	e.redoStack = e.redoStack[:len(e.redoStack)-1]
	moved := e.applySnapshot(snap)
	e.saveState()
	e.afterHistory(moved)
}

// saveState writes the file. The machine is its only writer, so what is
// in memory is the whole truth and the file is simply replaced.
func (e *machine) saveState() {
	if e.stateBad {
		// Never write over a file that did not parse; keep it beside.
		_ = os.Rename(e.statePath, e.statePath+".bad-"+time.Now().Format("20060102-150405"))
		e.stateBad = false
	}
	rooms := map[string]RoomPresets{}
	for k, v := range e.byRoom {
		rooms[k] = v
	}
	rooms[e.room] = RoomPresets{Presets: e.presets, DefaultKey: e.defaultKey}
	st := StateFile{Room: e.room, Rooms: rooms, Undo: e.undoStack, Redo: e.redoStack}
	if err := saveStateFile(e.statePath, st); err != nil {
		e.status = "could not save presets: " + err.Error()
	}
}

// ---- Slot edits ----

func (e *machine) commitPresets(next []*Preset, nextDefaultKey *string) {
	e.edit(func() {
		if nextDefaultKey != nil {
			e.defaultKey = *nextDefaultKey
		}
		e.presets = normalizePresets(next)
	})
}

func (e *machine) copyPresets() []*Preset {
	next := make([]*Preset, len(e.presets))
	for i, p := range e.presets {
		next[i] = p.clone()
	}
	return next
}

// storePreset saves the showing colour and brightness into a slot.
func (e *machine) storePreset(i int) {
	if i <= 0 || i >= len(e.presets) {
		return
	}
	next := e.copyPresets()
	p := &Preset{H: round1(e.hue), S: round3(e.sat), L: round3(e.light), B: intp(e.brightness)}
	if next[i] != nil {
		p.Key = next[i].Key
	}
	next[i] = p
	e.commitPresets(next, nil)
	if j := indexOf(e.presets, p, i); j >= 0 {
		e.selHint = j // the slot just stored, not the first with this colour
	}
}

func round1(v float64) float64 { return float64(int(v*10+0.5)) / 10 }
func round3(v float64) float64 { return float64(int(v*1000+0.5)) / 1000 }

func (e *machine) clearPreset(i int) {
	if i <= 0 || i >= len(e.presets) || e.presets[i] == nil {
		return
	}
	next := e.copyPresets()
	next[i] = nil
	e.commitPresets(next, nil)
}

// movePreset moves (or, from the default slot, copies) a preset and
// returns where it landed, -1 if nothing moved.
func (e *machine) movePreset(from, to int) int {
	if to <= 0 || to >= len(e.presets) || from == to || from < 0 || from >= len(e.presets) {
		return -1
	}
	next := e.copyPresets()
	if from == 0 {
		next[to] = &Preset{H: defaultPreset.H, S: defaultPreset.S, L: defaultPreset.L, B: intp(*defaultPreset.B)}
	} else {
		if next[from] == nil {
			return -1
		}
		next[from], next[to] = next[to], next[from]
	}
	moved := next[to]
	e.commitPresets(next, nil)
	return indexOf(e.presets, moved, to)
}

// indexOf finds where a preset put at slot `at` landed: commits copy the
// presets and drop empty rows, so it is at `at` or above it. -1 if gone.
func indexOf(presets []*Preset, p *Preset, at int) int {
	if at >= len(presets) {
		at = len(presets) - 1
	}
	for i := at; i >= 1; i-- {
		q := presets[i]
		if q == nil || q.Key != p.Key || q.H != p.H || q.S != p.S || q.L != p.L {
			continue
		}
		if (q.B == nil) != (p.B == nil) || (q.B != nil && *q.B != *p.B) {
			continue
		}
		return i
	}
	return -1
}

// applyPreset shows and sends a preset. The preset already showing is a
// no-op, unless the lights are off: then it turns them on with it.
func (e *machine) applyPreset(i int) {
	p := e.presetAt(i)
	if p == nil || (e.selected() == i && e.on) {
		return
	}
	e.edit(func() {
		e.setHsl(p.H, p.S, p.L)
		e.want.white = i == 0 // the default preset is a colour temperature, whatever is selected by send time
		if p.B != nil {
			e.setBrightness(*p.B)
		}
		e.selHint = i
	})
}

// pressKey applies the preset with that key; false if none has it.
func (e *machine) pressKey(key string) bool {
	if key == "" {
		return false
	}
	for i := range e.presets {
		if e.keyFor(i) == key {
			e.applyPreset(i)
			return true
		}
	}
	return false
}

// assignKey gives a slot a key, taking it from any slot that had it; ""
// clears.
func (e *machine) assignKey(i int, key string) {
	if i < 0 || i >= len(e.presets) || e.presetAt(i) == nil {
		return
	}
	if key != "" && !allowedKey(key) {
		return
	}
	next := e.copyPresets()
	nextDefault := e.defaultKey
	for j := 1; j < len(next); j++ {
		if next[j] == nil {
			continue
		}
		k := next[j].Key
		if k == key {
			k = ""
		}
		if j == i {
			k = key
		}
		next[j].Key = k
	}
	if nextDefault == key {
		nextDefault = ""
	}
	if i == 0 {
		nextDefault = key
	}
	e.commitPresets(next, &nextDefault)
}

// ---- Rooms ----

// setRoom changes rooms as one undo step and reads the new room's lights.
func (e *machine) setRoom(name string) {
	if name == "" || name == e.room {
		return
	}
	e.edit(func() { e.switchRoom(name) })
	e.reading, e.read = true, false
	e.readCmd(true)
}

// switchRoom shows another room's presets, recording and saving nothing.
func (e *machine) switchRoom(name string) {
	if e.byRoom == nil {
		e.byRoom = map[string]RoomPresets{}
	}
	e.byRoom[e.room] = RoomPresets{Presets: e.presets, DefaultKey: e.defaultKey}
	e.enterRoom(name) // sends the old room's pending edits first
	next := e.byRoom[name]
	delete(e.byRoom, name)
	e.presets = normalizePresets(next.Presets)
	e.defaultKey = next.DefaultKey
}

// enterRoom forgets the bridge state of the room left: its edits, and the
// send it may still have in flight. What is shown stays until the new room
// is read, which the caller asks for.
func (e *machine) enterRoom(name string) {
	e.push() // edits still inside the debounce go to the room they were made in
	e.room = name
	e.observed = e.want.over(e.observed) // what to show until the room is read
	e.placeholder = true
	e.want = partial{}
	e.editGen++
	// confirmedAt is kept: it guards the bridge's lag after the last send,
	// which a bounce back into that room must still respect.
	e.selHint = -1
	e.wantFull = true
	e.show()
}

// presetNear is the saved preset a reading is of: its colour, or that
// colour as the bridge's gamut gives it back; -1 if none.
func (e *machine) presetNear(h, s, l float64) int {
	for i := 1; i < len(e.presets); i++ {
		p := e.presets[i]
		if p == nil {
			continue
		}
		c := lights{hue: p.H, sat: p.S, light: p.L}
		if sameColour(h, s, l, c) || sameColour(h, s, l, roundTrip(c)) {
			return i
		}
	}
	return -1
}

// isDefaultMirek reports whether a light's colour temperature is the
// default preset's; the bridge may land a step or two away.
func isDefaultMirek(mirek int) bool {
	return mirek > 0 && mirek >= defaultMirek-5 && mirek <= defaultMirek+5
}

// ---- Bridge I/O ----

// unsent reports whether an edit has not been handed to the sender yet.
// want stays until the bridge confirms, so it alone does not say.
func (e *machine) unsent() bool { return !e.want.empty() && e.editGen != e.pushedGen }

// push hands want to the sender. want stays until the bridge confirms it,
// so what is shown never falls back to the old state in between.
func (e *machine) push() {
	if !e.unsent() {
		return
	}
	e.pushedGen = e.editGen
	if e.bridge == nil {
		// No bridge: the edit is its own confirmation.
		e.observed = e.want.over(e.observed)
		e.want = partial{}
		e.placeholder = false
		e.show()
		return
	}
	e.pending++
	e.h.push(roomEdit{room: e.room, want: e.want, gen: e.editGen, via: e.bridge})
}

// readCmd reads the room. A full read asked for while another read is in
// flight is remembered and done by the next read. Each reply carries what
// it needs to be judged stale: its room and the send generation it saw.
// It reports whether a read was started.
func (e *machine) readCmd(full bool) bool {
	e.wantFull = e.wantFull || full
	if e.bridge == nil || e.readInFlight || !e.listening {
		return false
	}
	e.readInFlight = true
	e.h.read(e.bridge, e.room, e.wantFull, e.writeGen)
	return true
}

// current reports whether a reply describes the room as it is now: the
// room shown, no send confirmed since the read began, and begun long
// enough after the last confirmed send for the bridge to report it.
func (e *machine) current(msg readMsg) bool {
	return msg.room == e.room && msg.gen == e.writeGen &&
		(e.confirmedAt.IsZero() || msg.started.After(e.confirmedAt.Add(settleAfterSend)))
}

// roundTrip is l's colour as the bridge would report it back.
func roundTrip(l lights) lights {
	x, y := rgbToXY(hslToRGB(l.hue, l.sat, l.light))
	l.hue, l.sat, l.light = rgbToHSL(xyToRGB(x, y, 1))
	return l
}

func sameColour(h, s, l float64, o lights) bool {
	dh := abs(h - o.hue)
	if 360-dh < dh {
		dh = 360 - dh
	}
	return (dh <= 1.5 || s < 0.02) && abs(s-o.sat) <= 0.02 && abs(l-o.light) <= 0.02
}

// reread tries a full read again once sends have settled.
func (e *machine) reread() {
	e.readRetry++
	e.h.after(settleAfterSend, rereadMsg(e.readRetry))
}

// ---- Messages ----

// handle takes what the host delivers: timers, and the outcomes of sends
// and reads.
func (e *machine) handle(msg any) {
	switch msg := msg.(type) {
	case debounceMsg:
		e.debouncing = false
		e.push()
	case settleMsg:
		if int(msg) == e.settleSeq {
			e.endEdit()
		}
	case sentMsg:
		e.onSent(msg)
	case rereadMsg:
		if int(msg) == e.readRetry && e.wantFull {
			e.readCmd(true)
		}
	case readMsg:
		e.onRead(msg)
	case discoverMsg:
		e.onDiscover(msg)
	case pairMsg:
		e.onPair(msg)
	case pairAgainMsg:
		if int(msg) == e.pairing.seq && e.pairing.phase == pairButton {
			e.h.pairTry(e.pairing.ip, e.pairing.seq)
		}
	case roomsMsg:
		if msg.b != e.bridge {
			return // a bridge since replaced
		}
		if msg.err == nil && len(msg.names) > 0 {
			e.rooms = msg.names
			found := false
			for _, r := range e.rooms {
				if r == e.room {
					found = true
				}
			}
			if !found {
				e.rooms = append([]string{e.room}, e.rooms...)
			}
		}
	}
}

// onSent takes the bridge's answer to a send. On success the bridge now
// has what was sent, so observed takes it, and want is clear unless an
// edit came in meanwhile, in which case the queued send carries it all.
func (e *machine) onSent(msg sentMsg) {
	e.pending--
	if msg.via != e.bridge {
		// Written to a bridge since replaced: this one has none of it. With
		// nothing edited since, drop what was sent so the display shows
		// what this bridge has once read.
		if msg.room == e.room && e.editGen == msg.gen {
			e.want = e.want.without(msg.carried)
			e.show()
		}
		return
	}
	e.unreachable = msg.err != nil
	if msg.err != nil {
		e.status = "bridge: " + msg.err.Error()
		// The bridge did not take it (nor its retry). Nothing on it changed,
		// so reads in flight stay current. With nothing edited since, drop
		// what was sent so the display shows what the bridge has; an edit
		// made since is carried by its own push, and another room's edits
		// are not touched.
		if msg.room == e.room && e.editGen == msg.gen {
			e.want = e.want.without(msg.carried)
			e.show()
		}
		return
	}
	e.status = ""
	e.writeGen++
	e.confirmedAt = time.Now()
	if msg.room == e.room {
		e.observed = msg.carried.over(e.observed)
		if e.editGen == msg.gen {
			e.want = e.want.without(msg.carried)
		}
		e.show()
	}
}

// onRead takes a reading of the room. It writes only observed, so it can
// never take an edit away, and only when it describes the room as it is
// now; what is shown follows through show().
func (e *machine) onRead(msg readMsg) {
	if msg.b != e.bridge {
		return // a bridge since replaced; its read says nothing about this one
	}
	e.readInFlight = false
	if msg.room != e.room {
		// The picker moved on; read where it is now.
		e.readCmd(e.wantFull)
		return
	}
	e.reading = false
	if msg.err != nil {
		e.read = true // answered, if only to say the bridge is not: a knob reports that rather than waiting
		e.unreachable = true
		e.status = "bridge: " + msg.err.Error()
		if e.wantFull {
			e.reread()
		}
		return
	}
	e.unreachable = false
	e.status = ""
	if !e.current(msg) {
		// A send got in while the read was out; the reading may predate it.
		if e.wantFull {
			e.reread()
		}
		return
	}
	e.read = true
	e.observed.on = msg.st.On
	if msg.st.Brightness > 0 {
		e.observed.brightness = int(clamp(float64(msg.st.Brightness), 1, 100))
	}
	if msg.full {
		if isDefaultMirek(msg.st.Mirek) {
			// The lights are at the default preset's temperature: show its
			// colour exactly, whatever xy the bridge renders it as.
			d := e.presetAt(0)
			e.observed.hue, e.observed.sat, e.observed.light, e.observed.white = d.H, d.S, d.L, true
		} else if msg.st.HasXY {
			h, s, l := rgbToHSL(xyToRGB(msg.st.X, msg.st.Y, 1))
			// The bridge's gamut moves a colour a little on the way back,
			// so a reading that is just observed's own round trip is not a
			// change; keeping observed exact stops the sliders drifting. A
			// placeholder from another room is no such thing.
			if e.placeholder || e.observed.white || !sameColour(h, s, l, roundTrip(e.observed)) {
				if i := e.presetNear(h, s, l); i > 0 {
					// A reading that is a preset's own round trip is that preset.
					p := e.presets[i]
					h, s, l = p.H, p.S, p.L
				}
				e.observed.hue, e.observed.sat, e.observed.light, e.observed.white = h, s, l, false
			}
		}
		e.placeholder = false
		e.wantFull = false // the colour is current, or the room has none
	}
	e.show()
	if e.wantFull && !msg.full {
		e.readCmd(true) // asked for while a partial read was out
	}
}

// ---- Pairing ----

// Pairing finds a bridge on the network (or takes its address), asks it
// for a key once a second while the link button is awaited, and writes the
// key where the OpenHue CLI keeps its configuration, which is where the
// bridge is opened from. The state reports the phase, so any picker can
// show it and supply an address.
const (
	pairDiscovering = "discovering" // looking for a bridge on the network
	pairButton      = "button"      // asking the bridge for a key; the link button must be pressed
	pairFailed      = "failed"      // see the note; a pair command with an address tries again
	pairAttempts    = 60            // one a second: the bridge accepts a press for 30 s
	pairRetryAfter  = time.Second
)

type pairing struct {
	phase    string
	ip       string // the bridge being paired, or found
	note     string // why it failed, or where the key went
	attempts int
	seq      int // ties replies to the current run; earlier runs' replies are ignored
}

// pair starts pairing with the bridge at ip, or with one found on the
// network when ip is empty; cancel stops the run under way.
func (e *machine) pair(ip string, cancel bool) {
	e.pairing.seq++
	e.pairing.note, e.pairing.attempts = "", 0
	if cancel {
		e.pairing.phase = ""
		return
	}
	if ip = strings.TrimSpace(ip); ip != "" {
		e.pairing.ip, e.pairing.phase = ip, pairButton
		e.h.pairTry(ip, e.pairing.seq)
		return
	}
	e.pairing.phase = pairDiscovering
	e.h.discover(e.pairing.seq)
}

func (e *machine) pairFail(note string) {
	e.pairing.phase, e.pairing.note = pairFailed, note
}

func (e *machine) onDiscover(msg discoverMsg) {
	if msg.seq != e.pairing.seq || e.pairing.phase != pairDiscovering {
		return
	}
	if msg.err != nil || msg.ip == "" {
		e.pairFail("No bridge answered. Give its address (the Hue app shows it under Settings › My Hue system › the bridge).")
		return
	}
	e.pairing.ip, e.pairing.phase = msg.ip, pairButton
	e.h.pairTry(msg.ip, e.pairing.seq)
}

func (e *machine) onPair(msg pairMsg) {
	if msg.seq != e.pairing.seq || e.pairing.phase != pairButton {
		return
	}
	switch {
	case msg.retry:
		e.pairing.attempts++
		if e.pairing.attempts >= pairAttempts {
			e.pairFail("The link button was not pressed in time.")
			return
		}
		e.h.after(pairRetryAfter, pairAgainMsg(e.pairing.seq))
	case msg.err != nil:
		e.pairFail("Could not pair: " + msg.err.Error() + ". Check the address.")
	case msg.key == "":
		e.pairFail("The bridge gave no key.")
	default:
		path, err := saveOpenHueConfig(e.pairing.ip, msg.key)
		if err != nil {
			e.pairFail("Paired, but could not save the configuration: " + err.Error())
			return
		}
		e.connect()
		if e.bridge == nil {
			e.pairFail("Saved " + path + " but could not open the bridge: " + e.bridgeErr)
			return
		}
		e.pairing.phase, e.pairing.note = "", "Paired; configuration saved in "+path
		if e.listening {
			e.refresh()
		}
	}
}
