package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

// The setup screen. The daemon does the pairing (statemachine.go, Pairing);
// this screen shows how it is going and takes a bridge address when none
// is found. It appears when the daemon has no bridge, and with -setup.

type setupState struct {
	ip      string // the address field
	started bool   // a pair command has been sent
	seen    bool   // the daemon has reported pairing under way
}

func newSetup() *setupState { return &setupState{} }

const (
	maxAddressLen  = 64
	setupTitle     = "Hue bridge setup"
	msgDiscovering = "Looking for a Hue bridge on this network…"
	msgPressButton = "Press the round link button on top of the bridge."
)

// deviceType names this picker to the bridge, in Hue's app#device form.
func deviceType() string {
	host, _ := os.Hostname()
	if host == "" {
		host = "linux"
	}
	if len(host) > 19 {
		host = host[:19]
	}
	return "huelight#" + host
}

// openHueConfigCandidates lists where the OpenHue CLI's configuration may
// be, most specific first: the CLI itself reads only the first entry when
// XDG_CONFIG_HOME is set and otherwise only the last.
func openHueConfigCandidates() []string {
	home, _ := os.UserHomeDir()
	var out []string
	if x := os.Getenv("XDG_CONFIG_HOME"); x != "" {
		out = append(out, filepath.Join(x, "openhue", "config.yaml"))
	}
	return append(out, filepath.Join(home, ".config", "openhue", "config.yaml"), filepath.Join(home, ".openhue", "config.yaml"))
}

// openHueConfigPath is where the CLI would write its configuration.
func openHueConfigPath() string {
	if x := os.Getenv("XDG_CONFIG_HOME"); x != "" {
		return filepath.Join(x, "openhue", "config.yaml")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".openhue", "config.yaml")
}

// saveOpenHueConfig writes the bridge and key in the CLI's format: into an
// existing configuration file if there is one, else where the CLI would
// create it. Writing through an existing path keeps any symlink in place.
func saveOpenHueConfig(ip, key string) (string, error) {
	path := ""
	for _, c := range openHueConfigCandidates() {
		if _, err := os.Stat(c); err == nil {
			path = c
			break
		}
	}
	if path == "" {
		path = openHueConfigPath()
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	data := fmt.Sprintf("bridge: %s\nkey: %s\n", ip, key)
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		return "", err
	}
	return path, nil
}

func allowedAddressRune(r rune) bool {
	return r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r == '.' || r == ':' || r == '-'
}

// ---- Update ----

// beginPairing asks the daemon to find a bridge and pair with it.
func (m *Model) beginPairing() {
	m.setup.started = true
	m.send(Command{Cmd: cmdPair})
}

// onSetupState follows the daemon's pairing. Once a run has been seen and
// the bridge is open, setup is done; the note says where the key went.
func (m *Model) onSetupState(st State) {
	s := m.setup
	if st.Pairing != "" {
		s.seen = true
	}
	if s.seen && st.Pairing == "" && st.Bridge == bridgeOK {
		m.setup = nil
		m.paired = true
		m.note = st.PairNote
	}
}

func (m Model) onSetupKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	s := m.setup
	busy := m.st.Pairing == pairDiscovering || m.st.Pairing == pairButton
	switch msg.String() {
	case "ctrl+c":
		return m, tea.Quit
	case "esc":
		if busy {
			m.send(Command{Cmd: cmdPair, Cancel: true})
			return m, nil
		}
		return m, tea.Quit
	case "enter":
		if busy {
			return m, nil
		}
		ip := strings.TrimSpace(s.ip)
		if ip == "" {
			ip = m.st.PairBridge // the one found or tried last
		}
		s.started = true
		m.send(Command{Cmd: cmdPair, Bridge: ip})
		return m, nil
	case "backspace":
		if !busy && s.ip != "" {
			s.ip = s.ip[:len(s.ip)-1]
		}
		return m, nil
	}
	if !busy && msg.Type == tea.KeyRunes && !msg.Alt {
		for _, r := range msg.Runes {
			if allowedAddressRune(r) && len(s.ip) < maxAddressLen {
				s.ip += string(r)
			}
		}
	}
	return m, nil
}

// ---- View ----

func (m Model) setupView() string {
	s, st := m.setup, m.st
	field := s.ip
	if field == "" {
		field = st.PairBridge
	}
	cursor := sAccent.Render("▏")
	hint := "Enter pairs · Esc quits"
	var message string
	switch {
	case m.linkErr != "":
		message = "Cannot reach the huelight daemon: " + m.linkErr
	case !m.linked:
		message = "Connecting to the huelight daemon…"
	case st.Pairing == pairDiscovering:
		message = msgDiscovering
		field = sDim.Render("searching…")
		hint = "Esc stops"
	case st.Pairing == pairButton:
		message = fmt.Sprintf("%s Waiting… %ds", msgPressButton, st.PairWait)
		hint = "Esc stops waiting"
	case st.Pairing == pairFailed:
		message = st.PairNote + " Type the address and press Enter to try again."
		field += cursor
	default:
		message = "Press Enter to look for a bridge, or type its address."
		field += cursor
	}
	body := lipgloss.NewStyle().Width(contentW)
	parts := []string{
		sBold.Render(setupTitle),
		"",
		body.Render(message),
		"",
		sDim.Render("Bridge address") + "  " + field,
		"",
		sDim.Render(hint),
	}
	frame := lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(dim).Padding(0, 1).Width(contentW + 2)
	return frame.Render(strings.Join(parts, "\n"))
}

var errNoConfig = errors.New("no OpenHue configuration found")
