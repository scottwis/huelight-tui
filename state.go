package main

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"unicode"
	"unicode/utf8"
)

// The state file is shared with the shell panel (scott.huelight), byte for
// byte in the same shape, so presets, keys, the room and both history stacks
// are one set however the lights were last driven. Only the current shape,
// with presets per room, is read; there is nothing older to carry forward.

const (
	presetColumns = 6
	historyLimit  = 50
	defaultMirek  = 366
)

type Preset struct {
	H   float64 `json:"h"`
	S   float64 `json:"s"`
	L   float64 `json:"l"`
	Key string  `json:"key,omitempty"`
	B   *int    `json:"b,omitempty"` // brightness 1-100; nil for presets saved before it was recorded
}

func intp(v int) *int { return &v }

// Slot 0 of the first row is Hue's default warm white: never saved, never cleared.
var defaultPreset = Preset{H: 39, S: 1, L: 0.74, B: intp(100)}

func (p *Preset) clone() *Preset {
	if p == nil {
		return nil
	}
	c := *p
	if p.B != nil {
		c.B = intp(*p.B)
	}
	return &c
}

func allowedKey(k string) bool {
	if utf8.RuneCountInString(k) != 1 || k == "." {
		return false
	}
	r, _ := utf8.DecodeRuneInString(k)
	return !unicode.IsSpace(r) && unicode.IsPrint(r)
}

func cleanPreset(p *Preset) *Preset {
	if p == nil || math.IsNaN(p.H) || math.IsNaN(p.S) || math.IsNaN(p.L) {
		return nil
	}
	out := &Preset{H: clamp(p.H, 0, 360), S: clamp(p.S, 0, 1), L: clamp(p.L, 0, 1)}
	if allowedKey(p.Key) {
		out.Key = p.Key
	}
	if p.B != nil {
		out.B = intp(int(clamp(math.Round(float64(*p.B)), 1, 100)))
	}
	return out
}

// normalizePresets keeps the first row and every later row that still holds
// something, and always leaves a free slot to drop the next colour into.
func normalizePresets(list []*Preset) []*Preset {
	cols := presetColumns
	n := len(list)
	if n < cols {
		n = cols
	}
	var out []*Preset
	for start := 0; start < n; start += cols {
		row := make([]*Preset, 0, cols)
		used := false
		for i := start; i < start+cols; i++ {
			var p *Preset
			if i != 0 && i < len(list) {
				p = cleanPreset(list[i])
			}
			row = append(row, p)
			if p != nil {
				used = true
			}
		}
		if start == 0 || used {
			out = append(out, row...)
		}
	}
	free := false
	for j := 1; j < len(out); j++ {
		if out[j] == nil {
			free = true
			break
		}
	}
	if !free {
		out = append(out, make([]*Preset, cols)...)
	}
	return out
}

// RoomPresets is one room's preset grid and the key of its default slot.
type RoomPresets struct {
	Presets    []*Preset `json:"presets"`
	DefaultKey string    `json:"defaultKey"`
}

func cleanRoomPresets(rp RoomPresets) RoomPresets {
	if len(rp.Presets) > 600 {
		rp.Presets = rp.Presets[:600]
	}
	rp.Presets = normalizePresets(rp.Presets)
	if !allowedKey(rp.DefaultKey) {
		rp.DefaultKey = ""
	}
	return rp
}

// Snapshot is one undo step: the room, its presets, colour, brightness and
// power together. A snapshot from another room takes the picker back there.
type Snapshot struct {
	Room       string    `json:"room,omitempty"`
	Presets    []*Preset `json:"presets"`
	DefaultKey *string   `json:"defaultKey,omitempty"`
	H          *float64  `json:"h,omitempty"`
	S          *float64  `json:"s,omitempty"`
	L          *float64  `json:"l,omitempty"`
	White      bool      `json:"white,omitempty"` // the colour is the default preset's temperature
	Brightness *int      `json:"brightness,omitempty"`
	On         *bool     `json:"on,omitempty"`
}

func (s *Snapshot) UnmarshalJSON(b []byte) error {
	type raw Snapshot
	var r raw
	if err := json.Unmarshal(b, &r); err != nil {
		return err
	}
	*s = Snapshot(r)
	s.Presets = normalizePresets(s.Presets)
	if len(s.Room) > 64 {
		s.Room = s.Room[:64]
	}
	if s.DefaultKey != nil && !allowedKey(*s.DefaultKey) {
		empty := ""
		s.DefaultKey = &empty
	}
	if s.Brightness != nil {
		s.Brightness = intp(int(clamp(math.Round(float64(*s.Brightness)), 1, 100)))
	}
	if s.H != nil && s.S != nil && s.L != nil {
		h, sa, l := wrapHue(*s.H), clamp(*s.S, 0, 1), clamp(*s.L, 0, 1)
		s.H, s.S, s.L = &h, &sa, &l
	}
	return nil
}

func (s Snapshot) equal(o Snapshot) bool { return reflect.DeepEqual(s, o) }

// StateFile is the shared file: each room has its own presets under rooms,
// and both history stacks are shared.
type StateFile struct {
	Room  string                 `json:"room,omitempty"`
	Rooms map[string]RoomPresets `json:"rooms"`
	Undo  []Snapshot             `json:"undo"`
	Redo  []Snapshot             `json:"redo"`
}

// current is the current room's presets, an empty grid for a room not seen yet.
func (st StateFile) current() RoomPresets {
	if rp, ok := st.Rooms[st.Room]; ok {
		return rp
	}
	return RoomPresets{Presets: normalizePresets(nil)}
}

func stateDir() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "state", "scott.huelight")
}

func statePath() string { return filepath.Join(stateDir(), "presets.json") }

func loadStateFile(path string) (StateFile, error) {
	st := StateFile{Rooms: map[string]RoomPresets{}, Undo: []Snapshot{}, Redo: []Snapshot{}}
	data, err := os.ReadFile(path)
	if err != nil {
		return st, err
	}
	if err := json.Unmarshal(data, &st); err != nil {
		return StateFile{Rooms: map[string]RoomPresets{}, Undo: []Snapshot{}, Redo: []Snapshot{}}, err
	}
	if len(st.Room) > 64 {
		st.Room = st.Room[:64]
	}
	clean := map[string]RoomPresets{}
	for k, v := range st.Rooms {
		if len(clean) >= 64 && k != st.Room {
			continue
		}
		if len(k) > 64 {
			k = k[:64]
		}
		clean[k] = cleanRoomPresets(v)
	}
	st.Rooms = clean
	trim := func(stack []Snapshot) []Snapshot {
		if len(stack) > historyLimit {
			stack = stack[len(stack)-historyLimit:]
		}
		if stack == nil {
			stack = []Snapshot{}
		}
		return stack
	}
	st.Undo, st.Redo = trim(st.Undo), trim(st.Redo)
	return st, nil
}

// saveStateFile writes atomically: the panel watches the file and reloads it
// whole, so it must never see a half-written one.
func saveStateFile(path string, st StateFile) error {
	if st.Rooms == nil {
		st.Rooms = map[string]RoomPresets{}
	}
	if st.Undo == nil {
		st.Undo = []Snapshot{}
	}
	if st.Redo == nil {
		st.Redo = []Snapshot{}
	}
	data, err := json.Marshal(st)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".presets-*.json")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(name)
		return err
	}
	if err := os.Rename(name, path); err != nil {
		os.Remove(name)
		return err
	}
	return nil
}
