"""Validate v1 schemas, local references and published event examples."""

import json
from collections.abc import Iterator
from pathlib import Path
from urllib.parse import urldefrag

import yaml
from jsonschema import Draft202012Validator
from openapi_spec_validator import validate
from referencing import Registry, Resource

ROOT = Path(__file__).resolve().parents[2] / "docs/contracts/v1"
INTERNAL = "internal.schema.json"


def references(node: object) -> Iterator[str]:
    if isinstance(node, dict):
        for key, value in node.items():
            if key == "$ref":
                yield value
            else:
                yield from references(value)
    elif isinstance(node, list):
        for child in node:
            yield from references(child)


def check_references(documents: dict[str, dict]) -> None:
    """Follow local JSON Pointers before invoking any external validator."""
    for name, document in documents.items():
        for reference in references(document):
            file, fragment = urldefrag(reference)
            target = documents[file or name]
            if fragment and not fragment.startswith("/"):
                raise ValueError(f"Unsupported reference in {name}: {reference}")
            for token in fragment.split("/")[1:]:
                key = token.replace("~1", "/").replace("~0", "~")
                target = target[int(key) if isinstance(target, list) else key]


def main(outcomes: list[dict] | None = None) -> None:
    schemas = {
        path.name: json.loads(path.read_text(encoding="utf-8"))
        for path in ROOT.glob("*.schema.json")
    }
    spec_path = ROOT / "openapi.yaml"
    spec = yaml.safe_load(spec_path.read_text(encoding="utf-8"))
    check_references({**schemas, spec_path.name: spec})
    validate(spec, base_uri=spec_path.as_uri())
    print(f"OpenAPI {spec['openapi']} and local references passed")

    registry = Registry().with_resources(
        ((ROOT / name).as_uri(), Resource.from_contents(schema))
        for name, schema in schemas.items()
    )
    kinds = {}
    # Kinds declared in internal.schema.json travel between services only:
    # they are checked against that union and must stay outside the client
    # event union.
    internal_kinds = set()
    for name, schema in schemas.items():
        Draft202012Validator.check_schema(schema)
        uri = (ROOT / name).as_uri()
        nodes = {uri: schema}
        nodes.update(
            {f"{uri}#/$defs/{key}": value for key, value in schema.get("$defs", {}).items()}
        )
        for ref, node in nodes.items():
            kind = node.get("properties", {}).get("type", {}).get("const")
            if kind is not None:
                if kind in kinds:
                    raise ValueError(f"Duplicate wire type: {kind}")
                kinds[kind] = Draft202012Validator({"$ref": ref}, registry=registry)
                if name == INTERNAL:
                    internal_kinds.add(kind)
    events = Draft202012Validator(
        {"$ref": (ROOT / "events.schema.json").as_uri()}, registry=registry
    )
    internal = Draft202012Validator(
        {"$ref": (ROOT / INTERNAL).as_uri()}, registry=registry
    )
    for category in ("valid", "invalid"):
        covered = set()
        for path in sorted((ROOT / "examples" / category).glob("*.json")):
            payload = json.loads(path.read_text(encoding="utf-8"))
            kind = payload["type"]
            concrete = kinds[kind]
            errors = list(concrete.iter_errors(payload))
            if kind in internal_kinds:
                if events.is_valid(payload):
                    raise ValueError(f"{path}: internal {kind} is accepted by the client union")
                union_valid = internal.is_valid(payload)
            else:
                union_valid = events.is_valid(payload)
            expected = "accepted" if category == "valid" else "rejected_missing_required"
            if not errors and union_valid:
                observed = "accepted"
            elif len(errors) == 1 and errors[0].validator == "required" and not union_valid:
                observed = "rejected_missing_required"
            else:
                observed = "schema_mismatch"
            details = [f"{error.json_path}: {error.message}" for error in errors]
            if outcomes is not None:
                outcomes.append({"example": str(path.relative_to(ROOT)), "type": kind,
                                 "expected": expected, "observed": observed, "errors": details})
            if expected != observed:
                raise ValueError(f"{path}: expected {expected}, observed {observed}: {details}")
            if errors:
                print(f"{path.name}: {details[0]}")
            covered.add(kind)
        if covered != kinds.keys() or not covered:
            raise ValueError(
                f"{category} coverage mismatch: expected {sorted(kinds)}, saw {sorted(covered)}"
            )
        print(f"{category} examples cover {len(covered)} event types")


if __name__ == "__main__":
    main()
