package main

import (
	"context"
	"errors"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

type setCall struct {
	room string
	o    SetOpts
}

// runSender feeds the edits to a sender with no pacing and returns what it
// asked the bridge for and what it reported, in order.
func runSender(t *testing.T, fail int, edits ...roomEdit) ([]setCall, []sentMsg) {
	t.Helper()
	var calls []setCall
	var out []sentMsg
	s := newSender(func(_ *Bridge, _ context.Context, room string, o SetOpts) error {
		calls = append(calls, setCall{room, o})
		if len(calls) <= fail {
			return errors.New("bridge away")
		}
		return nil
	}, func(msg tea.Msg) { out = append(out, msg.(sentMsg)) })
	s.spacing, s.retryDelay = 0, 0
	for _, e := range edits {
		s.push(e)
	}
	s.close()
	s.run()
	return calls, out
}

func TestSenderMergesARoomsEditsIntoOneWrite(t *testing.T) {
	calls, out := runSender(t, 0,
		roomEdit{room: "Basement", gen: 1, want: partial{colour: true, power: true, lights: lights{hue: 200, sat: 1, light: 0.5, on: true}}},
		roomEdit{room: "Basement", gen: 2, want: partial{bright: true, power: true, lights: lights{brightness: 40, on: true}}},
		roomEdit{room: "Basement", gen: 3, want: partial{colour: true, bright: true, power: true, lights: lights{hue: 120, sat: 1, light: 0.5, brightness: 40, on: true}}},
	)
	if len(calls) != 1 || calls[0].room != "Basement" || calls[0].o.Colour == nil || calls[0].o.Brightness != 40 {
		t.Fatalf("writes: %+v", calls)
	}
	if h, _, _ := rgbToHSL(*calls[0].o.Colour); int(h+0.5) != 120 {
		t.Fatalf("the later colour should win: hue %.0f", h)
	}
	if len(out) != 3 || out[0].gen != 1 || out[2].gen != 3 || out[2].err != nil || !out[2].carried.colour || !out[2].carried.bright {
		t.Fatalf("reports: %+v", out)
	}
}

func TestSenderKeepsRoomsInOrder(t *testing.T) {
	calls, out := runSender(t, 0,
		roomEdit{room: "Basement", gen: 1, want: partial{bright: true, power: true, lights: lights{brightness: 30, on: true}}},
		roomEdit{room: "Kitchen", gen: 2, want: partial{bright: true, power: true, lights: lights{brightness: 70, on: true}}},
		roomEdit{room: "Basement", gen: 3, want: partial{bright: true, power: true, lights: lights{brightness: 60, on: true}}},
	)
	if len(calls) != 2 || calls[0].room != "Basement" || calls[0].o.Brightness != 60 || calls[1].room != "Kitchen" || calls[1].o.Brightness != 70 {
		t.Fatalf("writes: %+v", calls)
	}
	if len(out) != 3 || out[0].room != "Basement" || out[1].gen != 3 || out[2].room != "Kitchen" {
		t.Fatalf("reports: %+v", out)
	}
}

func TestSenderOffGoesAlone(t *testing.T) {
	calls, out := runSender(t, 0,
		roomEdit{room: "Basement", gen: 1, want: partial{colour: true, power: true, lights: lights{hue: 200, sat: 1, light: 0.5, on: false}}},
	)
	if len(calls) != 1 || !calls[0].o.Off || calls[0].o.Colour != nil {
		t.Fatalf("writes: %+v", calls)
	}
	if c := out[0].carried; !c.power || c.on || c.colour {
		t.Fatalf("Off should carry only power: %+v", c)
	}
}

func TestSenderRetriesOnce(t *testing.T) {
	e := roomEdit{room: "Basement", gen: 1, want: partial{bright: true, power: true, lights: lights{brightness: 30, on: true}}}
	calls, out := runSender(t, 1, e)
	if len(calls) != 2 || len(out) != 1 || out[0].err != nil {
		t.Fatalf("one failure should be retried and succeed: calls=%d out=%+v", len(calls), out)
	}
	calls, out = runSender(t, 2, e)
	if len(calls) != 2 || len(out) != 1 || out[0].err == nil {
		t.Fatalf("two failures should be reported: calls=%d out=%+v", len(calls), out)
	}
}

func TestSenderDefaultWhiteIsATemperature(t *testing.T) {
	calls, _ := runSender(t, 0,
		roomEdit{room: "Basement", gen: 1, want: partial{colour: true, power: true, lights: lights{hue: 39, sat: 1, light: 0.74, white: true, on: true}}},
	)
	if len(calls) != 1 || calls[0].o.Mirek != defaultMirek || calls[0].o.Colour != nil {
		t.Fatalf("writes: %+v", calls)
	}
}

func TestSenderPushNeverBlocks(t *testing.T) {
	// The model pushes from the update loop, which must stay free to take
	// results, so a push returns at once however many edits are waiting.
	s := newSender(func(*Bridge, context.Context, string, SetOpts) error { return nil }, func(tea.Msg) {})
	done := make(chan struct{})
	go func() {
		for i := 0; i < 10000; i++ {
			s.push(roomEdit{room: "Basement", gen: i, want: partial{bright: true, lights: lights{brightness: i % 100}}})
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("push blocked")
	}
	s.mu.Lock()
	n := len(s.queue)
	s.mu.Unlock()
	if n != 1 {
		t.Fatalf("one room, one batch: %d", n)
	}
}
