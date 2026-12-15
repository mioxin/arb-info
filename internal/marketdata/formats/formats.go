// Package formats is the registry of every archive format this build can
// replay. It is a leaf package, so replay tools link only the reducers,
// not the market-data runtime.
package formats

import (
	"github.com/mioxin/arb-info/internal/archive"
	"github.com/mioxin/arb-info/internal/marketdata/bitget"
	"github.com/mioxin/arb-info/internal/marketdata/bybit"
	"github.com/mioxin/arb-info/internal/marketdata/okx"
)

// Registry returns the archive formats this build can restore.
func Registry() archive.Formats {
	return archive.NewFormats(archive.BinanceDepth, bybit.OrderbookFormat, okx.BooksFormat, bitget.BooksFormat)
}
