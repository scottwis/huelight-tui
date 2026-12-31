package main

import (
	"fmt"
	"math"
	"os"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

// Layout is fixed-width so the mouse can be mapped back to what it is over.
const (
	contentW = 60
	padX     = 2 // frame border plus one space
	padY     = 1 // frame border
	fieldW   = 40
	fieldH   = 10
	hueX     = 43
	trackX   = 2
	trackW   = contentW - 4
	wellW    = 7 // a colour well: the swatch and the face of a slot
	wellH    = 3
	slotW    = wellW + 2 // footprint, with room for an outline
	slotH    = wellH + 2
	listW    = 28
)

var (
	accent  = lipgloss.Color("4")
	urgent  = lipgloss.Color("1")
	dim     = lipgloss.AdaptiveColor{Light: "245", Dark: "243"}
	faint   = lipgloss.AdaptiveColor{Light: "250", Dark: "238"}
	bright  = lipgloss.AdaptiveColor{Light: "232", Dark: "255"}
	sDim    = lipgloss.NewStyle().Foreground(dim)
	sFaint  = lipgloss.NewStyle().Foreground(faint)
	sBold   = lipgloss.NewStyle().Bold(true)
	sAccent = lipgloss.NewStyle().Foreground(accent).Bold(true)
	sUrgent = lipgloss.NewStyle().Foreground(urgent)
)

type rect struct{ x, y, w, h int }

func (r rect) has(x, y int) bool { return x >= r.x && x < r.x+r.w && y >= r.y && y < r.y+r.h }

type layout struct {
	roomBtn, swatch, field, hueStrip rect
	tracks                           [4]rect
	power                            [2]rect
	slots                            []rect
	roomList                         rect
	status                           int
	lines                            int
}

const (
	yField   = 4
	ySliders = yField + fieldH + 1 // 14
	yPower   = ySliders + 10       // 24
	yPresets = yPower + 2          // 26
	yGrid    = yPresets + 1        // 27
)

var sliderLabelRows = [4]int{ySliders, ySliders + 2, ySliders + 4, ySliders + 7}

func (m *Model) roomLabel() string { return "▾ " + m.room }

func powerLabels() [2]string { return [2]string{" \U000F06E8 On ", " \U000F0E4F Off "} }

func (m *Model) layout() layout {
	var L layout
	L.roomBtn = rect{0, 0, ansi.StringWidth(m.roomLabel()) + 2, 1}
	L.swatch = rect{(presetColumns-1)*(slotW+1) + 1, 0, wellW, wellH}
	L.field = rect{0, yField, fieldW, fieldH}
	L.hueStrip = rect{hueX, yField, 3, fieldH}
	for i, y := range sliderLabelRows {
		L.tracks[i] = rect{trackX, y + 1, trackW, 1}
	}
	labels := powerLabels()
	offW := ansi.StringWidth(labels[1]) + 2
	onW := ansi.StringWidth(labels[0]) + 2
	L.power[1] = rect{contentW - offW, yPower, offW, 1}
	L.power[0] = rect{contentW - offW - 1 - onW, yPower, onW, 1}
	rows := (len(m.presets) + presetColumns - 1) / presetColumns
	for i := range m.presets {
		r, c := i/presetColumns, i%presetColumns
		L.slots = append(L.slots, rect{c * (slotW + 1), yGrid + r*(slotH+1), slotW, slotH})
	}
	L.status = yGrid + rows*(slotH+1)
	L.roomList = rect{0, 1, listW, len(m.rooms) + 2}
	L.lines = L.status + 1
	return L
}

// ---- Cells ----

func sgr(fg, bg RGB) string {
	return fmt.Sprintf("\x1b[38;2;%d;%d;%dm\x1b[48;2;%d;%d;%dm", channel(fg.R), channel(fg.G), channel(fg.B), channel(bg.R), channel(bg.G), channel(bg.B))
}

func cell(fg, bg RGB, ch string) string { return sgr(fg, bg) + ch + "\x1b[0m" }

func spaces(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.Repeat(" ", n)
}

func padRight(s string, w int) string { return s + spaces(w-ansi.StringWidth(s)) }

// overlay paints s onto base starting at column x.
func overlay(base string, x int, s string) string {
	sw := ansi.StringWidth(s)
	left := ansi.Truncate(base, x, "")
	left = padRight(left, x)
	right := ""
	if ansi.StringWidth(base) > x+sw {
		right = ansi.TruncateLeft(base, x+sw, "")
	}
	return left + "\x1b[0m" + s + "\x1b[0m" + right
}

// well draws a colour that fills from the bottom up to level percent; the
// rest keeps a faint tint of the colour. level < 0 fills it. label, if any,
// sits in the middle row in the colour's inverse.
func (m *Model) well(w, h int, tone RGB, level int, label string) []string {
	halves := 2 * h
	filled := halves
	if level >= 0 {
		filled = int(math.Round(float64(halves) * float64(level) / 100))
	}
	tint := blend(m.bg, tone, 0.22)
	lines := make([]string, h)
	for row := 0; row < h; row++ {
		topIdx := 2*(h-1-row) + 1
		botIdx := 2 * (h - 1 - row)
		top, bot := tint, tint
		if filled > topIdx {
			top = tone
		}
		if filled > botIdx {
			bot = tone
		}
		var b strings.Builder
		for x := 0; x < w; x++ {
			if label != "" && row == h/2 && x == w/2 {
				b.WriteString(cell(inverse(tone), bot, label))
				continue
			}
			b.WriteString(cell(top, bot, "▀"))
		}
		lines[row] = b.String()
	}
	return lines
}

func (m *Model) presetTone(p *Preset) RGB { return hslToRGB(p.H, p.S, p.L) }

func (m *Model) presetLevel(p *Preset) int {
	if p.B == nil {
		return -1
	}
	return *p.B
}

// ---- Pieces ----

func (m *Model) fieldLines() []string {
	cur := hslToRGB(m.hue, m.sat, m.light)
	cx := int(math.Round(m.sat * (fieldW - 1)))
	chalf := int(math.Round((1 - m.light) * float64(2*fieldH-1)))
	cy := chalf / 2
	mark := RGB{1, 1, 1}
	if luminance(cur) > 0.5 {
		mark = RGB{0, 0, 0}
	}
	lines := make([]string, fieldH)
	for r := 0; r < fieldH; r++ {
		var b strings.Builder
		lt := 1 - float64(2*r)/float64(2*fieldH-1)
		lb := 1 - float64(2*r+1)/float64(2*fieldH-1)
		for x := 0; x < fieldW; x++ {
			s := float64(x) / float64(fieldW-1)
			top, bot := hslToRGB(m.hue, s, lt), hslToRGB(m.hue, s, lb)
			if x == cx && r == cy {
				b.WriteString(cell(mark, bot, "●"))
			} else {
				b.WriteString(cell(top, bot, "▀"))
			}
		}
		lines[r] = b.String()
	}
	return lines
}

func (m *Model) hueLines() []string {
	hhalf := int(math.Round(m.hue / 360 * float64(2*fieldH-1)))
	hy := hhalf / 2
	lines := make([]string, fieldH)
	for r := 0; r < fieldH; r++ {
		ht := float64(2*r) / float64(2*fieldH-1) * 360
		hb := float64(2*r+1) / float64(2*fieldH-1) * 360
		top, bot := hslToRGB(ht, 1, 0.5), hslToRGB(hb, 1, 0.5)
		row := cell(top, bot, "▀") + cell(top, bot, "▀")
		if r == hy {
			row += "◂"
		} else {
			row += " "
		}
		lines[r] = row
	}
	return lines
}

func (m *Model) sliderLines(i int) (label, track string) {
	names := [4]string{"Hue", "Saturation", "Lightness", "Brightness"}
	var value string
	var frac float64
	switch i {
	case 0:
		value = fmt.Sprintf("%d°", int(math.Round(m.hue)))
		frac = m.hue / 360
	case 1:
		value = fmt.Sprintf("%d%%", int(math.Round(m.sat*100)))
		frac = m.sat
	case 2:
		value = fmt.Sprintf("%d%%", int(math.Round(m.light*100)))
		frac = m.light
	default:
		value = fmt.Sprintf("%d%%", m.brightness)
		frac = float64(m.brightness) / 100
	}
	hasCursor := m.cursorActive && m.cursorSection == secSlider && m.cursorIndex == i
	name := sDim.Render(names[i])
	if hasCursor {
		name = sAccent.Render(names[i])
	}
	label = overlay(padRight(name, contentW), contentW-ansi.StringWidth(value), sDim.Render(value))
	pos := int(math.Round(frac * float64(trackW-1)))
	var b strings.Builder
	for x := 0; x < trackW; x++ {
		switch {
		case x == pos && hasCursor:
			b.WriteString(sAccent.Render("●"))
		case x == pos:
			b.WriteString("●")
		case x < pos:
			b.WriteString("━")
		default:
			b.WriteString(sFaint.Render("─"))
		}
	}
	track = b.String()
	return
}

func (m *Model) powerButtons() [2]string {
	labels := powerLabels()
	var out [2]string
	for i, l := range labels {
		toggled := (i == 0) == m.on
		hasCursor := m.cursorActive && m.cursorSection == secPower && m.cursorIndex == i
		body := sDim.Render(l)
		if toggled {
			body = lipgloss.NewStyle().Reverse(true).Bold(true).Render(l)
		}
		open, close := " ", " "
		if hasCursor {
			open, close = sAccent.Render("["), sAccent.Render("]")
		}
		out[i] = open + body + close
	}
	return out
}

func (m *Model) slotLines(i int, hot bool) []string {
	p := m.presetAt(i)
	hasCursor := m.cursorActive && m.cursorSection == secPreset && m.cursorIndex == i
	var inner []string
	if p != nil {
		label := m.keyFor(i)
		if m.awaitingKey && m.awaitingSlot == i {
			label = "?"
		}
		inner = m.well(wellW, wellH, m.presetTone(p), m.presetLevel(p), label)
	} else {
		blank := spaces(wellW)
		mid := spaces(wellW/2) + sFaint.Render("+") + spaces(wellW-wellW/2-1)
		inner = []string{blank, mid, blank}
	}
	// A filled slot is a bare well like the swatch; an outline marks the
	// cursor or drop target (thick accent), the selected preset (bright) and
	// an empty slot (faint).
	border := lipgloss.RoundedBorder()
	var colour lipgloss.TerminalColor
	switch {
	case hot, hasCursor:
		colour = accent
		border = lipgloss.ThickBorder()
	case i == m.selected:
		colour = bright
	case p == nil:
		colour = faint
	}
	if m.drag == dragPreset && m.dragMoved && m.dragIndex == i {
		colour = faint
	}
	if colour == nil {
		out := make([]string, slotH)
		out[0], out[slotH-1] = spaces(slotW), spaces(slotW)
		for r, line := range inner {
			out[r+1] = " " + line + " "
		}
		return out
	}
	boxed := lipgloss.NewStyle().Border(border).BorderForeground(colour).Render(strings.Join(inner, "\n"))
	return strings.Split(boxed, "\n")
}

// ---- View ----

func (m Model) View() string {
	if m.setup != nil {
		return m.setupView()
	}
	L := m.layout()
	need := L.lines + 2*padY
	if m.height > 0 && (m.height < need || m.width < contentW+2*padX) {
		return fmt.Sprintf("huelight needs a %d×%d terminal (this one is %d×%d)\n", contentW+2*padX, need, m.width, m.height)
	}
	rows := make([]string, L.lines)
	for i := range rows {
		rows[i] = spaces(contentW)
	}
	put := func(x, y int, s string) {
		if y >= 0 && y < len(rows) {
			rows[y] = overlay(rows[y], x, s)
		}
	}
	putLines := func(x, y int, lines []string) {
		for i, l := range lines {
			put(x, y+i, l)
		}
	}

	// Header: room, hex readout, swatch.
	roomStyle := sBold
	if m.cursorActive && m.cursorSection == secRoom {
		roomStyle = sAccent
	}
	put(0, 0, " "+roomStyle.Render(m.roomLabel())+" ")
	hex := strings.ToUpper(hexOf(hslToRGB(m.hue, m.sat, m.light)))
	readout := sDim.Render(hex)
	switch {
	case m.unreachable:
		readout = sUrgent.Render("unreachable")
	case m.reading:
		readout = sDim.Render("reading…")
	}
	put(L.swatch.x-1-ansi.StringWidth(readout), 0, readout)
	putLines(L.swatch.x, L.swatch.y, m.well(L.swatch.w, L.swatch.h, hslToRGB(m.hue, m.sat, m.light), m.brightness, ""))

	// Colour field and hue strip.
	putLines(L.field.x, L.field.y, m.fieldLines())
	putLines(L.hueStrip.x, L.hueStrip.y, m.hueLines())

	// Sliders, with a rule before brightness.
	for i := 0; i < 4; i++ {
		label, track := m.sliderLines(i)
		put(0, sliderLabelRows[i], label)
		put(trackX, sliderLabelRows[i]+1, track)
	}
	put(0, ySliders+6, sFaint.Render(strings.Repeat("─", contentW)))

	// Power.
	put(0, yPower, sDim.Render("Power"))
	buttons := m.powerButtons()
	put(L.power[0].x, yPower, buttons[0])
	put(L.power[1].x, yPower, buttons[1])

	// Presets.
	put(0, yPresets, sBold.Render("Presets"))
	for i, r := range L.slots {
		hot := m.drag != dragNone && m.dragMoved && m.hoverSlot == i && i != 0 && !(m.drag == dragPreset && m.dragIndex == i)
		putLines(r.x, r.y, m.slotLines(i, hot))
	}
	put(0, L.status, sDim.Render(ansi.Truncate(m.statusLine(), contentW, "…")))

	// A ghost of the dragged colour follows the pointer.
	if m.drag != dragNone && m.dragMoved {
		if c, ok := m.dragColour(); ok {
			gx := clampInt(m.mouseX, 0, contentW-2)
			put(gx, m.mouseY, cell(c, m.bg, "██"))
		}
	}

	// The room list drops over whatever is below the room button.
	if m.roomOpen {
		var items []string
		for i, r := range m.rooms {
			line := padRight(" "+r, listW-2)
			if i == m.roomIndex {
				line = lipgloss.NewStyle().Reverse(true).Render(line)
			}
			items = append(items, line)
		}
		box := lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(dim).Render(strings.Join(items, "\n"))
		putLines(L.roomList.x, L.roomList.y, strings.Split(box, "\n"))
	}

	frame := lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(dim).Padding(0, 1)
	return frame.Render(strings.Join(rows, "\n"))
}

// ---- Mouse ----

func (m *Model) applyField(L layout, x, y int) {
	s := clamp(float64(x-L.field.x)/float64(fieldW-1), 0, 1)
	l := 1 - clamp((float64(y-L.field.y)*2+0.5)/float64(2*fieldH-1), 0, 1)
	m.setHsl(m.hue, s, l, false)
}

func (m *Model) applyHueStrip(L layout, y int) {
	h := clamp((float64(y-L.hueStrip.y)*2+0.5)/float64(2*fieldH-1), 0, 1) * 360
	m.setHsl(h, m.sat, m.light, false)
}

func (m *Model) applySlider(L layout, i, x int) {
	frac := clamp(float64(x-L.tracks[i].x)/float64(trackW-1), 0, 1)
	switch i {
	case 0:
		m.setHsl(frac*360, m.sat, m.light, false)
	case 1:
		m.setHsl(m.hue, frac, m.light, false)
	case 2:
		m.setHsl(m.hue, m.sat, frac, false)
	default:
		m.setBrightness(int(math.Round(frac*99))+1, false)
	}
}

func (m *Model) slotUnder(L layout, x, y int) int {
	for i, r := range L.slots {
		if r.has(x, y) {
			return i
		}
	}
	return -1
}

func (m Model) onMouse(msg tea.MouseMsg) (tea.Model, tea.Cmd) {
	x, y := msg.X-padX, msg.Y-padY
	m.mouseX, m.mouseY = x, y
	L := m.layout()
	var cmds []tea.Cmd

	switch msg.Action {
	case tea.MouseActionPress:
		if msg.Button == tea.MouseButtonWheelUp || msg.Button == tea.MouseButtonWheelDown {
			if m.roomOpen {
				return m, nil // the list covers the sliders
			}
			dir := 1
			if msg.Button == tea.MouseButtonWheelDown {
				dir = -1
			}
			for i, t := range L.tracks {
				if t.has(x, y) || (L.tracks[i].y-1 == y) {
					m.pointAt(secSlider, i)
					m.beginEdit()
					m.nudge(dir, msg.Shift)
					return m, tea.Batch(m.pendingSend(), m.settleCmd())
				}
			}
			if L.field.has(x, y) {
				m.pointAt(secSlider, 2)
				m.beginEdit()
				m.nudge(dir, msg.Shift)
				return m, tea.Batch(m.pendingSend(), m.settleCmd())
			}
			if L.hueStrip.has(x, y) {
				m.pointAt(secSlider, 0)
				m.beginEdit()
				m.nudge(dir, msg.Shift)
				return m, tea.Batch(m.pendingSend(), m.settleCmd())
			}
			return m, nil
		}
		if msg.Button != tea.MouseButtonLeft {
			return m, nil
		}
		m.cancelKeyAssign()
		if m.roomOpen {
			m.roomOpen = false
			if L.roomList.has(x, y) {
				idx := y - L.roomList.y - 1
				if idx >= 0 && idx < len(m.rooms) {
					return m, m.setRoom(m.rooms[idx])
				}
			}
			return m, nil
		}
		switch {
		case L.roomBtn.has(x, y):
			m.pointAt(secRoom, 0)
			m.toggleRoomList()
		case L.swatch.has(x, y):
			m.drag, m.dragFromX, m.dragFromY, m.dragMoved = dragSwatch, x, y, false
		case L.field.has(x, y):
			m.beginEdit()
			m.fieldDrag = true
			m.applyField(L, x, y)
		case L.hueStrip.has(x, y):
			m.beginEdit()
			m.hueDrag = true
			m.applyHueStrip(L, y)
		default:
			for i, t := range L.tracks {
				if t.has(x, y) {
					m.pointAt(secSlider, i)
					m.beginEdit()
					m.sliderDrag = i
					m.applySlider(L, i, x)
				}
			}
			for i, p := range L.power {
				if p.has(x, y) {
					m.pointAt(secPower, i)
					on := i == 0
					m.edit(func() { m.setPower(on) })
				}
			}
			if i := m.slotUnder(L, x, y); i >= 0 {
				m.pointAt(secPreset, i)
				if m.presetAt(i) != nil {
					m.drag, m.dragIndex, m.dragFromX, m.dragFromY, m.dragMoved = dragPreset, i, x, y, false
				}
			}
		}
	case tea.MouseActionMotion:
		if m.drag != dragNone && (x != m.dragFromX || y != m.dragFromY) {
			m.dragMoved = true
		}
		m.hoverSlot = m.slotUnder(L, x, y)
		switch {
		case m.fieldDrag:
			m.applyField(L, x, y)
		case m.hueDrag:
			m.applyHueStrip(L, y)
		case m.sliderDrag >= 0:
			m.applySlider(L, m.sliderDrag, x)
		case m.drag == dragNone && !m.roomOpen:
			// Hovering moves the cursor, as in the panel.
			switch {
			case L.roomBtn.has(x, y):
				m.pointAt(secRoom, 0)
			case m.hoverSlot >= 0:
				m.pointAt(secPreset, m.hoverSlot)
			default:
				for i, t := range L.tracks {
					if t.has(x, y) || t.y-1 == y {
						m.pointAt(secSlider, i)
					}
				}
				for i, p := range L.power {
					if p.has(x, y) {
						m.pointAt(secPower, i)
					}
				}
			}
		}
	case tea.MouseActionRelease:
		if m.fieldDrag || m.hueDrag || m.sliderDrag >= 0 {
			m.fieldDrag, m.hueDrag, m.sliderDrag = false, false, -1
			m.endEdit()
		}
		if m.drag != dragNone {
			target := m.slotUnder(L, x, y)
			switch m.drag {
			case dragSwatch:
				if m.dragMoved && target > 0 {
					m.storePreset(target)
				}
			case dragPreset:
				from := m.dragIndex
				switch {
				case m.dragMoved && target > 0 && target != from:
					m.movePreset(from, target)
				case (!m.dragMoved || target == from) && (m.selected != from || !m.on):
					m.edit(func() { m.applyPreset(from) })
				}
			}
			m.drag, m.dragMoved, m.hoverSlot = dragNone, false, -1
		}
	}
	cmds = append(cmds, m.pendingSend())
	if want := m.wantPointer(L, x, y); want != m.pointer {
		m.pointer = want
		cmds = append(cmds, setPointer(want))
	}
	return m, tea.Batch(cmds...)
}

// dragColour is the colour being dragged, if a drag is in progress.
func (m Model) dragColour() (RGB, bool) {
	switch m.drag {
	case dragSwatch:
		return hslToRGB(m.hue, m.sat, m.light), true
	case dragPreset:
		if p := m.presetAt(m.dragIndex); p != nil {
			return hslToRGB(p.H, p.S, p.L), true
		}
	}
	return RGB{}, false
}

// wantPointer names the pointer shape for the mouse position: a hand over
// what can be dragged, a closed hand while dragging, a pointer over what can
// be clicked, and the default elsewhere.
func (m Model) wantPointer(L layout, x, y int) string {
	switch {
	case m.drag != dragNone:
		return "grabbing"
	case m.roomOpen:
		if L.roomList.has(x, y) || L.roomBtn.has(x, y) {
			return "pointer"
		}
		return "default"
	case L.swatch.has(x, y):
		return "grab"
	case L.roomBtn.has(x, y), L.field.has(x, y), L.hueStrip.has(x, y):
		return "pointer"
	}
	if i := m.slotUnder(L, x, y); i >= 0 {
		if m.presetAt(i) != nil {
			return "grab"
		}
		return "pointer"
	}
	for _, t := range L.tracks {
		if t.has(x, y) {
			return "pointer"
		}
	}
	for _, p := range L.power {
		if p.has(x, y) {
			return "pointer"
		}
	}
	return "default"
}

// setPointer asks the terminal for a pointer shape (OSC 22, as foot, xterm,
// kitty and ghostty understand it). Terminals that don't know it ignore it.
func setPointer(name string) tea.Cmd {
	return func() tea.Msg {
		os.Stdout.WriteString(pointerSeq(name))
		return nil
	}
}

func pointerSeq(name string) string { return "\x1b]22;" + name + "\x1b\\" }

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
