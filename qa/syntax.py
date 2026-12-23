"""Parse the catalog, contracts, reference fixtures and load profile; fail on the first syntax error.

Run by Stage 1 and by `make ci-local` with ruamel.yaml at the version pinned in
.github/workflows/stage-1.yml.
"""

import json
import os
from pathlib import Path

from ruamel.yaml import YAML


def reject_constant(value):
    raise ValueError(f"Invalid JSON constant: {value}")


os.chdir(Path(__file__).resolve().parent.parent)
yaml = YAML(typ="safe", pure=True)

paths = [Path("catalog.yaml")]
for root in ("docs/contracts", "testdata/reference", "qa/load"):
    paths.extend(sorted(Path(root).rglob("*")))
for path in paths:
    if path.is_file() and path.suffix in {".json", ".yaml", ".yml"}:
        print(f"Parsing {path}", flush=True)
        with path.open(encoding="utf-8") as source:
            if path.suffix == ".json":
                json.load(source, parse_constant=reject_constant)
            else:
                yaml.load(source)
