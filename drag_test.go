package main

import (
	"testing"

	tea "github.com/charmbracelet/bubbletea"
)

func TestMouseDrag(t *testing.T) {
	m := Model{statePath: t.TempDir() + "/p.json", hue: 200, sat: 1, light: 0.5, brightness: 60, on: true, selected: -1, sliderDrag: -1, hoverSlot: -1, room: "Basement", rooms: []string{"Basement"}}
	m.presets = normalizePresets(nil)
	L := m.layout()
	sw := L.swatch
	slot := L.slots[2]
	ev := func(a tea.MouseAction, x, y int) {
		mm, _ := m.Update(tea.MouseMsg{X: x + padX, Y: y + padY, Action: a, Button: tea.MouseButtonLeft})
		m = mm.(Model)
	}
	ev(tea.MouseActionPress, sw.x, sw.y)
	if m.drag != dragSwatch {
		t.Fatalf("press on swatch did not start drag: %v", m.drag)
	}
	ev(tea.MouseActionMotion, sw.x, sw.y+5)
	ev(tea.MouseActionMotion, slot.x+1, slot.y+1)
	if !m.dragMoved || m.hoverSlot != 2 {
		t.Fatalf("motion not tracked: moved=%v hover=%d", m.dragMoved, m.hoverSlot)
	}
	ev(tea.MouseActionRelease, slot.x+1, slot.y+1)
	if m.presetAt(2) == nil {
		t.Fatalf("release did not save preset: %+v", m.presets)
	}
}
