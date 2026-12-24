// Package loadprofile reads the load profile (qa/load/profile.yaml) and
// expands it into the configuration files of the services under load. The
// profile fixes the offered load, the pass rules and the recovery targets
// before a run, so every field is required and an unknown one is refused.
package loadprofile

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/mioxin/arb-info/internal/topology"
)

// Profile is the profile file. A pointer marks a value that may be null
// until it is known; a run that needs it is refused until then.
type Profile struct {
	Version     int         `yaml:"version"`
	Label       string      `yaml:"label"` // synthetic or live
	Environment Environment `yaml:"environment"`
	Clocks      Clocks      `yaml:"clocks"`
	Input       Input       `yaml:"input"`
	Presets     Presets     `yaml:"presets"`
	Engines     int         `yaml:"engines"`
	Clients     Clients     `yaml:"clients"`
	Functional  Functional  `yaml:"functional"`
	Ramp        Ramp        `yaml:"ramp"`
	Overload    Overload    `yaml:"overload"`
	Burst       Burst       `yaml:"burst"`
	Soak        Soak        `yaml:"soak"`
	Rules       Rules       `yaml:"rules"`
	Recovery    Recovery    `yaml:"recovery"`

	// base is the topology named by Input.Fees, the source of the market
	// rules and the fee schedule.
	base topology.Config
}

// Environment states where the system and its clients run. The threads
// bound the CPU of each side.
type Environment struct {
	Site           string  `yaml:"site"`
	Region         *string `yaml:"region"`
	ClientLocation string  `yaml:"client_location"`
	SystemThreads  int     `yaml:"system_threads"`
	ClientThreads  int     `yaml:"client_threads"`
}

// Clocks states whose clock stamps the source time, and what is required
// of the machine's own clock.
type Clocks struct {
	Source              string `yaml:"source"`
	RequireSynchronized bool   `yaml:"require_synchronized"`
	MaxOffsetMS         int64  `yaml:"max_offset_ms"`
}

// Input is the offered market data: every asset on every venue.
type Input struct {
	Venues      []string `yaml:"venues"`
	Assets      int      `yaml:"assets"`
	DepthLevels int      `yaml:"depth_levels"`
	Mid         string   `yaml:"mid"`
	// BandTicks is the farthest a mid walks from its centre.
	BandTicks     int64       `yaml:"band_ticks"`
	QuantityScale int64       `yaml:"quantity_scale"`
	Opportunity   Opportunity `yaml:"opportunity"`
	Seed          uint64      `yaml:"seed"`
	Faults        Faults      `yaml:"faults"`
	MaxAgeMS      int64       `yaml:"max_age_ms"`
	MaxLegDiffMS  int64       `yaml:"max_leg_difference_ms"`
	SellReserve   string      `yaml:"prefunded_sell_base"`
	Fees          string      `yaml:"fees"`
}

// Opportunity keeps Share of the assets profitable at any time. While an
// asset is open, the centres of its venues' mids lie GapTicks apart, in the
// order of Input.Venues, so every venue pair is profitable.
type Opportunity struct {
	Share       float64       `yaml:"share"`
	RotateEvery time.Duration `yaml:"rotate_every"`
	GapTicks    int64         `yaml:"gap_ticks"`
}

// Faults are the disturbances every market goes through.
type Faults struct {
	ReconnectEvery time.Duration `yaml:"reconnect_every"`
	SyncFor        time.Duration `yaml:"sync_for"`
	GapEvery       time.Duration `yaml:"gap_every"`
	GapRecoveryMax time.Duration `yaml:"gap_recovery_max"`
	DuplicateEvery time.Duration `yaml:"duplicate_every"` // 0s: never
}

// Presets is the number of fee presets and the sizes each is priced at.
type Presets struct {
	Count int      `yaml:"count"`
	Sizes []string `yaml:"sizes"`
}

// Clients are the measuring clients.
type Clients struct {
	WebSocket    int           `yaml:"websocket"`
	PerAccount   int           `yaml:"per_account"`
	Browser      int           `yaml:"browser"`
	Slow         int           `yaml:"slow"` // of WebSocket
	RestEvery    time.Duration `yaml:"rest_every"`
	Filters      string        `yaml:"filters"`
	ReloginEvery time.Duration `yaml:"relogin_every"`
}

// Functional is the short run at the floor of the ramp that shows on every
// pull request that the tool and the system work, without a latency verdict.
// Its input has fewer assets, because a hosted runner has to carry the
// system, the clients and the browser at once.
type Functional struct {
	Duration         time.Duration `yaml:"duration"`
	ReloginEvery     time.Duration `yaml:"relogin_every"`     // instead of the clients'
	Assets           int           `yaml:"assets"`            // instead of the input's
	OpportunityShare float64       `yaml:"opportunity_share"` // instead of the input's
}

// ForFunctional is the profile of a functional run: p with the smaller
// input.
func (p Profile) ForFunctional() Profile {
	p.Input.Assets, p.Input.Opportunity.Share = p.Functional.Assets, p.Functional.OpportunityShare
	return p
}

// Ramp raises the rate of every market step by step. The ceiling is the
// highest step that passes and then holds RepeatLast repeats. It meets the
// goal at Goal or above with CPUFree of the CPU left.
type Ramp struct {
	UpdatesPerS []int         `yaml:"updates_per_s"`
	Step        time.Duration `yaml:"step"`
	RepeatLast  int           `yaml:"repeat_last"`
	Floor       int           `yaml:"floor"`
	Goal        int           `yaml:"goal"`
	CPUFree     float64       `yaml:"cpu_free"`
}

