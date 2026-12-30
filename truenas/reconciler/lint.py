#!/usr/bin/env python3
"""Lint truenas/apps/* against the nas01 app standard (truenas/README.md), including cross-app
invariants (unique shared-network service names, static IPs, published host ports, ingress hosts,
and compiler sanity). Exit 1 on any violation.

Usage: lint.py [truenas/apps]   (CI: .github/workflows/truenas-apps.yaml)
"""
import ast, json, os, re, sys
import yaml

_DIR = os.path.dirname(os.path.abspath(__file__))
if _DIR not in sys.path:
    sys.path.insert(0, _DIR)

import reconciler_lib.runtime as rt  # noqa: E402

REF = re.compile(r"\{\{\s*op://")
REF_FULL = re.compile(r"\{\{\s*(op://[^}\s]+)\s*\}\}")
LEAK = re.compile(r"\{\{\s*op://|\.[a-z0-9-]+\.casa\b", re.IGNORECASE)
DATASET_RE = re.compile(r"^[a-zA-Z0-9_-]+(/[a-zA-Z0-9._-]+)+$")
COMPILED_KEYS = frozenset({"envoy_config", "gatus_endpoints"})


def shared_networks(apps_root):
    p = os.path.join(apps_root, "..", "networks.yaml")
    if not os.path.exists(p):
        return set()
    return {n["name"] for n in (yaml.safe_load(open(p)) or {}).get("networks") or []}


def _check_op_refs(text, label, errs, is_yaml=False):
    if is_yaml:
        text = "\n".join(ln for ln in text.splitlines() if not ln.lstrip().startswith("#"))
    for m in REF_FULL.finditer(text):
        ref = m.group(1)
        if ref == "op://...":
            continue
        parts = ref[len("op://"):].split("/")
        if len(parts) not in (3, 4) or any(not p for p in parts):
            errs.append(f"{label}: malformed op:// reference {ref!r} (expected op://Vault/Item/[Section/]field)")


