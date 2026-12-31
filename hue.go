package main

import (
	"context"
	"crypto/tls"
	"fmt"
	"math"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	openhue "github.com/openhue/openhue-go"
	"gopkg.in/yaml.v3"
)

// Bridge talks to the Hue bridge through openhue-go, the library behind the
// OpenHue CLI, with the CLI's own configuration (bridge address and key).
type Bridge struct {
	home  *openhue.Home
	mu    sync.Mutex
	rooms map[string]roomInfo
	names []string
}

type roomInfo struct {
	id, grouped, colourLight string
}

func loadOpenHueConfig() (bridge, key string, err error) {
	for _, path := range openHueConfigCandidates() {
		data, rerr := os.ReadFile(path)
		if rerr != nil {
			continue
		}
		var raw map[string]any
		if yerr := yaml.Unmarshal(data, &raw); yerr != nil {
			return "", "", fmt.Errorf("%s: %w", path, yerr)
		}
		for k, v := range raw {
			s, _ := v.(string)
			switch strings.ToLower(k) {
			case "bridge":
				bridge = s
			case "key":
				key = s
			}
		}
		if bridge != "" && key != "" {
			return bridge, key, nil
		}
		return "", "", fmt.Errorf("%w: %s has no bridge and key", errNoConfig, path)
	}
	return "", "", errNoConfig
}

func newBridge() (*Bridge, error) {
	ip, key, err := loadOpenHueConfig()
	if err != nil {
		return nil, err
	}
	// Hue bridges serve a self-signed certificate, as the CLI also accepts.
	client := &http.Client{
		Timeout:   8 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}},
	}
	home, err := openhue.NewHome(ip, key, openhue.WithCustomHTTPClient(client))
	if err != nil {
		return nil, err
	}
	return &Bridge{home: home, rooms: map[string]roomInfo{}}, nil
}

// refreshRooms maps room names to their grouped light and first colour light.
func (b *Bridge) refreshRooms(ctx context.Context) error {
	rooms, err := b.home.GetRooms(ctx)
	if err != nil {
		return err
	}
	lights, err := b.home.GetLights(ctx)
	if err != nil {
		return err
	}
	lightIDs := make([]string, 0, len(lights))
	for id := range lights {
		lightIDs = append(lightIDs, id)
	}
	sort.Strings(lightIDs)
	next := map[string]roomInfo{}
	var names []string
	for id, r := range rooms {
		info := roomInfo{id: id}
		for _, s := range r.Services {
			if s.Rtype == openhue.ResourceIdentifierRtypeGroupedLight {
				info.grouped = s.Rid
			}
		}
		owners := map[string]bool{}
		for _, c := range r.Children {
			owners[c.Rid] = true
		}
		for _, lid := range lightIDs {
			l := lights[lid]
			if owners[l.Owner.Rid] && l.Color != nil && l.Color.Xy != nil {
				info.colourLight = lid
				break
			}
		}
		name := r.Metadata.Name
		if len(name) > 64 {
			name = name[:64]
		}
		if name == "" || info.grouped == "" {
			continue
		}
		next[name] = info
		names = append(names, name)
	}
	sort.Strings(names)
	b.mu.Lock()
	b.rooms, b.names = next, names
	b.mu.Unlock()
	return nil
}

func (b *Bridge) Rooms(ctx context.Context) ([]string, error) {
	if err := b.refreshRooms(ctx); err != nil {
		return nil, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.names...), nil
}

func (b *Bridge) room(ctx context.Context, name string) (roomInfo, error) {
	b.mu.Lock()
	info, ok := b.rooms[name]
	b.mu.Unlock()
	if ok {
		return info, nil
	}
	if err := b.refreshRooms(ctx); err != nil {
		return roomInfo{}, err
	}
	b.mu.Lock()
	info, ok = b.rooms[name]
	b.mu.Unlock()
	if !ok {
		return roomInfo{}, fmt.Errorf("no room named %q", name)
	}
	return info, nil
}

// SetOpts is one request to a room: off, or on with any of colour,
// colour temperature and brightness (0 leaves brightness alone).
type SetOpts struct {
	Off        bool
	Colour     *RGB
	Mirek      int
	Brightness int
}

func (b *Bridge) Set(ctx context.Context, name string, o SetOpts) error {
	info, err := b.room(ctx, name)
	if err != nil {
		return err
	}
	put := openhue.GroupedLightPut{}
	if o.Off {
		put.On = &openhue.On{On: false}
	} else {
		put.On = &openhue.On{On: true}
		if o.Colour != nil {
			x, y := rgbToXY(*o.Colour)
			put.Color = &openhue.Color{Xy: openhue.GamutPosition{X: float32(x), Y: float32(y)}}
		}
		if o.Mirek > 0 {
			m := o.Mirek
			put.ColorTemperature = &openhue.ColorTemperature{Mirek: &m}
		}
		if o.Brightness > 0 {
			put.Dimming = &openhue.Dimming{Brightness: float32(o.Brightness)}
		}
	}
	return b.home.UpdateGroupedLight(ctx, info.grouped, put)
}

type RoomState struct {
	On         bool
	Brightness int
	X, Y       float64
	HasXY      bool
	Mirek      int // the colour temperature the light is at, 0 when it shows an xy colour
}

// Read fetches the room's grouped light; with full, also the colour of its
// first colour-capable light.
func (b *Bridge) Read(ctx context.Context, name string, full bool) (RoomState, error) {
	info, err := b.room(ctx, name)
	if err != nil {
		return RoomState{}, err
	}
	gl, err := b.home.GetGroupedLightById(ctx, info.grouped)
	if err != nil {
		return RoomState{}, err
	}
	st := RoomState{On: gl.On != nil && gl.On.On}
	if gl.Dimming != nil {
		st.Brightness = int(math.Round(float64(gl.Dimming.Brightness)))
	}
	if full && info.colourLight != "" {
		// A failed colour read fails the whole read, so the caller keeps
		// asking for a full one instead of settling for power and brightness.
		l, err := b.home.GetLightById(ctx, info.colourLight)
		if err != nil {
			return RoomState{}, err
		}
		if l.Color != nil && l.Color.Xy != nil {
			st.X, st.Y, st.HasXY = float64(l.Color.Xy.X), float64(l.Color.Xy.Y), true
		}
		if l.ColorTemperature != nil && l.ColorTemperature.Mirek != nil {
			st.Mirek = int(*l.ColorTemperature.Mirek)
		}
	}
	return st, nil
}
