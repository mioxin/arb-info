# Synthetic spot reference cases

Each file in `cases/` has an input and a hand-calculated expected result. Each leg points to a complete normalized **book.state.v1** payload in `books/`. Case records are test inputs for the pre-funded model. Fee amounts retain their asset ID, and all other monetary outputs use the base or quote unit named in the field. A fixed third-asset debit uses an explicit amount. Percentage-based presets calculate fees from the taker fraction.

From the repository root, install the dependencies in `qa/contracts/requirements.txt` and run `python3 qa/contracts/check_reference.py`. This command reads each source book against the v1 schema, walks its levels, applies exact fractional arithmetic and compares the result with the saved expectation. The fixture author calculated the expected values separately using the operations below. [Contract units and rounding](../../docs/contracts/v1/README.md) · [Synthetic catalog](../../catalog.yaml)

## Common inputs and conventions

Buy on sim-a and sell on sim-b. The displayed market is BTC/USDT, with canonical IDs synthetic:BTC and synthetic:USDT on both venues unless overridden. Each level gives (price in USDT/BTC, size in BTC). The complete sim-a books include the bid (90, 200). All sim-b books include the ask (120, 200). These opposite sides remain untouched. Both books are valid snapshots, version 1, epoch 1, sequence 1 in separate venue streams. The books use source time 2026-11-30T12:00:00.000Z on sim-a and .100Z on sim-b, receive times .010Z and .110Z respectively, evaluated at .150Z. Ages 150 and 50 ms and leg skew 100 ms are within the catalog's 500/200 ms limits.

The requested size is the maximum buy-leg quote outlay including any buy fee paid in quote. For these examples use tick 0.01 USDT/BTC, a base minimum equal to each leg's quantity step, and a 1 USDT minimum notional on each leg. Synthetic pre-funded balances cover the stated buy budget on sim-a and 200 BTC on sim-b. The strategy caps the matched sell quantity by the purchase net of base fees despite the available inventory. Both legs are takers. Use exact products without intermediate fee rounding. Floor quantities to each leg's specified step. A quote fee has quote conversion rate 1. For a base-denominated buy fee, record the fee in BTC, remove it from acquired quantity and avoid charging it twice. Case B supplies a synthetic rate for the informational quote value of the base fee. Keep residual BTC as inventory outside realized quote proceeds. The denominator is actual purchase outlay. Execution buffer and allocated rebalancing cost are subtracted once. Book traversal already accounts for the cost of consuming several levels.

Reference percentages below have exact rational definitions. The eight-place figures use half-even rounding in the expected results.

### A. 100 USDT, two-sided depth and quote fees

- Ask levels are (100, 0.50), (101, 1.00), and bid levels are (103, 0.50), (102, 1.00). Both quantity steps 0.01 BTC. Both fees 0.001 of the quote leg amount. Execution buffer 0.05 USDT and rebalancing 0.02 USDT.
- Buy 0.99 BTC for 0.50 × 100 + 0.49 × 101 = 99.49 USDT. Buy fee 0.09949 USDT, outlay 99.58949 and unused budget 0.41051 USDT. The next step costs 100.50 + 0.10050 = 100.60050 USDT including fee.
- Sell 0.99 BTC for 0.50 × 103 + 0.49 × 102 = 101.48 USDT. Sell fee 0.10148 USDT.
- Net 101.48 − 0.10148 − 99.58949 − 0.05 − 0.02 = **1.71903 USDT**. Return = 100 × 1.71903 / 99.58949 = **1.72611588%**.

### B. 1,000 USDT, buy fee in BTC and unequal quantity steps

- Ask levels are (100, 5), (101, 6), and bid levels are (104, 5), (103, 6). Buy step 0.01 BTC, sell step 0.05 BTC. Buy fee 0.01 of purchased BTC and sell fee 0.001 of quote proceeds. Synthetic BTC fee valuation 100 USDT/BTC. Both extra costs explicitly 0 USDT.
- Buy 9.95 BTC for 5 × 100 + 4.95 × 101 = **999.95 USDT** actual purchase outlay. Leave 0.05 USDT unspent. Buying 9.96 BTC costs 1,000.96 USDT.
- Buy fee 9.95 × 0.01 = **0.0995 BTC**. Receive 9.8505 BTC. Floor to 9.85 BTC to sell, leaving 0.0005 BTC. The 9.95 USDT valuation of the BTC fee is informational. The reduced sale records its economic effect.
- Sell 5 × 104 + 4.85 × 103 = 1,019.55 USDT with a fee of 1.01955 USDT. Net 1,019.55 − 1.01955 − 999.95 = **18.58045 USDT**. Return = 100 × 18.58045 / 999.95 = **1.85813791%**.

### C. 10,000 USDT, fully supported depth

- Ask levels are (99, 50), (101, 60), and bid levels are (104, 60), (103, 50). Both quantity steps 1 BTC. Both fees 0.001 of the quote leg amount. Execution buffer 1.5 and rebalancing 0.5 USDT.
- Buy 99 BTC for 50 × 99 + 49 × 101 = 9,899 USDT. Fee 9.899 USDT. Outlay **9,908.899 USDT**, leaving an unused budget of 91.101 USDT. Buying 100 BTC costs 10,000 before fee and 10,010 after fee.
- Sell 60 × 104 + 39 × 103 = 10,257 USDT with a fee of 10.257 USDT. Net 10,257 − 10.257 − 9,908.899 − 1.5 − 0.5 = **335.844 USDT**. Return = 100 × 335.844 / 9,908.899 = **3.38931702%**.

### D. 10,000 USDT requested, visible sale depth exhausted

- Ask levels are (100, 10), (101, 15), and bid levels are (105, 6), (104, 6). Both steps 1 BTC. Both fees 0.001 in quote. Both extra costs 0.
- The asks contain 25 BTC and bids contain 12 BTC. Only 12 BTC can be matched. Buy 10 × 100 + 2 × 101 = 1,202 USDT with a fee of 1.202 USDT. Actual outlay **1,203.202 USDT**, leaving 8,796.798 USDT of the request unused.
- Receive 6 × 105 + 6 × 104 = 1,254 USDT before the 1.254 USDT sell fee. The partial calculation gives 1,254 − 1.254 − 1,203.202 = **49.544 USDT** or **4.11767933%** on the actual 1,203.202 USDT outlay.
- Reject the full-size result for insufficient depth. Preserve requested and actual quantities separately if reporting the partial calculation. Never extrapolate 49.544 USDT or its return to a 10,000 USDT fill.

### E. Same displayed symbol, incompatible asset

The mismatch case uses A and changes only sim-b's base ID to synthetic:wrapped-BTC. Keep its display ticker BTC. The asset IDs differ. Reject the cross-venue match before ranking or emitting a confirmed signal. Derived net profit and return are absent. The unchanged numbers in the two books make an accidental join by ticker observable.

### F. Third-asset fee without a conversion rate

The conversion cases use A and replace only the sell fee by a fixed **0.25 synthetic:FEE** debit, with adequate pre-funded balance and an unknown quote rate (null). Quote proceeds before this fee, net of purchase outlay and stated extras, are 101.48 − 99.58949 − 0.07 = **1.82051 USDT**. A fee debit of 0.25 synthetic:FEE remains outstanding. Keep the amount and asset ID, leave the converted fee, net and return unknown, and suppress confirmed-positive publication. For a paired positive control, set the rate to **2 USDT per synthetic:FEE**. The debit is 0.5 USDT, net **1.32051 USDT**, return 100 × 1.32051 / 99.58949 = **1.32595317%**.
