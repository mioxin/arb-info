"""Run the stage 1 validators and retain the exact inputs and observed outcomes."""

import hashlib
import json
import os
import platform
import subprocess
import sys
from decimal import Decimal, localcontext
from fractions import Fraction
from importlib.metadata import distributions
from pathlib import Path
from tempfile import NamedTemporaryFile

import yaml

import check
import check_reference

ROOT = check_reference.ROOT
CONTRACTS = check.ROOT
INPUTS = (
    "Makefile", ".github/workflows/stage-1.yml", "catalog.yaml", "docs/market-admission.md",
    "docs/contracts/v1/*.json", "docs/contracts/v1/*.yaml", "docs/contracts/v1/*.md",
    "docs/contracts/v1/examples/*/*.json", "testdata/reference/README.md",
    "testdata/reference/books/*.json", "testdata/reference/cases/*.json",
    "qa/contracts/*.py", "qa/contracts/requirements.txt",
)


def decimal_string(value: Fraction) -> str:
    """Serialize the evaluator's exact terminating amounts and rounded percentages."""
    if not isinstance(value, Fraction):
        raise TypeError(f"Unsupported report value: {type(value).__name__}")
    with localcontext() as ctx:
        ctx.prec = len(str(abs(value.numerator))) + value.denominator.bit_length()
        decimal = Decimal(value.numerator) / Decimal(value.denominator)
    if Fraction(decimal) != value:
        raise ValueError(f"Non-terminating report amount: {value}")
    return format(decimal, "f")


def run(report: dict) -> None:
    report["revision"] = subprocess.check_output(
        ["git", "rev-parse", "HEAD"], cwd=ROOT, text=True
    ).strip()
    paths = set()
    for pattern in INPUTS:
        matches = list(ROOT.glob(pattern))
        if not matches:
            raise FileNotFoundError(f"Missing acceptance input: {pattern}")
        paths.update(matches)
    report["inputs_sha256"] = {
        str(path.relative_to(ROOT)): hashlib.sha256(path.read_bytes()).hexdigest() for path in sorted(paths)
    }
    report["input_changes"] = subprocess.check_output(
        ["git", "status", "--short", "--untracked-files=all", "--", *INPUTS], cwd=ROOT, text=True
    ).splitlines()
    report["python"] = platform.python_version()
    report["packages"] = {dist.metadata["Name"]: dist.version for dist in distributions()}

    catalog = yaml.safe_load((ROOT / "catalog.yaml").read_text(encoding="utf-8"))
    spec = yaml.safe_load((CONTRACTS / "openapi.yaml").read_text(encoding="utf-8"))
    report["versions"] = {
        "catalog": catalog["version"], "catalog_reviewed_on": catalog["reviewed_on"],
        "catalog_mode": catalog["mode"], "approved_live_venues": catalog["approved_live_venues"],
        "openapi": spec["openapi"], "api": spec["info"]["version"],
        "schema_dialect": check_reference.read_json(CONTRACTS / "book.schema.json")["$schema"],
    }
    active = check_reference.read_json(CONTRACTS / "examples/valid/signal.upsert.v1.json")["signal"]
    report["versions"].update(model=active["model_version"], example_preset=active["preset_version"])
    check.main(report["examples"])
    check_reference.main(report["reference_cases"])


def main(destination: Path) -> None:
    report = {"report_version": 1, "command": "make qa-contracts", "status": "failed",
              "examples": [], "reference_cases": []}
    try:
        run(report)
        report["status"] = "passed"
    except Exception as exc:
        report["error"] = f"{type(exc).__name__}: {exc}"
        raise
    finally:
        destination.parent.mkdir(parents=True, exist_ok=True)
        with NamedTemporaryFile("w", dir=destination.parent, delete=False, encoding="utf-8") as tmp:
            json.dump(report, tmp, indent=2, sort_keys=True, default=decimal_string)
            tmp.write("\n")
        os.replace(tmp.name, destination)
        print(f"Acceptance report: {destination} ({report['status']})", flush=True)


if __name__ == "__main__":
    main(Path(sys.argv[1]))