def lint_app(d, shared=frozenset(), defaults_doc=None):
    name, errs = os.path.basename(d), []
    e = lambda m: errs.append(f"{name}: {m}")
    path = os.path.join(d, "compose.yaml")
    raw = open(path).read()
    lines = raw.splitlines()
    if not lines or not lines[0].startswith("# "):
        e("compose.yaml must start with a '# <App> — <purpose>' header")
    if "Managed by truenas/reconciler" not in raw:
        e("header must say 'Managed by truenas/reconciler'")
    _check_op_refs(raw, f"{name}: compose.yaml", errs, is_yaml=True)
    raw_c = yaml.safe_load(raw) or {}
    if "include" in raw_c:
        e("`include:` is not allowed — inline the compose")
    if name == "onepassword-connect" and REF.search(yaml.safe_dump(raw_c)):  # values only, not comments
        e("onepassword-connect must not contain op:// refs (it resolves them)")

    meta_p = os.path.join(d, "app.yaml")
    meta = yaml.safe_load(open(meta_p)) if os.path.exists(meta_p) else {}
    meta = meta or {}
    if os.path.exists(meta_p):
        _check_op_refs(open(meta_p).read(), f"{name}: app.yaml", errs, is_yaml=True)

    c = rt.apply_compose_defaults(raw_c, defaults_doc=defaults_doc, meta=meta)
    for sname, s in (c.get("services") or {}).items():
        p = f"services.{sname}"
        img = s.get("image", "")
        if "@sha256:" not in img:
            e(f"{p}.image must be pinned as tag@sha256:digest ({img})")
        if img.split("@")[0].endswith(":latest") or ":" not in img.split("@")[0].rsplit("/", 1)[-1]:
            e(f"{p}.image needs an explicit version tag (not latest/untagged)")
        if s.get("restart") != "unless-stopped":
            e(f"{p}.restart must be unless-stopped")
        env = s.get("environment")
        if not isinstance(env, dict) or "TZ" not in env:
            e(f"{p}.environment must be a map containing TZ")
        lim = (((s.get("deploy") or {}).get("resources") or {}).get("limits") or {})
        if not ("cpus" in lim and "memory" in lim):
            e(f"{p}.deploy.resources.limits needs cpus and memory")
        if (s.get("logging") or {}).get("driver") != "json-file" or "max-size" not in ((s.get("logging") or {}).get("options") or {}):
            e(f"{p}.logging must be the standard json-file rotation (*logging)")
        for port in s.get("ports") or []:
            if not isinstance(port, dict):
                e(f"{p}.ports must use the long form with host_ip ({port})")
            elif port.get("host_ip") in (None, "", "0.0.0.0", "::"):
                e(f"{p}.ports must bind a specific host_ip ({port})")
        for v in s.get("volumes") or []:
            if not isinstance(v, str):
                e(f"{p}.volumes must use the short 'src:dst[:ro]' form")
        nm = str(s.get("network_mode") or "")
        if not (nm == "host" or nm.startswith(("service:", "container:"))):
            sc = s.get("sysctls") or {}
            if isinstance(sc, list):
                sc = dict(x.split("=", 1) for x in sc if "=" in x)
            if sc.get("net.ipv4.tcp_congestion_control") != "bbr":
                e(f"{p}.sysctls must set net.ipv4.tcp_congestion_control: bbr")
    for nk, nv in (c.get("networks") or {}).items():
        if (nv or {}).get("external") and (nv.get("name") or nk) not in shared:
            e(f"networks.{nk}: external network {(nv.get('name') or nk)!r} is not defined in truenas/networks.yaml")

    ui = meta.get("ui") or {}
    for k in ("title", "description", "icon"):
        if not ui.get(k):
            e(f"app.yaml ui.{k} is required")
    if ui.get("icon") and not str(ui["icon"]).startswith("https://"):
        e("app.yaml ui.icon must be an https URL")
    if "service" in ui and ui["service"] not in (c.get("services") or {}):
        e("app.yaml ui.service must name a service in compose.yaml")

    h = meta.get("health")
    if not h:
        e("app.yaml health probe is required")
    elif not isinstance(h, dict) or ("tcp" not in h and "http" not in h):
        e("app.yaml health must be a map with 'tcp' or 'http'")
    else:
        hkeys = {"tcp", "http", "netns", "insecure", "timeout", "expect", "min_ready"}
        for hk in sorted(set(h) - hkeys):
            e(f"app.yaml health: unknown key {hk!r}")
        if "netns" in h and h["netns"] not in (c.get("services") or {}):
            e("app.yaml health.netns must name a service in compose.yaml")
        for tk in ("timeout", "min_ready"):
            if tk in h and (not isinstance(h[tk], int) or h[tk] < 0):
                e(f"app.yaml health.{tk} must be a non-negative integer")

    known = {
        "dirs", "datasets", "files", "ini", "health", "reload", "ui", "critical", "bootstrap",
        "order", "deploy_timeout", "validate", "dashboards", "suspend", "defaults",
        "ingress", "gatus", "east_west", "compile_aliases",
    }
    for k in sorted(set(meta) - known):
        e(f"app.yaml: unknown key {k!r}")
    for bk in ("critical", "bootstrap", "suspend", "defaults"):
        if bk in meta and not isinstance(meta[bk], bool):
            e(f"app.yaml {bk} must be true/false")
    if "order" in meta and (not isinstance(meta["order"], int) or not (meta.get("critical") or meta.get("bootstrap"))):
        e("app.yaml order must be an integer and only set on critical or bootstrap apps")
    if "deploy_timeout" in meta and not (isinstance(meta["deploy_timeout"], int) and 30 <= meta["deploy_timeout"] <= 3600):
        e("app.yaml deploy_timeout must be an integer between 30 and 3600 (seconds)")

    rel = meta.get("reload")
    if rel is not None:
        if not isinstance(rel, dict) or not any(k in rel for k in ("http_post", "signal", "method")):
            e("app.yaml reload must be a map with 'http_post', 'signal', or 'method'")
        else:
            rkeys = {"service", "http_post", "signal", "method", "netns", "timeout", "insecure", "expect"}
            for rk in sorted(set(rel) - rkeys):
                e(f"app.yaml reload: unknown key {rk!r}")
            if "service" in rel and rel["service"] not in (c.get("services") or {}):
                e("app.yaml reload.service must name a service in compose.yaml")
            if "method" in rel and rel["method"] != "none":
                e(f"app.yaml reload.method must be 'none' (got {rel['method']!r})")
            if "timeout" in rel and (not isinstance(rel["timeout"], int) or rel["timeout"] <= 0):
                e("app.yaml reload.timeout must be a positive integer")

    for fs in meta.get("files") or []:
        if not isinstance(fs, dict) or not isinstance(fs.get("dest"), str):
            e(f"app.yaml files entries must be maps with dest ({fs})")
            continue
        if not fs["dest"].startswith("/mnt/") or ".." in fs["dest"].split("/"):
            e(f"app.yaml files dest must be an absolute /mnt/... path without '..' ({fs['dest']})")
        has_tmpl, has_comp = "template" in fs, "compiled" in fs
        if has_tmpl == has_comp:
            e(f"app.yaml files entry must set exactly one of 'template' or 'compiled' ({fs['dest']})")
        elif has_tmpl:
            tp = os.path.join(d, fs["template"])
            if not os.path.isfile(tp):
                e(f"app.yaml files template {fs['template']!r} does not exist")
            else:
                _check_op_refs(open(tp).read(), f"{name}: {fs['template']}", errs)
        elif fs["compiled"] not in COMPILED_KEYS:
            e(f"app.yaml files compiled key {fs['compiled']!r} unknown (expected one of {sorted(COMPILED_KEYS)})")

    for ds in meta.get("datasets") or []:
        if not isinstance(ds, dict) or not isinstance(ds.get("name"), str):
            e(f"app.yaml datasets entries must be maps with name ({ds})")
            continue
        dn = ds["name"].strip("/")
        if not DATASET_RE.fullmatch(dn) or ".." in dn.split("/"):
            e(f"app.yaml dataset name invalid ({ds['name']!r})")
        if "properties" in ds and not isinstance(ds["properties"], dict):
            e("app.yaml dataset properties must be a map")
        if "owner" in ds and not re.match(r"^\d+:\d+$", str(ds["owner"])):
            e(f"app.yaml dataset owner must be uid:gid ({ds['owner']})")
        if "mode" in ds:
            try:
                int(str(ds["mode"]), 8)
            except ValueError:
                e(f"app.yaml dataset mode must be octal ({ds['mode']})")

    if "compile_aliases" in meta:
        ca = meta["compile_aliases"]
        if not isinstance(ca, list) or not all(isinstance(x, str) and x in shared for x in ca):
            e("app.yaml compile_aliases must be a list of network names defined in truenas/networks.yaml")

    if "east_west" in meta:
        ew = meta["east_west"]
        if not isinstance(ew, list) or not all(isinstance(x, str) and re.fullmatch(r"[a-zA-Z0-9_]+", x) for x in ew):
            e("app.yaml east_west must be a list of alphanumeric/underscore group names")

    if "ingress" in meta and meta["ingress"] is not None:
        raw_ing = meta["ingress"]
        ing_list = raw_ing if isinstance(raw_ing, list) else [raw_ing]
        for idx, item in enumerate(ing_list):
            if not isinstance(item, dict) or not isinstance(item.get("host"), str) or not item["host"]:
                e(f"app.yaml ingress[{idx}] must be a map with non-empty string 'host'")
                continue
            if "port" not in item and "cluster" not in item:
                e(f"app.yaml ingress[{idx}] requires 'port' (or 'cluster' referencing an existing cluster)")
            if "port" in item and (not isinstance(item["port"], int) or not (1 <= item["port"] <= 65535)):
                e(f"app.yaml ingress[{idx}].port must be an integer 1..65535")
            if "extra_hosts" in item and (not isinstance(item["extra_hosts"], list)
                                          or not all(isinstance(x, str) and x for x in item["extra_hosts"])):
                e(f"app.yaml ingress[{idx}].extra_hosts must be a list of non-empty strings")

    v = meta.get("validate")
    if v is not None:
        if not isinstance(v, dict) or v.get("service") not in (c.get("services") or {}):
            e("app.yaml validate.service must name a service in compose.yaml")
        elif not isinstance(v.get("args", []), list):
            e("app.yaml validate.args must be a list")

    ds_cfg = meta.get("dashboards")
    if ds_cfg is not None:
        if not isinstance(ds_cfg, dict) or not ds_cfg.get("dir"):
            e("app.yaml dashboards must be a map with dir")
        else:
            ddir = os.path.join(d, ds_cfg["dir"])
            folders = ds_cfg.get("folders") or {}
            if not isinstance(folders, dict):
                e("app.yaml dashboards.folders must be a map")
            if ds_cfg.get("default_folder") and ds_cfg["default_folder"] not in folders:
                e(f"app.yaml dashboards.default_folder {ds_cfg['default_folder']!r} not in folders")
            for fn, fk in (ds_cfg.get("folder_map") or {}).items():
                if fk not in folders:
                    e(f"app.yaml dashboards.folder_map[{fn!r}] -> {fk!r} not in folders")
            if not os.path.isdir(ddir):
                e(f"app.yaml dashboards.dir {ds_cfg['dir']!r} does not exist")
            else:
                seen_uids = {}
                for fn in sorted(os.listdir(ddir)):
                    if not fn.endswith(".json"):
                        continue
                    fpath = os.path.join(ddir, fn)
                    raw_d = open(fpath).read()
                    if LEAK.search(raw_d):
                        e(f"dashboards/{fn}: forbidden op:// ref or domain string")
                    try:
                        dj = json.loads(raw_d)
                    except Exception as ex:  # noqa: BLE001
                        e(f"dashboards/{fn}: invalid JSON ({ex})")
                        continue
                    uid, title = dj.get("uid"), dj.get("title")
                    if not isinstance(uid, str) or not uid:
                        e(f"dashboards/{fn}: missing string uid")
                    elif uid in seen_uids:
                        e(f"dashboards/{fn}: duplicate uid {uid!r} (also in {seen_uids[uid]})")
                    else:
                        seen_uids[uid] = fn
                    if not isinstance(title, str) or not title:
                        e(f"dashboards/{fn}: missing string title")

    seen_dirs = []
    for ds in meta.get("dirs") or []:
        if not isinstance(ds, dict) or not isinstance(ds.get("path"), str):
            e(f"app.yaml dirs entries must be maps with path ({ds})")
            continue
        dp = ds["path"].rstrip("/")
        if not dp.startswith("/mnt/") or ".." in dp.split("/"):
            e(f"app.yaml dir path must be an absolute /mnt/... path without '..' ({ds['path']})")
        if "owner" in ds and not re.match(r"^\d+:\d+$", str(ds["owner"])):
            e(f"app.yaml dir owner must be uid:gid ({ds['owner']})")
        if "mode" in ds:
            try:
                int(str(ds["mode"]), 8)
            except ValueError:
                e(f"app.yaml dir mode must be octal ({ds['mode']})")
        for prev in seen_dirs:
            if prev.startswith(dp + "/"):
                e(f"app.yaml dir parent {dp} must appear before child {prev}")
        seen_dirs.append(dp)
    return errs


