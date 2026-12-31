package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestStateCarriesTheDefaultPreset(t *testing.T) {
	e := fresh()
	e.presets = normalizePresets([]*Preset{nil, {H: 200, S: 1, L: 0.5, Key: "a"}})
	e.defaultKey = "d"
	st := e.state()
	if len(st.Presets) != len(e.presets) || st.Presets[0] == nil || st.Presets[0].Key != "d" || st.Presets[0].H != defaultPreset.H {
		t.Fatalf("slot 0 should be the default preset with the default key: %+v", st.Presets[0])
	}
	if st.Presets[1].Key != "a" || st.Bridge != bridgeOK || st.Selected != -1 {
		t.Fatalf("state: %+v", st)
	}
	// The default preset in the state is a copy: a picker cannot change it.
	st.Presets[0].Key = "x"
	if e.defaultKey != "d" {
		t.Fatal("state shares the engine's presets")
	}
	b := encode(st)
	if !strings.HasSuffix(string(b), "}\n") || strings.Count(string(b), "\n") != 1 {
		t.Fatalf("one line: %q", b)
	}
	var back State
	if err := json.Unmarshal(b, &back); err != nil || back.Room != "Basement" || back.Presets[0].Key != "x" {
		t.Fatalf("round trip: %v %+v", err, back)
	}
}

func TestCommandsReachTheEngine(t *testing.T) {
	e := fresh()
	e.bridge = nil
	e.statePath = t.TempDir() + "/p.json"
	e.presets = normalizePresets(nil)
	e.rooms = []string{"Basement", "Kitchen"}
	run := func(args ...string) {
		t.Helper()
		c, err := parseCommand(args)
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		if err := e.apply(c); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		rec(e).fire(e)
	}
	run("hsl", "120", "1", "0.5")
	run("brightness", "40")
	if math0(e.hue) != 120 || e.brightness != 40 || !e.on {
		t.Fatalf("hsl/brightness: %+v", shown(e))
	}
	run("brightness", "+5")
	run("brightness", "-10")
	if e.brightness != 35 {
		t.Fatalf("relative brightness: %d", e.brightness)
	}
	run("power", "off")
	if e.on {
		t.Fatal("power off")
	}
	run("toggle")
	if !e.on {
		t.Fatal("toggle")
	}
	run("store", "2")
	run("key", "2", "g")
	if e.presets[2] == nil || e.presets[2].Key != "g" || *e.presets[2].B != 35 {
		t.Fatalf("store/key: %+v", e.presets[2])
	}
	run("hsl", "0", "1", "0.5")
	run("preset", "2")
	if math0(e.hue) != 120 || e.selected() != 2 {
		t.Fatalf("preset: hue=%.0f selected=%d", e.hue, e.selected())
	}
	run("move", "2", "3")
	if e.presets[2] != nil || e.presets[3] == nil || e.presets[3].Key != "g" {
		t.Fatalf("move: %+v %+v", e.presets[2], e.presets[3])
	}
	run("key", "3")
	if e.presets[3].Key != "" {
		t.Fatal("key without a value should clear")
	}
	run("undo")
	if e.presets[3].Key != "g" {
		t.Fatal("undo")
	}
	run("redo")
	if e.presets[3].Key != "" {
		t.Fatal("redo")
	}
	run("clear", "3")
	if e.presets[3] != nil {
		t.Fatal("clear")
	}
	run("room", "Kitchen")
	if e.room != "Kitchen" {
		t.Fatal("room")
	}
	for _, bad := range [][]string{{"hsl", "1"}, {"brightness", "x"}, {"power", "maybe"}, {"preset"}, {"move", "1"}, {"nope"}, {}} {
		if _, err := parseCommand(bad); err == nil {
			t.Errorf("%v should not parse", bad)
		}
	}
	if err := e.apply(Command{Cmd: "nope"}); err == nil {
		t.Error("unknown command should be an error")
	}
	var c Command
	if err := decodeCommand([]byte(`{"cmd":"get"} {"cmd":"undo"}`), &c); err == nil {
		t.Error("two values on a line should be refused")
	}
	if err := decodeCommand([]byte(`{"slot":1}`), &c); err == nil {
		t.Error("a line without cmd should be refused")
	}
}

func math0(v float64) float64 { return float64(int(v + 0.5)) }