// Overload offers Factor times the measured ceiling.
type Overload struct {
	Factor   float64       `yaml:"factor"`
	Duration time.Duration `yaml:"duration"`
}

// Burst raises each venue to its documented rate and Share of the assets to
// an opportunity, for Duration in every Every, for Total.
type Burst struct {
	UpdatesPerS map[string]int `yaml:"updates_per_s"`
	Share       float64        `yaml:"share"`
	Duration    time.Duration  `yaml:"duration"`
	Every       time.Duration  `yaml:"every"`
	Total       time.Duration  `yaml:"total"`
}

// Soak is the long run at one rate.
type Soak struct {
	UpdatesPerS *int          `yaml:"updates_per_s"`
	Warmup      time.Duration `yaml:"warmup"`
	Window      time.Duration `yaml:"window"`
	Total       time.Duration `yaml:"total"`
}

// Rules decide whether a run passes; docs/operations/targets.md explains
// each of them.
type Rules struct {
	P95MS             int64         `yaml:"p95_ms"`
	ReportShareMS     int64         `yaml:"report_share_ms"`
	InputRateMin      float64       `yaml:"input_rate_min"`
	MergedMax         float64       `yaml:"merged_max"`
	UnexplainedDrops  int           `yaml:"unexplained_drops"`
	BacklogAge        BacklogAge    `yaml:"backlog_age"`
	BurstRecovery     time.Duration `yaml:"burst_recovery"`
	SamplesMin        float64       `yaml:"samples_min"`
	CurrentShareMin   float64       `yaml:"current_share_min"`
	CoverageLossExtra float64       `yaml:"coverage_loss_extra"`
	HeartbeatHoleMax  time.Duration `yaml:"heartbeat_hole_max"`
	Restarts          int           `yaml:"restarts"`
	MemoryGrowthMax   float64       `yaml:"memory_growth_max"`
	PruningSeen       bool          `yaml:"pruning_seen"`
}

// BacklogAge bounds the age of the oldest unhandled message of a consumer:
// above Max for at most Tolerated, and never above WindowShareMax of the
// time the stream keeps messages.
type BacklogAge struct {
	Max            time.Duration `yaml:"max"`
	Tolerated      time.Duration `yaml:"tolerated"`
	WindowShareMax float64       `yaml:"window_share_max"`
}

// Recovery holds the recovery targets.
type Recovery struct {
	RPO            time.Duration `yaml:"rpo"`
	RTO            time.Duration `yaml:"rto"`
	RTOScripted    time.Duration `yaml:"rto_scripted"`
	ArchiveTimeout time.Duration `yaml:"archive_timeout"`
}

// Load reads and validates the profile at path. The files it depends on,
// catalog.yaml and the fee topology, are found from the repository root.
func Load(root, path string) (Profile, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Profile{}, fmt.Errorf("load profile: %w", err)
	}
	p, err := parse(raw)
	if err != nil {
		return Profile{}, fmt.Errorf("load profile %s: %w", path, err)
	}
	if p.base, err = topology.Load(filepath.Join(root, p.Input.Fees)); err != nil {
		return Profile{}, fmt.Errorf("load profile %s: fees: %w", path, err)
	}
	approved, err := approvedVenues(filepath.Join(root, "catalog.yaml"))
	if err != nil {
		return Profile{}, fmt.Errorf("load profile %s: %w", path, err)
	}
	if err := p.validate(approved); err != nil {
		return Profile{}, fmt.Errorf("load profile %s:\n%w", path, err)
	}
	return p, nil
}

func parse(raw []byte) (Profile, error) {
	var p Profile
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&p); err != nil {
		return Profile{}, err
	}
	if err := dec.Decode(new(yaml.Node)); !errors.Is(err, io.EOF) {
		return Profile{}, errors.New("more than one YAML document")
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return Profile{}, err
	}
	return p, errors.Join(missing(doc.Content[0], reflect.TypeFor[Profile](), "")...)
}

// missing reports every field of the struct type t that the mapping leaves
// out, or sets to null although it is not a pointer. Decoding would turn
// both into a zero, which some rules allow.
func missing(mapping *yaml.Node, t reflect.Type, prefix string) []error {
	values := map[string]*yaml.Node{}
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		values[mapping.Content[i].Value] = mapping.Content[i+1]
	}
	var errs []error
	for field := range t.Fields() {
		name := field.Tag.Get("yaml")
		if name == "" {
			continue
		}
		value, ok := values[name]
		switch {
		case !ok || (value.Tag == "!!null" && field.Type.Kind() != reflect.Pointer):
			errs = append(errs, fmt.Errorf("%s%s is missing", prefix, name))
		case field.Type.Kind() == reflect.Struct:
			errs = append(errs, missing(value, field.Type, prefix+name+".")...)
		}
	}
	return errs
}

// approvedVenues reads the venues admitted for live data.
func approvedVenues(catalog string) ([]string, error) {
	raw, err := os.ReadFile(catalog)
	if err != nil {
		return nil, err
	}
	var c struct {
		Approved []string `yaml:"approved_live_venues"`
	}
	if err := yaml.Unmarshal(raw, &c); err != nil {
		return nil, fmt.Errorf("%s: %w", catalog, err)
	}
	return c.Approved, nil
}
