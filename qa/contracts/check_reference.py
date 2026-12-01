"""Recompute the synthetic stage-one reference cases from their saved inputs."""

import json
import re
from fractions import Fraction
from pathlib import Path

import yaml
from jsonschema import Draft202012Validator
from referencing import Registry, Resource

ROOT = Path(__file__).resolve().parents[2]
REFERENCE = ROOT / "testdata/reference"
SCHEMAS = ROOT / "docs/contracts/v1"


def read_json(path: Path) -> dict:
    return json.loads(path.read_text(encoding="utf-8"))


def number(value: str) -> Fraction:
    if not isinstance(value, str) or not re.fullmatch(r"-?(0|[1-9][0-9]*)([.][0-9]+)?", value):
        raise ValueError(f"Expected a decimal string, got {value!r}")
    return Fraction(value)


def floor_step(quantity: Fraction, step: Fraction) -> Fraction:
    return (quantity // step) * step


def walk(levels: list, target: Fraction, *, quote_budget: bool = False) -> tuple:
    """Return total base and quote filled up to a base target or quote budget."""
    base = quote = Fraction(0)
    for level in levels:
        price, available = number(level["price"]), number(level["quantity"])
        quantity = min(available, target / price if quote_budget else target)
        value = quantity * price
        base += quantity
        quote += value
        target -= value if quote_budget else quantity
        if target == 0:
            break
    return base, quote


def fee_amount(fee: dict, book: dict, fill: tuple) -> Fraction:
    base, quote = fill
    if fee["asset_id"] == book["base_asset_id"]:
        return base * number(fee["rate_fraction"])
    if fee["asset_id"] == book["quote_asset_id"]:
        return quote * number(fee["rate_fraction"])
    return number(fee["amount"])


def leg_result(fill: tuple, fee: dict, amount: Fraction) -> dict:
    return {"filled_base": fill[0], "gross_quote": fill[1],
            "fee": {"asset_id": fee["asset_id"], "amount": amount}}


def evaluate(inputs: dict, books: tuple) -> dict:
    buy, sell = inputs["buy"], inputs["sell"]
    buy_book, sell_book = books
    if any(buy_book[key] != sell_book[key] for key in ("base_asset_id", "quote_asset_id")):
        return {"rejection": "incompatible_assets"}
    for leg in (buy, sell):
        fee = leg["fee"]
        if fee["quote_rate"] is None:
            return {"rejection": "missing_fee_conversion"}
        quote_rate = number(fee["quote_rate"])
        if quote_rate <= 0 or (fee["asset_id"] == buy_book["quote_asset_id"] and quote_rate != 1):
            raise ValueError("Invalid fee conversion rate")

    asks, bids = buy_book["asks"], sell_book["bids"]
    for leg, levels, descending in ((buy, asks, False), (sell, bids, True)):
        prices = [number(level["price"]) for level in levels]
        if prices != sorted(set(prices), reverse=descending):
            raise ValueError("Unordered or duplicate levels")
        if any(price % number(leg["price_tick"]) for price in prices):
            raise ValueError("Off-tick price")

    budget = number(inputs["requested_quote"])
    buy_fee, sell_fee = buy["fee"], sell["fee"]
    buy_step, sell_step = number(buy["quantity_step"]), number(sell["quantity_step"])
    base_id, quote_id = buy_book["base_asset_id"], buy_book["quote_asset_id"]
    if buy_fee["asset_id"] not in (base_id, quote_id) or sell_fee["asset_id"] == base_id:
        raise ValueError("Unsupported fee configuration in the reference inputs")
    buy_rate = number(buy_fee["rate_fraction"])
    gross_budget = budget / (1 + buy_rate) if buy_fee["asset_id"] == quote_id else budget
    affordable, observed_cost = walk(asks, gross_budget, quote_budget=True)
    buy_qty = floor_step(affordable, buy_step)
    base_retained = 1 - buy_rate if buy_fee["asset_id"] == base_id else Fraction(1)
    sell_qty = floor_step(buy_qty * base_retained, sell_step)
    sell_capacity = floor_step(sum(number(level["quantity"]) for level in bids), sell_step)
    partial = observed_cost < gross_budget
    if sell_capacity < sell_qty:
        partial = True
        sell_qty = sell_capacity
        # Round the necessary purchase up to a whole buy lot.
        buy_qty = -floor_step(-sell_qty / base_retained, buy_step)

    buy_fill, sell_fill = walk(asks, buy_qty), walk(bids, sell_qty)
    for leg, (quantity, gross) in ((buy, buy_fill), (sell, sell_fill)):
        if quantity < number(leg["min_quantity"]) or gross < number(leg["min_notional"]):
            return {"rejection": "below_market_minimum"}
    buy_charge = fee_amount(buy_fee, buy_book, buy_fill)
    sell_charge = fee_amount(sell_fee, sell_book, sell_fill)
    outlay = buy_fill[1] + (buy_charge if buy_fee["asset_id"] == quote_id else 0)
    extra = number(inputs["execution_buffer_quote"]) + number(inputs["rebalancing_quote"])
    net = sell_fill[1] - sell_charge * number(sell_fee["quote_rate"]) - outlay - extra
    return {
        "fill": "partial" if partial else "full",
        "buy": leg_result(buy_fill, buy_fee, buy_charge),
        "sell": leg_result(sell_fill, sell_fee, sell_charge),
        "residual_base": buy_qty * base_retained - sell_qty,
        "unused_budget_quote": budget - outlay,
        "net_profit_quote": net,
        "return_denominator_quote": outlay,
        "return_on_purchase_cost_pct": round(100 * net / outlay, 8),
    }


def compare(actual: dict, expected: dict, path: str) -> None:
    if actual.keys() != expected.keys():
        raise ValueError(f"{path}: expected {sorted(expected)}, calculated {sorted(actual)}")
    for key, value in actual.items():
        field = f"{path}.{key}"
        if isinstance(value, dict):
            compare(value, expected[key], field)
        elif value != (number(expected[key]) if isinstance(value, Fraction) else expected[key]):
            raise ValueError(f"{field}: expected {expected[key]!r}, calculated {value}")


def main(outcomes: list[dict] | None = None) -> None:
    catalog = yaml.safe_load((ROOT / "catalog.yaml").read_text(encoding="utf-8"))
    synthetic = catalog["synthetic"]
    registry = Registry().with_resources(
        (path.as_uri(), Resource.from_contents(read_json(path)))
        for path in SCHEMAS.glob("*.schema.json")
    )
    schema = Draft202012Validator(
        {"$ref": (SCHEMAS / "book.schema.json").as_uri()}, registry=registry
    )
    paths = sorted((REFERENCE / "cases").glob("*.json"))
    required = {"100", "1000", "10000", "insufficient-depth", "incompatible-assets",
                "missing-conversion", "priced-conversion"}
    if not required.issubset(path.stem for path in paths):
        raise ValueError("Missing required reference case")
    for path in paths:
        case = read_json(path)
        books = tuple(read_json(REFERENCE / "books" / case["input"][side]["book"])
                      for side in ("buy", "sell"))
        for book in books:
            schema.validate(book)
            if book["mode"] != "synthetic" or book["quality"] != "ready":
                raise ValueError(f"{path.name}: expected a ready synthetic book")
            if (book["catalog_version"] != catalog["version"]
                    or book["venue"] not in synthetic["venues"]
                    or book["instrument"] != synthetic["market"]):
                raise ValueError(f"{path.name}: book does not match the synthetic catalog")
        if books[0]["venue"] == books[1]["venue"]:
            raise ValueError(f"{path.name}: expected distinct synthetic venues")
        result = evaluate(case["input"], books)
        if "rejection" not in result and any(
            book[key] != synthetic[key] for book in books for key in ("base_asset_id", "quote_asset_id")
        ):
            raise ValueError(f"{path.name}: accepted asset identity differs from the catalog")
        if outcomes is not None:
            outcomes.append({"case": path.stem, "requested_quote": case["input"]["requested_quote"],
                             "books": [case["input"][side]["book"] for side in ("buy", "sell")],
                             "expected": case["expected"], "observed": result})
        compare(result, case["expected"], path.stem)
        print(f"{path.stem}: {result.get('rejection') or result['fill']} verified")


if __name__ == "__main__":
    main()
