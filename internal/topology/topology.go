// Package topology loads the deployment's engine layout: which assets are
// compared on which venue pair, under which fee presets and budget sizes.
// The engine host builds one engine per (asset, preset, size) from it, and
// the API validates view parameters against the same file, so both sides
// always agree on the set of presets and sizes.
package topology

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"github.com/mioxin/arb-info/internal/engine"
	"github.com/mioxin/arb-info/internal/pricing"
	"github.com/mioxin/arb-info/internal/signals"
)

// Config is the topology file.
type Config struct {
	Mode               string   `json:"mode"`
	ModelVersion       string   `json:"model_version"`
	CatalogVersion     int64    `json:"catalog_version"`
	MaxAgeMS           int64    `json:"max_age_ms"`
	MaxLegDifferenceMS int64    `json:"max_leg_difference_ms"`
	Assets             []Asset  `json:"assets"`
	Presets            []Preset `json:"presets"`
	Default            View     `json:"default_view"`
}

// Asset is one canonical base asset compared on exactly two venues.
type Asset struct {
	AssetID           string                   `json:"asset_id"`
	Venues            []string                 `json:"venues"`
	Markets           map[string]engine.Market `json:"markets"`
	PrefundedSellBase string                   `json:"prefunded_sell_base"`
}

// Preset is one immutable fee schedule with the budget sizes it is
// evaluated at.
type Preset struct {
	Version              string                      `json:"preset_version"`
	Sizes                []string                    `json:"sizes"`
	Fees                 map[string]engine.VenueFees `json:"fees"`
	ExecutionBufferQuote string                      `json:"execution_buffer_quote"`
	RebalancingQuote     string                      `json:"rebalancing_quote"`
}

// View selects one preset and one canonical budget size.
type View struct {
	PresetVersion  string `json:"preset_version"`
	RequestedQuote string `json:"requested_quote"`
}

// Key is the projection's view identity.
func (v View) Key() string { return v.PresetVersion + "|" + v.RequestedQuote }

// Load reads and validates a topology file.
func Load(path string) (Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("topology: read: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var c Config
	if err := dec.Decode(&c); err != nil {
		return Config{}, fmt.Errorf("topology: decode %s: %w", path, err)
	}
	if err := c.normalize(); err != nil {
		return Config{}, err
	}
	return c, nil
}

// normalize validates the file and canonicalizes every size so views
// compare as plain strings.
func (c *Config) normalize() error {
	switch {
	case c.Mode != "synthetic" && c.Mode != "live":
		return fmt.Errorf("topology: mode %q must be synthetic or live", c.Mode)
	case c.ModelVersion == "":
		return errors.New("topology: model_version is required")
	case len(c.Assets) == 0 || len(c.Presets) == 0:
		return errors.New("topology: at least one asset and one preset are required")
	}
	// Episode IDs and subjects use the partition, so two assets must never
	// share one ("a:b" and "a_b" do).
	partitions := map[string]bool{}
	for _, a := range c.Assets {
		p, err := signals.Partition(a.AssetID)
		if err != nil || partitions[p] {
			return fmt.Errorf("topology: asset %q is empty or shares its partition with another asset", a.AssetID)
		}
		partitions[p] = true
	}
	presets := map[string]bool{}
	for i := range c.Presets {
		p := &c.Presets[i]
		if p.Version == "" || presets[p.Version] {
			return fmt.Errorf("topology: preset version %q is empty or repeated", p.Version)
		}
		presets[p.Version] = true
		if len(p.Sizes) == 0 {
			return fmt.Errorf("topology: preset %s has no sizes", p.Version)
		}
		sizes := map[string]bool{}
		for j, s := range p.Sizes {
			canon, err := pricing.CanonicalPositive(s)
			if err != nil || sizes[canon] {
				return fmt.Errorf("topology: preset %s size %q is invalid or repeated", p.Version, s)
			}
			sizes[canon] = true
			p.Sizes[j] = canon
		}
	}
	def, err := c.Resolve(c.Default.PresetVersion, c.Default.RequestedQuote)
	if err != nil {
		return fmt.Errorf("topology: default_view: %w", err)
	}
	c.Default = def
	return nil
}

// ErrUnknownView reports a preset or size outside the topology.
var ErrUnknownView = errors.New("unknown preset or size")

// Resolve validates view parameters. An empty parameter selects the
// default view's value; a size is compared in canonical form.
func (c Config) Resolve(preset, size string) (View, error) {
	if preset == "" {
		preset = c.Default.PresetVersion
	}
	if size == "" {
		size = c.Default.RequestedQuote
	}
	canon, err := pricing.CanonicalPositive(size)
	if err != nil {
		return View{}, fmt.Errorf("%w: size %q", ErrUnknownView, size)
	}
	for _, p := range c.Presets {
		if p.Version != preset {
			continue
		}
		for _, s := range p.Sizes {
			if s == canon {
				return View{PresetVersion: preset, RequestedQuote: canon}, nil
			}
		}
		return View{}, fmt.Errorf("%w: size %q for preset %s", ErrUnknownView, size, preset)
	}
	return View{}, fmt.Errorf("%w: preset %q", ErrUnknownView, preset)
}

// Instance is one engine of the topology.
type Instance struct {
	AssetID   string
	Partition string
	View      View
	Config    engine.Config
}

// Instances expands the topology into one engine configuration per
// (asset, preset, size). The episode prefix makes episode IDs unique across
// engines and across processes with different epochs; clock is the shared
// time source of the host.
func (c Config) Instances(epoch string, clock func() int64) ([]Instance, error) {
	if epoch == "" || clock == nil {
		return nil, errors.New("topology: epoch and clock are required")
	}
	var out []Instance
	for _, a := range c.Assets {
		partition, err := signals.Partition(a.AssetID)
		if err != nil {
			return nil, err
		}
		for _, p := range c.Presets {
			for _, size := range p.Sizes {
				cfg := engine.Config{
					Epoch:                epoch,
					EpisodePrefix:        epoch + "." + partition + "." + p.Version + "." + size,
					Mode:                 c.Mode,
					ModelVersion:         c.ModelVersion,
					PresetVersion:        p.Version,
					CatalogVersion:       c.CatalogVersion,
					Venues:               a.Venues,
					Markets:              a.Markets,
					Fees:                 p.Fees,
					RequestedQuote:       size,
					ExecutionBufferQuote: p.ExecutionBufferQuote,
					RebalancingQuote:     p.RebalancingQuote,
					PrefundedSellBase:    a.PrefundedSellBase,
					MaxAgeMS:             c.MaxAgeMS,
					MaxLegDifferenceMS:   c.MaxLegDifferenceMS,
					Clock:                clock,
				}
				if _, err := engine.New(cfg); err != nil {
					return nil, fmt.Errorf("topology: asset %s preset %s size %s: %w", a.AssetID, p.Version, size, err)
				}
				out = append(out, Instance{
					AssetID:   a.AssetID,
					Partition: partition,
					View:      View{PresetVersion: p.Version, RequestedQuote: size},
					Config:    cfg,
				})
			}
		}
	}
	return out, nil
}
