#!/usr/bin/env python3
"""Inspect dynamically compiled nas01 artifacts (Envoy config, Envoy aliases, Gatus endpoints, East-West policy,
or normalized Compose with truenas/defaults.yaml applied).

Usage:
  compile.py [envoy|gatus|east-west|aliases|compose <app>|all] [--root <repo_root>]
"""

import argparse, json, os, sys
import yaml

_DIR = os.path.dirname(os.path.abspath(__file__))
if _DIR not in sys.path:
    sys.path.insert(0, _DIR)

import reconciler_lib.runtime as rt  # noqa: E402


def main(argv=None):
    ap = argparse.ArgumentParser(description="Inspect compiled TrueNAS GitOps artifacts")
    ap.add_argument("target", nargs="?", default="all",
                    choices=("envoy", "gatus", "east-west", "aliases", "compose", "all"))
    ap.add_argument("app", nargs="?", help="app name (required for target=compose)")
    ap.add_argument("--root", default=os.path.abspath(os.path.join(_DIR, "..", "..")),
                    help="repository root containing truenas/")
    a = ap.parse_args(argv)

    comp = rt.compile_checkout(a.root)
    if a.target == "envoy":
        sys.stdout.write(comp["files"].get("envoy_config", ""))
        return 0
    if a.target == "gatus":
        sys.stdout.write(comp["files"].get("gatus_endpoints", ""))
        return 0
    if a.target == "east-west":
        print(json.dumps(comp.get("east_west_policy") or {}, indent=2, sort_keys=True))
        return 0
    if a.target == "aliases":
        for al in comp.get("envoy_aliases") or []:
            print(al)
        return 0
    if a.target == "compose":
        if not a.app:
            ap.error("target 'compose' requires an app name")
        appdir = os.path.join(a.root, "truenas", "apps", a.app)
        src, meta = rt.load_app(appdir)
        out = rt.apply_compose_defaults(src, defaults_doc=comp.get("defaults"), meta=meta)
        tr = (comp.get("compose_transforms") or {}).get(a.app)
        if callable(tr):
            out = tr(out)
        sys.stdout.write(yaml.safe_dump(out, sort_keys=False, default_flow_style=False, width=200))
        return 0

    summary = {
        "envoy_config_bytes": len(comp["files"].get("envoy_config", "")),
        "envoy_aliases_count": len(comp.get("envoy_aliases") or []),
        "gatus_endpoints_bytes": len(comp["files"].get("gatus_endpoints", "")),
        "east_west_policy": comp.get("east_west_policy"),
        "defaults_loaded": comp.get("defaults") is not None,
    }
    print(json.dumps(summary, indent=2, sort_keys=True))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
