package formats

import (
	"fmt"

	"github.com/mioxin/arb-info/internal/archive"
	"github.com/mioxin/arb-info/internal/marketdata/bitget"
	"github.com/mioxin/arb-info/internal/marketdata/bybit"
	"github.com/mioxin/arb-info/internal/marketdata/l2"
	"github.com/mioxin/arb-info/internal/marketdata/okx"
)

// NewReducer builds an empty reducer of a native venue format from the
// stream identity. binance-depth-v1 is built by its own config (it also
// carries a buffer limit) and is not listed here.
func NewReducer(format string, cfg l2.Config) (archive.Reducer, error) {
	switch format {
	case okx.FormatBooks:
		return okx.NewReducer(okx.New(cfg)), nil
	case bitget.FormatBooks:
		return bitget.NewReducer(bitget.New(cfg)), nil
	case bybit.FormatOrderbook:
		return bybit.NewReducer(bybit.New(bybit.Config(cfg))), nil
	}
	return nil, fmt.Errorf("formats: no native reducer for format %q", format)
}
