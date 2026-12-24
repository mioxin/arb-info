# Configuration files

Three JSON files describe what the system collects and calculates. Working samples are in `deploy/`; the services find them through [environment variables](configuration.md).

| File | Variable | Read by | Sample |
| --- | --- | --- | --- |
| Feeds | `MARKET_FEEDS` | `market-data` | [deploy/feeds/demo.json](../../deploy/feeds/demo.json) |
| Topology | `TOPOLOGY_FILE` | `arbitrage-engine`, `api` | [deploy/topology/demo.json](../../deploy/topology/demo.json) |
| Partitions | `PARTITIONS_FILE` | `arbitrage-engine` | [deploy/partitions/demo.json](../../deploy/partitions/demo.json) |

All three are read once at start. An invalid file stops the start with an error that names the field or the market.

```mermaid
flowchart LR
  feeds["Feeds file<br/>markets to collect"] -->|configures| md[market-data]
  topo["Topology file<br/>assets, fees, sizes"] -->|configures| eng[arbitrage-engine]
  topo -->|configures| api[api]
  parts["Partitions file<br/>asset to engine"] -->|assigns work to| eng
  md -->|book states| eng
```

The files must agree with each other:

- An asset in the topology needs a feed for each of its venues. A missing feed is not an error: the pair never gives a signal.
- The partitions file must name exactly the assets of the topology.
- The engines and the API must use the same topology file.
- The topology and partitions files refuse unknown fields. Roll out, and roll back, such a file together with the programs that read it.
- The feeds file ignores unknown fields. A misspelled optional field therefore has no effect and gives no error.

## Feeds file

| Field | Meaning |
| --- | --- |
| `mode` | Must be `synthetic`. Real venues are not admitted yet, see [Market admission](../market-admission.md) |
| `catalog_version` | Version of the market catalog, copied into each book state |
| `max_age_ms` | Age at which a silent book is no longer ready. Must be above 0 |
| `markets[]` | At least one market. The pair of `exchange` and `instrument` must be unique |

Each market:

| Field | Required | Meaning |
| --- | --- | --- |
| `exchange`, `instrument` | Yes | Venue and trading pair, for example `binance` and `BTC/USDT` |
| `asset_id` | Yes | Asset that decides the partition, for example `synthetic:BTC` |
| `base_asset_id`, `quote_asset_id` | For signals | Identity of both assets. They must equal those of the topology, otherwise the engine rejects the book |
| `format` | No | Message format: `binance-depth-v1` (default), `bybit-orderbook-v1`, `okx-books-v1` or `bitget-books-v1` |
| `symbol` | With the last three formats only | Name of the pair at the venue, for example `BTC-USDT` |
| `synthetic` | For useful data | Shape of the generated stream, below |

Within one deployment a market belongs into one feeds file only. Two processes that collect the same market would publish two competing books. A Go test checks the files in this repository; nothing checks it at run time.

### Generated stream

| Field of `synthetic` | Meaning |
| --- | --- |
| `seed` | Start of the random numbers |
| `rate_per_second` | Updates per second |
| `mid_cents`, `tick_cents` | Start price and price step, in cents |
| `levels` | Price levels on each side |
| `reconnect_every`, `sync_for` | How often a lost connection is simulated, and how long the book then stays without a snapshot. Durations such as `40s` |
| `gap_every` | How often an update is left out |
| `duplicate_every` | Every n-th record is repeated. `0` means 50, a negative number means never |
| `band_ticks` | Keeps the price within this distance of its start |
| `quantity_scale` | Multiplies each quantity |
| `opportunity` | Moves prices apart for some assets in turn: `assets`, `index`, `open`, `rotate_every` (at least 1 s), `shift_ticks`. Needs `band_ticks` |
| `burst` | Raises the rate at intervals: `rate_per_second`, `open`, `duration` (at least 1 s), `every` (longer than `duration`) |
| `phase` | From 0 up to 1. Shifts the updates against those of other feeds |

The last five are optional and serve [load runs](../operations/load-runs.md).

## Topology file

| Field | Meaning |
| --- | --- |
| `mode` | `synthetic` or `live`. Copied into each signal |
| `model_version` | Name of the calculation model. Must not be empty |
| `catalog_version` | Version of the market catalog |
| `max_age_ms` | Oldest book state that may take part in a calculation. Must be above 0 |
| `max_leg_difference_ms` | Largest difference in time between the two books of a signal |
| `assets[]` | At least one asset, below |
| `presets[]` | At least one preset, below |
| `default_view` | `preset_version` and `requested_quote` for clients that choose nothing. Must be one of the presets and sizes |

Each asset:

| Field | Meaning |
| --- | --- |
| `asset_id` | Unique. Every character except letters, digits, `_` and `-` becomes `_` in the partition name, so `a:b` and `a_b` would collide and are refused. A name that starts with `__` is reserved |
| `venues` | At least two different venues. The engine compares each pair |
| `markets.<venue>` | `instrument`, `base_asset_id`, `quote_asset_id`, `price_tick`, `quantity_step`, `min_quantity`, `min_notional`. All markets of the whole file must share one quote asset |
| `prefunded_sell_base` | Amount of the asset that is assumed to lie ready at the selling venue. It limits the size of a signal |

Each preset is one set of cost assumptions:

| Field | Meaning |
| --- | --- |
| `preset_version` | Unique name. Give changed fees a new name, because history refers to it |
| `sizes` | Trade sizes in the quote asset, positive decimals without repetition |
| `fees.<venue>.buy`, `.sell` | `rate_fraction` (`0.001` is 0.1 %), `asset_id` in which the fee is paid, `settlement` (`quote`, `base` or `third`), and `quote_rate` where the fee is paid in a third asset. [Pricing](../decisions/pricing.md) explains the model |
| `execution_buffer_quote`, `rebalancing_quote` | Fixed costs taken off each result |
| `fee_source`, `reviewed_on` | Where the fees come from, and the date of the last review as `YYYY-MM-DD`. Clients show both |

Numbers of money and quantity are JSON strings, so that no digit is lost.

The number of calculations grows quickly: for each asset the engine works on every pair of venues, in both directions, for every preset and size.

## Partitions file

```json
{"consumers": "engine-a", "assets": {"synthetic:BTC": "engine-a"}}
```

| Field | Meaning |
| --- | --- |
| `consumers` | Name of the engine that writes history and the current signals. One engine does this for all |
| `assets` | For each asset of the topology the name of the engine that calculates it |

The names are those in `ENGINE_INSTANCE`. The file only fills in rows that the database does not have yet. A later change in the file moves nothing: move an asset with [`partitionctl handover`](command-line.md#partitionctl), then change the file to match. Until they match, each start logs `partitions file differs from the stored owner`. [Partitions](../decisions/partitions.md) explains why.
