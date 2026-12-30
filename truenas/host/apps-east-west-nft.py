#!/usr/bin/env python3
"""Enforce L2 East-West microsegmentation on nas01's shared Docker `apps` bridge.

Pure Python stdlib so third-party or reconciler package breakage never disables enforcement.
Enforces a 100% stateless `table bridge apps_east_west` scoped to the `apps` bridge (`ibrname`/`obrname`)
and unloads `nf_conntrack_bridge` so `br0` KVM hairpin (`dns-0`) and Docker SNAT/DNAT conntrack stay untouched.
Reads declarative peer groups from `--policy` (written by the reconciler from `apps/*/app.yaml` `east_west:`),
falling back to built-in defaults if the policy file does not exist yet.
"""

import argparse
import hashlib
import json
import os
import re
import subprocess
import sys
import tempfile

ENVOY_IP = "172.31.200.254"
WEBHOOK_IP = "172.31.200.253"
DEFAULT_POLICY_PATH = "/mnt/flashstor/secure-scripts/apps-gitops/state/east-west-policy.json"
DEFAULT_HASH_PATH = "/run/apps-east-west-nft.sha256"
CLOUDFLARED_PROJECTS = frozenset({"cloudflared"})
MEDIA_CLUSTER_PROJECTS = frozenset({
    "autobrr",
    "bazarr",
    "chaptarr",
    "nzbget",
    "prowlarr",
    "qbittorrent",
    "qui",
    "radarr",
    "seerr",
    "sonarr",
    "webhook",
})


def load_policy(policy_path=None):
    """Load East-West group policy JSON, falling back to built-in defaults if absent."""
    default_policy = {
        "envoy_ip": ENVOY_IP,
        "webhook_ip": WEBHOOK_IP,
        "cloudflared": sorted(CLOUDFLARED_PROJECTS),
        "groups": {"media_cluster": sorted(MEDIA_CLUSTER_PROJECTS)},
    }
    p = policy_path or (DEFAULT_POLICY_PATH if os.path.isfile(DEFAULT_POLICY_PATH) else None)
    if not p or not os.path.isfile(p):
        return default_policy
    with open(p) as f:
        doc = json.load(f) or {}
    groups = doc.get("groups") or {}
    if not isinstance(groups, dict):
        groups = {}
    return {
        "envoy_ip": str(doc.get("envoy_ip") or ENVOY_IP),
        "webhook_ip": str(doc.get("webhook_ip") or WEBHOOK_IP),
        "cloudflared": sorted(str(x) for x in (doc.get("cloudflared") or CLOUDFLARED_PROJECTS)),
        "groups": {str(k): sorted(str(x) for x in v) for k, v in groups.items() if v},
    }


def _docker_json(args):
    p = subprocess.run(["docker", *args], capture_output=True, text=True, timeout=30)
    if p.returncode != 0:
        raise RuntimeError(f"docker {' '.join(args)} failed: {p.stderr.strip()}")
    return json.loads(p.stdout)


def _project_from_name(name, known_projects=None):
    clean = str(name or "").lstrip("/")
    if not clean.startswith("ix-"):
        return ""
    body = clean[3:]
    known = known_projects if known_projects is not None else (CLOUDFLARED_PROJECTS | MEDIA_CLUSTER_PROJECTS)
    for proj in sorted(known, key=len, reverse=True):
        if body == proj or body.startswith(proj + "-"):
            return proj
    return body.split("-")[0] if body else ""


