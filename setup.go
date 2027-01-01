package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	openhue "github.com/openhue/openhue-go"
)

// First run: the picker has no key for a bridge yet. It looks for one on the
// network (or takes an address), waits for the link button, and writes the
// key where the OpenHue CLI keeps its configuration, so this one step also
// sets up the CLI, the knob scripts and the shell panel.

type setupPhase int

const (
	setupDiscover setupPhase = iota // looking for a bridge on the network
	setupEnterIP                    // waiting for an address, or for Enter
	setupPair                       // asking the bridge for a key once a second
)

type setupState struct {
	phase    setupPhase
	ip       string // the address field
	message  string
	attempts int
	seq      int // ties pairing replies to the current pairing run
}

const (
	pairAttempts   = 60 // one a second: the bridge accepts a press for 30 s
	maxAddressLen  = 64
	setupTitle     = "Hue bridge setup"
	msgDiscovering = "Looking for a Hue bridge on this network…"
	msgNotFound    = "No bridge answered. Type its IP address (the Hue app shows it under Settings › My Hue system › the bridge) and press Enter."
	msgPressButton = "Press the round link button on top of the bridge."
	msgGaveUp      = "The button was not pressed in time. Press Enter to try again."
)

type (
	discoverMsg struct {
		ip  string
		err error
	}
	pairMsg struct {
		seq   int
		key   string
		retry bool
		err   error
	}
)

func newSetup() *setupState { return &setupState{phase: setupDiscover, message: msgDiscovering} }

func discoverCmd() tea.Cmd {
	return func() tea.Msg {
		b, err := openhue.NewBridgeDiscovery(openhue.WithTimeout(3 * time.Second)).Discover()
		if err != nil {
			return discoverMsg{err: err}
		}
		return discoverMsg{ip: b.IpAddress}
	}
}

// pairCmd asks the bridge for a key once, after delay. The bridge answers
// "link button not pressed" until the button is pressed, which comes back
// with retry set.
func pairCmd(ip string, seq int, delay time.Duration) tea.Cmd {
	attempt := func() tea.Msg {
		a, err := openhue.NewAuthenticator(ip, openhue.WithDeviceType(deviceType()))
		if err != nil {
			return pairMsg{seq: seq, err: err}
		}
		key, retry, err := a.Authenticate()
		return pairMsg{seq: seq, key: key, retry: retry, err: err}
	}
	if delay <= 0 {
		return attempt
	}
	return tea.Tick(delay, func(time.Time) tea.Msg { return attempt() })
}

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

func (m Model) onSetupMsg(msg tea.Msg) (tea.Model, tea.Cmd) {
	s := m.setup
	switch msg := msg.(type) {
	case discoverMsg:
		if s.phase != setupDiscover {
			return m, nil
		}
		s.phase = setupEnterIP
		if msg.err != nil || msg.ip == "" {
			s.message = msgNotFound
			return m, nil
		}
		s.ip = msg.ip
		s.message = fmt.Sprintf("Found a bridge at %s. Press Enter to pair with it, or type another address.", msg.ip)
		return m, nil
	case pairMsg:
		if s.phase != setupPair || msg.seq != s.seq {
			return m, nil
		}
		switch {
		case msg.err == nil:
			return m.finishSetup(msg.key)
		case msg.retry:
			s.attempts++
			if s.attempts >= pairAttempts {
				s.phase = setupEnterIP
				s.message = msgGaveUp
				return m, nil
			}
			s.message = fmt.Sprintf("%s Waiting… %ds", msgPressButton, pairAttempts-s.attempts)
			return m, pairCmd(s.ip, s.seq, time.Second)
		default:
			s.phase = setupEnterIP
			s.message = "Could not pair: " + msg.err.Error() + ". Check the address and press Enter to try again."
			return m, nil
		}
	}
	return m, nil
}

// finishSetup stores the key and has the state machine open the bridge with it.
func (m Model) finishSetup(key string) (tea.Model, tea.Cmd) {
	s := m.setup
	path, err := saveOpenHueConfig(s.ip, key)
	if err != nil {
		s.phase = setupEnterIP
		s.message = "Paired, but could not save the configuration: " + err.Error()
		return m, nil
	}
	if _, err := newBridge(); err != nil {
		s.phase = setupEnterIP
		s.message = "Saved " + path + " but could not open the bridge: " + err.Error()
		return m, nil
	}
	m.setup = nil
	m.note = "Paired; configuration saved in " + path
	m.paired = true
	if m.link == nil {
		m.link = m.connect() // started with -setup: the daemon is reached only now
	}
	m.send(Command{Cmd: cmdReconnect})
	return m, nil
}

func (m Model) onSetupKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	s := m.setup
	switch msg.String() {
	case "ctrl+c":
		return m, tea.Quit
	case "esc":
		if s.phase == setupPair {
			s.phase, s.seq = setupEnterIP, s.seq+1
			s.message = "Pairing stopped. Press Enter to try again."
			return m, nil
		}
		return m, tea.Quit
	case "enter":
		if s.phase != setupEnterIP || strings.TrimSpace(s.ip) == "" {
			return m, nil
		}
		s.ip = strings.TrimSpace(s.ip)
		s.phase, s.attempts, s.seq = setupPair, 0, s.seq+1
		s.message = msgPressButton + " Waiting…"
		return m, pairCmd(s.ip, s.seq, 0)
	case "backspace":
		if s.phase == setupEnterIP && s.ip != "" {
			s.ip = s.ip[:len(s.ip)-1]
		}
		return m, nil
	}
	if s.phase == setupEnterIP && msg.Type == tea.KeyRunes && !msg.Alt {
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
	s := m.setup
	field := s.ip
	switch s.phase {
	case setupDiscover:
		field = sDim.Render("searching…")
	case setupEnterIP:
		field += sAccent.Render("▏")
	}
	hint := "Enter pairs · Esc quits"
	if s.phase == setupPair {
		hint = "Esc stops waiting"
	}
	body := lipgloss.NewStyle().Width(contentW)
	parts := []string{
		sBold.Render(setupTitle),
		"",
		body.Render(s.message),
		"",
		sDim.Render("Bridge address") + "  " + field,
		"",
		sDim.Render(hint),
	}
	frame := lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(dim).Padding(0, 1).Width(contentW + 2)
	return frame.Render(strings.Join(parts, "\n"))
}

var errNoConfig = errors.New("no OpenHue configuration found")
