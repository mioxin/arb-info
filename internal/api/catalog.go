package api

import (
	"encoding/json"
	"net/http"

	"github.com/mioxin/arb-info/internal/topology"
)

// Catalog serves the topology's presets and markets. The topology is
// fixed for the process, so both bodies are encoded once.
type Catalog struct {
	presets []byte
	markets []byte
}

type presetJSON struct {
	PresetVersion string   `json:"preset_version"`
	QuoteAssetID  string   `json:"quote_asset_id"`
	QuoteBudgets  []string `json:"quote_budgets"`
	FeeSource     string   `json:"fee_source"`
	ReviewedOn    string   `json:"reviewed_on"`
}

type marketJSON struct {
	Venue        string `json:"venue"`
	Instrument   string `json:"instrument"`
	BaseAssetID  string `json:"base_asset_id"`
	QuoteAssetID string `json:"quote_asset_id"`
	Mode         string `json:"mode"`
	Admitted     bool   `json:"admitted"`
}

type marketsJSON struct {
	CatalogVersion int64        `json:"catalog_version"`
	Markets        []marketJSON `json:"markets"`
}

// NewCatalog encodes the presets and markets of a loaded topology. A
// market's mode is the topology's; a live topology holds only admitted
// markets, so admitted is mode == "live".
func NewCatalog(topo topology.Config) (*Catalog, error) {
	presets := make([]presetJSON, 0, len(topo.Presets))
	for _, p := range topo.Presets {
		presets = append(presets, presetJSON{
			PresetVersion: p.Version, QuoteAssetID: topo.QuoteAssetID(), QuoteBudgets: p.Sizes,
			FeeSource: p.FeeSource, ReviewedOn: p.ReviewedOn,
		})
	}
	markets := marketsJSON{CatalogVersion: topo.CatalogVersion, Markets: []marketJSON{}}
	for _, a := range topo.Assets {
		for _, venue := range a.Venues {
			m := a.Markets[venue] // topology.Load requires a market per venue
			markets.Markets = append(markets.Markets, marketJSON{
				Venue: venue, Instrument: m.Instrument, BaseAssetID: m.BaseAssetID, QuoteAssetID: m.QuoteAssetID,
				Mode: topo.Mode, Admitted: topo.Mode == "live",
			})
		}
	}
	c := &Catalog{}
	var err error
	if c.presets, err = json.Marshal(presets); err != nil {
		return nil, err
	}
	if c.markets, err = json.Marshal(markets); err != nil {
		return nil, err
	}
	return c, nil
}

// Presets serves GET /v1/presets.
func (c *Catalog) Presets() http.Handler { return rawJSON(c.presets) }

// Markets serves GET /v1/markets.
func (c *Catalog) Markets() http.Handler { return rawJSON(c.markets) }

func rawJSON(body []byte) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(body)
	})
}

// Clock serves GET /v1/clock: the server's time in Unix milliseconds, so a
// client can judge expiry against the clock that decides it.
func Clock(now func() int64) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]int64{"now_ms": now()})
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
