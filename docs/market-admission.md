# Market admission, 30 November 2026

**Decision: synthetic demo only.** Zero venues are admitted for this Kazakhstan-based individual operator serving a worldwide audience. The operator reported no data agreements. The demo uses locally authored books. Opening a live book connection requires approval for that collection and its intended processing and retention. Publishing live signals also requires two admitted venues with a verified common asset and permissions for the selected delivery channel.

## Permissions matrix

Each cell records the project's decision for this operator. **U** means the evidence leaves the permission unresolved. **W** means the cited terms identify a restriction requiring further written authorization for the proposed use. Both statuses block the operation. Raw display includes prices embedded in a signal, screenshot or API response.

| Proposed use | Binance | Bybit | OKX | Bitget |
| --- | --- | --- | --- | --- |
| Kazakhstan operator and worldwide audience | U | U | U | U |
| Continuous order book collection | U | U | U | U |
| Internal signal calculation | U | U | U | U |
| Raw archive for 24 hours | U | U | U | U |
| Replay and evidence retained for 7 days | U | U | U | U |
| Numeric price series retained for 30 days | U | U | U | U |
| Raw price display to participants | U | U | W | U |
| Derived signals in the UI | U | U | U | U |
| Derived signals via REST or WebSocket | U | U | U | U |
| Derived signals via Telegram | U | U | U | U |
| Future paid signal distribution | U | U | W | U |

- Binance publishes local terms for its Kazakhstan entity. Applicability to the global book and permission to distribute results to other users remain unresolved. [Binance Kazakhstan terms](https://www.binance.com/en-KZ/terms)
- Bybit Kazakhstan's API license is limited and non-sublicensable. The intended service, global instrument universe and three retention periods still need review against the operator's account and entity. [Bybit Kazakhstan API terms](https://www.bybit.kz/kk-KAZ/help-center/article/API-Terms)
- OKX sections 9.3 and 9.4 address commercial signal services, third-party display and analytics platforms, including public endpoint data. Written authorization is outstanding. The project has also left the rights for each free derived-signal channel unresolved. [OKX API Agreement](https://www.okx.com/help/okx-api-agreement)
- Bitget clauses 3.1 and 3.2 limit the API license, derivative uses and resale. Which rights cover these particular outputs, the regional entity and intended recipients remains unresolved. [Bitget API terms](https://www.bitget.com/support/articles/12560603797947)

To change a cell, record the granting entity, operator, covered product and audience, permitted channels, retention limits, date and evidence reference. Review paid rights separately before enabling subscriptions.

## Catalog provenance and use

The catalog's review date applies to every URL and venue row. Four public instrument directory responses showed active spot markets for all ten proposed bases against USDT. No replacement was needed for listing coverage. No order book, ticker, trade or other price feed was collected. Instrument metadata leaves regional access, issuer or native-chain identity, common settlement networks, and executable depth unresolved. Before approving a pair, map both base and quote to verified identities for that venue and check depth at the intended size. A wrapped or bridged token requires its own identity. Symbol equality cannot establish comparability. [Market catalog](../catalog.yaml)

| Venue | Numerical fields in the captured instrument directory |
| --- | --- |
| Binance | PRICE_FILTER.tickSize, LOT_SIZE.stepSize/minQty and NOTIONAL.minNotional. Quantity rules describe limit orders. Market orders require separate applicable filters. |
| Bybit | priceFilter.tickSize, lotSizeFilter.basePrecision/minOrderQty/minOrderAmt. The global directory and Kazakhstan fee page have different scopes. |
| OKX | tickSz, lotSz and minSz. The directory gives a base minimum. A quote minimum is unresolved. |
| Bitget | Price and quantity increments are ten raised to the negative precision. minTradeUSDT supplies the quote minimum. The obsolete minTradeAmount field is omitted. |

These are analytical inputs for rounding and screening. Order routing is outside this catalog. Recheck instrument status, applicable limits, regional entity and account taker rates before live admission. Decimal fee fractions multiply the fill amount. Bitget's symbol-specific default overrides its general schedule: nine candidates returned 0.002 and ADA returned 0.001. Its account rate can override both. OKX's optional quote-currency buy fee and exchange-token discounts require explicit account settings. Any unresolved rate, deduction currency or conversion blocks a positive net signal. [Bitget field definitions](https://www.bitget.com/legacy-docs/classic/spot/market/Get-Symbols) · [OKX payment settings](https://www.okx.com/en-gb/help/okx-to-introduce-spot-fee-payment-option-in-quote-currency)

## Clocks, continuity and replay

Use each venue's documented exchange timestamp and capture UTC receive time and monotonic receipt time separately. Recover from gaps using the venue-specific procedure in the catalog. A missing clock, untrusted clock offset, lost book continuity or implausible future timestamp makes that leg ineligible. Never repair an exchange timestamp by overwriting it with receipt time.

The synthetic clock advances in 100 ms ticks. Both legs expire when age exceeds five ticks (500 ms), including during silence. A difference greater than two ticks (200 ms) between leg event times rejects the comparison. Equality is allowed at both limits. These limits apply only to the synthetic replay profile. Published update intervals describe possible batching of changes and can include silent periods. Live age and inter-leg clock difference limits are unset pending authorized recordings and clock-offset measurements; select and test them per channel and pair before live admission.