def inspect_apps_network(known_projects=None):
    """Return `(bridge_ifname, container_records)` or `(None, [])` if `apps` network is absent."""
    p = subprocess.run(["docker", "network", "inspect", "apps"], capture_output=True, text=True, timeout=30)
    if p.returncode != 0:
        if "no such network" in p.stderr.lower():
            return None, []
        raise RuntimeError(f"docker network inspect apps failed: {p.stderr.strip()}")
    nets = json.loads(p.stdout)
    if not nets:
        return None, []
    net = nets[0]
    net_id = str(net.get("Id") or "")
    if len(net_id) < 12:
        raise RuntimeError(f"unexpected apps network Id: {net_id!r}")
    br_if = f"br-{net_id[:12]}"

    raw_containers = net.get("Containers") or {}
    cids = sorted(raw_containers.keys())
    labels_by_id = {}
    if cids:
        inspected = _docker_json(["inspect", *cids])
        for item in inspected:
            cid = item.get("Id", "")
            labels = ((item.get("Config") or {}).get("Labels") or {})
            labels_by_id[cid] = {
                "name": item.get("Name", ""),
                "project": labels.get("com.docker.compose.project", ""),
                "service": labels.get("com.docker.compose.service", ""),
            }

    records = []
    for cid, meta in raw_containers.items():
        ipv4 = str(meta.get("IPv4Address") or "").split("/", 1)[0].strip()
        if not ipv4:
            continue
        info = labels_by_id.get(cid, {})
        name = info.get("name") or meta.get("Name", "")
        project = str(info.get("project") or _project_from_name(name, known_projects)).removeprefix("ix-")
        records.append({
            "id": cid,
            "name": str(name).lstrip("/"),
            "project": project,
            "service": info.get("service", ""),
            "ip": ipv4,
        })
    return br_if, records


def classify_groups(records, policy=None):
    """Return `(cloudflared_ips, {group_name: sorted_ips})` for the given policy."""
    pol = policy or load_policy(None)
    cf_projs = set(pol["cloudflared"])
    groups_cfg = pol.get("groups") or {}
    known = set(cf_projs)
    for projs in groups_cfg.values():
        known.update(projs)

    cf_ips = set()
    group_ips = {g: set() for g in sorted(groups_cfg)}
    if "media_cluster" in group_ips and "webhook" in groups_cfg.get("media_cluster", ()):
        group_ips["media_cluster"].add(pol["webhook_ip"])

    for rec in records:
        ip = str(rec.get("ip") or "").strip()
        if not ip:
            continue
        project = (str(rec.get("project") or "") or _project_from_name(rec.get("name", ""), known)).removeprefix("ix-")
        if project in cf_projs:
            cf_ips.add(ip)
        for gname, projs in groups_cfg.items():
            if project in projs:
                group_ips[gname].add(ip)
    return sorted(cf_ips), {g: sorted(ips) for g, ips in group_ips.items() if ips}


def classify_containers(records):
    """Backwards-compatible helper returning `(cloudflared_ips, media_ips)` under default policy."""
    cf_ips, groups = classify_groups(records)
    return cf_ips, groups.get("media_cluster", [WEBHOOK_IP])


def _safe_set_name(name):
    return re.sub(r"[^a-zA-Z0-9_]", "_", name)


def render_ruleset(br_if, records, policy=None):
    """Render atomic `table bridge apps_east_west` nftables policy for `br_if`."""
    pol = policy or load_policy(None)
    envoy_ip = pol["envoy_ip"]
    webhook_ip = pol["webhook_ip"]
    cf_ips, group_ips = classify_groups(records, pol)
    lines = [
        "table bridge apps_east_west",
        "delete table bridge apps_east_west",
        "",
        "table bridge apps_east_west {",
    ]
    for gname in sorted(group_ips):
        sname = _safe_set_name(gname)
        lines += [
            f"    set {sname} {{",
            "        type ipv4_addr",
            f"        elements = {{ {', '.join(group_ips[gname])} }}",
            "    }",
        ]
    if cf_ips:
        lines += [
            "    set cloudflared_ips {",
            "        type ipv4_addr",
            f"        elements = {{ {', '.join(cf_ips)} }}",
            "    }",
        ]
    lines += [
        "    chain forward {",
        "        type filter hook forward priority filter; policy accept;",
        f'        meta ibrname != "{br_if}" accept',
        f'        meta obrname != "{br_if}" accept',
        "        ether type arp accept",
        f"        ip saddr {envoy_ip} counter accept",
        f"        ip daddr {envoy_ip} tcp flags & (syn | ack) != syn counter accept",
    ]
    if cf_ips:
        lines += [
            f"        ip saddr @cloudflared_ips ip daddr {envoy_ip} tcp dport 8443 counter accept",
            "        ip saddr @cloudflared_ips counter drop",
        ]
    lines += [
        f"        ip saddr {webhook_ip} ip daddr {envoy_ip} tcp dport {{ 443, 9093 }} counter accept",
        f"        ip daddr {envoy_ip} tcp dport 443 counter accept",
    ]
    for gname in sorted(group_ips):
        sname = _safe_set_name(gname)
        lines.append(f"        ip saddr @{sname} ip daddr @{sname} counter accept")
    lines += [
        "        counter drop",
        "    }",
        "}",
        "",
    ]
    return "\n".join(lines)