def lint_cross_app(apps_root, apps, defaults_doc=None):
    """Cross-app static checks: unique service names on shared networks, static IPs, host ports, ingress hosts."""
    errs = []
    net_services = {}  # (net_name, svc_name) -> app
    net_ips = {}       # (net_name, ip) -> (app, svc)
    host_ports = {}    # (host_ip, port, proto) -> (app, svc)
    ing_hosts = {}     # host -> app
    ing_filters = {}   # oauth2 filter_name -> app

    for a in apps:
        d = os.path.join(apps_root, a)
        src, meta = rt.load_app(d)
        c = rt.apply_compose_defaults(src, defaults_doc=defaults_doc, meta=meta)
        c_nets = rt.compose_networks(c)
        for sname, s in (c.get("services") or {}).items():
            sn = (s or {}).get("networks")
            joined = list(sn.keys()) if isinstance(sn, dict) else (list(sn) if isinstance(sn, list) else [])
            for nk in joined:
                dnet, ext = c_nets.get(nk, (nk, False))
                if ext and dnet in ("apps", "monitoring"):
                    prev = net_services.get((dnet, sname))
                    if prev and prev != a:
                        errs.append(f"cross-app: service name {sname!r} on shared network {dnet!r} collides between {prev} and {a}")
                    net_services[(dnet, sname)] = a
        for sname, dnet, ip in rt.desired_ips(c):
            prev = net_ips.get((dnet, ip))
            if prev:
                errs.append(f"cross-app: static IP {ip} on network {dnet!r} collides between {prev[0]}/{prev[1]} and {a}/{sname}")
            net_ips[(dnet, ip)] = (a, sname)
        for sname, hip, port, proto in rt.desired_ports(c):
            key = (hip, port, proto)
            prev = host_ports.get(key)
            if prev:
                errs.append(f"cross-app: host port {hip}:{port}/{proto} collides between {prev[0]}/{prev[1]} and {a}/{sname}")
            host_ports[key] = (a, sname)
        for ing in rt.iter_ingress(a, meta):
            for h in [ing["host"], *ing["extra_hosts"]]:
                prev = ing_hosts.get(h)
                if prev:
                    errs.append(f"cross-app: ingress host {h!r} collides between {prev} and {a}")
                ing_hosts[h] = a
            if ing["auth"]:
                fn = ing["auth"]["filter_name"]
                prev = ing_filters.get(fn)
                if prev:
                    errs.append(f"cross-app: OAuth2 filter {fn!r} collides between {prev} and {a}")
                ing_filters[fn] = a

    # Verify cross-app compilation succeeds cleanly
    repo_root = os.path.dirname(os.path.dirname(os.path.abspath(apps_root)))
    try:
        rt.compile_checkout(repo_root)
    except Exception as ex:  # noqa: BLE001
        errs.append(f"cross-app: compile_checkout failed: {ex}")
    return errs