def _which(prog):
    for d in os.environ.get("PATH", "/usr/sbin:/sbin:/usr/bin:/bin").split(os.pathsep):
        p = os.path.join(d, prog)
        if os.path.isfile(p) and os.access(p, os.X_OK):
            return p
    return None


def _needs_apply(ruleset, hash_path=DEFAULT_HASH_PATH, force=False):
    """Return True if ruleset changed, nft table is missing, or nf_conntrack_bridge is loaded."""
    if force:
        return True
    if os.path.isdir("/sys/module/nf_conntrack_bridge"):
        return True
    digest = hashlib.sha256(ruleset.encode("utf-8")).hexdigest()
    try:
        with open(hash_path) as f:
            if f.read().strip() != digest:
                return True
    except OSError:
        return True
    chk = subprocess.run(["nft", "list", "table", "bridge", "apps_east_west"],
                         capture_output=True, text=True, timeout=15)
    return chk.returncode != 0


def _write_hash(ruleset, hash_path=DEFAULT_HASH_PATH):
    parent = os.path.dirname(hash_path)
    if not os.path.isdir(parent):
        return
    digest = hashlib.sha256(ruleset.encode("utf-8")).hexdigest()
    fd, tmp = tempfile.mkstemp(dir=parent, prefix=".apps-east-west-")
    try:
        with os.fdopen(fd, "w") as f:
            f.write(digest + "\n")
            os.fchmod(f.fileno(), 0o600)
        os.replace(tmp, hash_path)
    except BaseException:
        try:
            os.unlink(tmp)
        except FileNotFoundError:
            pass
        raise


def main(argv=None):
    ap = argparse.ArgumentParser(description="Enforce L2 East-West isolation on nas01 Docker apps bridge")
    ap.add_argument("--self-check", action="store_true", help="validate imports/syntax and exit")
    ap.add_argument("--dry-run", action="store_true", help="print generated ruleset and syntax-check with nft -c")
    ap.add_argument("--apply", action="store_true", help="apply stateless nftables ruleset and unload nf_conntrack_bridge")
    ap.add_argument("--force", action="store_true", help="force re-apply even when rendered ruleset hash matches")
    ap.add_argument("--policy", default=None, help="path to compiled east-west-policy.json")
    args = ap.parse_args(argv)

    if args.self_check:
        print("apps-east-west-nft: self-check OK")
        return 0

    policy = load_policy(args.policy)
    known = set(policy["cloudflared"])
    for projs in (policy.get("groups") or {}).values():
        known.update(projs)

    br_if, records = inspect_apps_network(known_projects=known)
    if br_if is None:
        return 0
    ruleset = render_ruleset(br_if, records, policy=policy)

    if args.dry_run:
        print(ruleset, end="")
        nft = _which("nft")
        if nft:
            p = subprocess.run([nft, "-c", "-f", "-"], input=ruleset, text=True, capture_output=True, timeout=30)
            if p.returncode != 0:
                print(p.stderr.strip(), file=sys.stderr)
                return p.returncode
        return 0

    if not _needs_apply(ruleset, force=args.force):
        return 0

    subprocess.run(["nft", "-f", "-"], input=ruleset, text=True, check=True, timeout=30)
    if os.path.isdir("/sys/module/nf_conntrack_bridge"):
        subprocess.run(["modprobe", "-r", "nf_conntrack_bridge"], capture_output=True, timeout=30)
    _write_hash(ruleset)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