def lint_truenas_meta(apps_root, app_names):
    errs = []
    troot = os.path.dirname(os.path.abspath(apps_root))
    retired_p = os.path.join(troot, "retired.yaml")
    if os.path.exists(retired_p):
        doc = yaml.safe_load(open(retired_p)) or {}
        ret = doc.get("retired")
        if not isinstance(ret, list) or not all(isinstance(x, str) and x for x in ret):
            errs.append("retired.yaml: 'retired' must be a list of non-empty app names")
        else:
            for r in ret:
                if r in app_names:
                    errs.append(f"retired.yaml: {r!r} still exists in truenas/apps/")
    host_p = os.path.join(troot, "host", "host.yaml")
    if os.path.exists(host_p):
        hdoc = yaml.safe_load(open(host_p)) or {}
        files = hdoc.get("files")
        if not isinstance(files, list):
            errs.append("host/host.yaml: 'files' must be a list")
        else:
            for item in files:
                if not isinstance(item, dict) or not item.get("src") or not item.get("dest"):
                    errs.append(f"host/host.yaml: entry missing src/dest ({item})")
                    continue
                src_p = os.path.join(troot, "host", item["src"])
                if not os.path.isfile(src_p):
                    errs.append(f"host/host.yaml: missing src {item['src']!r}")
                elif src_p.endswith(".py"):
                    try:
                        ast.parse(open(src_p).read(), filename=src_p)
                    except SyntaxError as ex:
                        errs.append(f"host/{item['src']}: python syntax error: {ex}")
                if "owner" in item and not re.match(r"^\d+:\d+$", str(item["owner"])):
                    errs.append(f"host/host.yaml: owner must be uid:gid ({item['owner']})")
                if "mode" in item:
                    try:
                        int(str(item["mode"]), 8)
                    except ValueError:
                        errs.append(f"host/host.yaml: mode must be octal ({item['mode']})")
    lib_dir = os.path.join(troot, "reconciler", "reconciler_lib")
    if os.path.isdir(lib_dir):
        for fn in sorted(os.listdir(lib_dir)):
            if fn.endswith(".py"):
                lp = os.path.join(lib_dir, fn)
                try:
                    ast.parse(open(lp).read(), filename=lp)
                except SyntaxError as ex:
                    errs.append(f"reconciler_lib/{fn}: python syntax error: {ex}")
    return errs


def main():
    root = sys.argv[1] if len(sys.argv) > 1 else os.path.join(os.path.dirname(__file__), "..", "apps")
    repo_root = os.path.dirname(os.path.dirname(os.path.abspath(root)))
    defaults_doc = rt.load_defaults(repo_root)
    errs, shared = [], shared_networks(root)
    apps = [a for a in sorted(os.listdir(root)) if os.path.isfile(os.path.join(root, a, "compose.yaml"))]
    for a in apps:
        errs += lint_app(os.path.join(root, a), shared, defaults_doc=defaults_doc)
    errs += lint_cross_app(root, apps, defaults_doc=defaults_doc)
    errs += lint_truenas_meta(root, set(apps))
    for x in errs:
        print(f"::error::{x}" if os.environ.get("GITHUB_ACTIONS") else x)
    print(f"{'FAIL' if errs else 'OK'}: {len(errs)} violation(s)")
    return 1 if errs else 0


if __name__ == "__main__":
    sys.exit(main())
