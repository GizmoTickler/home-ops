"""Subprocess helpers, TrueNAS middleware (`midclt`), Docker networks, datasets, reload hooks, and health probes."""

import json, os, re, socket, ssl, subprocess, sys
import yaml

from . import runtime as rt


def sh(cmd, timeout=60, input=None):
    """Run a command, never through a shell. Returns CompletedProcess (text). Patched in tests."""
    return subprocess.run(cmd, input=input, capture_output=True, text=True, timeout=timeout)


def midclt(*args, payload=None, job=False, timeout=900):
    cmd = ["midclt", "call"] + (["-j"] if job else []) + list(args)
    if payload is not None:
        cmd.append("-")
    p = rt.sh(cmd, timeout=timeout, input=None if payload is None else json.dumps(payload))
    if p.returncode != 0:
        # -j prints progress bars on stderr before the error; keep the last meaningful line(s)
        err = "\n".join(x for x in re.sub(r"\x1b\[[0-9;]*[A-Za-z]", "", p.stderr).splitlines()
                        if x.strip() and not x.startswith(("Status:", "Total Progress:")))
        raise RuntimeError(f"midclt {' '.join(args)} failed: {err.strip()[-800:]}")
    out = p.stdout.strip()
    # -j prints job progress lines before the JSON result; the result is the last line
    last = out.splitlines()[-1] if out else "null"
    try:
        return json.loads(last)
    except json.JSONDecodeError:
        return out


def prefetch_apps(ctx):
    """Fetch all apps + configs in a single middleware call (~0.6s vs ~30s for 80 serial calls).
    Returns True if the cache was populated with configs, False if falling back to per-app calls."""
    try:
        rows = rt.midclt("app.query", "[]", '{"extra":{"retrieve_config":true}}')
    except Exception as e:  # noqa: BLE001
        ctx.log(f"prefetch: app.query retrieve_config failed ({e}); falling back to per-app queries")
        ctx.app_cache = None
        return False
    if not isinstance(rows, list):
        ctx.app_cache = None
        return False
    # Older mocks or non-config responses return rows without 'config'/'state'; only cache when complete
    if rows and not all(isinstance(r, dict) and "name" in r and "state" in r and "config" in r for r in rows):
        ctx.app_cache = None
        return False
    ctx.app_cache = {r["name"]: r for r in rows}
    return True


def invalidate_app_cache(ctx, name=None):
    """Invalidate cached app state after a mutating midclt call."""
    if ctx is None or ctx.app_cache is None:
        return
    if name is None:
        ctx.app_cache = None
    else:
        ctx.app_cache.pop(name, None)


def app_state(name):
    r = rt.midclt("app.query", json.dumps([["name", "=", name]]))
    return r[0] if r else None


def get_app_and_config(name, ctx=None):
    """Return (app_dict_or_None, live_config_or_None) using batch cache when available."""
    if ctx is not None and ctx.app_cache is not None:
        entry = ctx.app_cache.get(name)
        if entry is None:
            return None, None
        return entry, entry.get("config")
    app = rt.app_state(name)
    live = rt.midclt("app.config", name) if app else None
    return app, live


def ensure_started(name, ctx):
    a = rt.app_state(name)
    if a and a.get("state") in ("STOPPED", "CRASHED"):
        ctx.log(f"{name}: state {a.get('state')} after deploy -- starting")
        rt.midclt("app.start", name, job=True)
        invalidate_app_cache(ctx, name)


def container_status(name):
    try:
        return rt.sh(["docker", "ps", "-a", "--filter", f"label=com.docker.compose.project=ix-{name}",
                      "--format", "{{.Names}} {{.Status}}"], timeout=30).stdout.strip().replace("\n", "; ")
    except Exception as e:  # noqa: BLE001
        return f"(docker ps failed: {e})"


def wait_running(name, ctx, timeout=None):
    """State-aware wait. RUNNING -> True. DEPLOYING/STOPPING -> keep waiting up to `timeout`. CRASHED/STOPPED/absent
    -> failure once that terminal state has persisted for SETTLE s (TrueNAS briefly reports them while recreating)."""
    if timeout is None:
        timeout = rt.RUN_TIMEOUT
    start, st, terminal_since = rt._now(), None, None
    while True:
        a = rt.app_state(name)
        st = a.get("state") if a else None
        now = rt._now()
        if st == "RUNNING":
            return True
        if st in ("CRASHED", "STOPPED", None):
            terminal_since = terminal_since if terminal_since is not None else now
            if now - terminal_since >= rt.SETTLE:
                ctx.log(f"{name}: {st or 'ABSENT'} after deploy (terminal) -- containers: {rt.container_status(name)}")
                return False
        else:
            terminal_since = None
        if now - start >= timeout:
            ctx.log(f"{name}: not RUNNING after {int(timeout)} s (state={st}) -- containers: {rt.container_status(name)}")
            return False
        rt._sleep(rt.POLL)


def container_id(app, service):
    out = rt.sh(["docker", "ps", "-q", "--filter", f"label=com.docker.compose.project=ix-{app}",
                 "--filter", f"label=com.docker.compose.service={service}"], timeout=30).stdout.split()
    if not out:
        raise RuntimeError(f"no running container for {app}/{service}")
    return out[0]


def container_pid(app, service):
    cid = container_id(app, service)
    r = rt.sh(["docker", "inspect", "-f", "{{.State.Pid}}", cid], timeout=30)
    if r.returncode != 0:
        raise RuntimeError(f"docker inspect {app}/{service} failed")
    return r.stdout.strip()


def container_restarts(app):
    """Return {container_id: (running, restart_count)} for an app's containers."""
    r = rt.sh(["docker", "ps", "-aq", "--filter", f"label=com.docker.compose.project=ix-{app}"], timeout=30)
    ids = r.stdout.split() if r.returncode == 0 else []
    if not ids:
        return {}
    ins = rt.sh(["docker", "inspect", *ids], timeout=30)
    if ins.returncode != 0:
        return {}
    out = {}
    for c in json.loads(ins.stdout):
        st = c.get("State") or {}
        out[c.get("Id", "")] = (bool(st.get("Running")), int(c.get("RestartCount") or 0))
    return out


def _http_probe(url, insecure=False, expect=None, netns_pid=None, method="GET", timeout=10):
    """Run an HTTP(S) probe or reload request directly or inside a container's network namespace."""
    if netns_pid is not None:
        script = (
            "import ssl, sys, urllib.request\n"
            "u, ins, exp, meth, to = sys.argv[1], sys.argv[2] == '1', sys.argv[3], sys.argv[4], int(sys.argv[5])\n"
            "ctx = ssl._create_unverified_context() if ins else None\n"
            "req = urllib.request.Request(u, data=(b'' if meth == 'POST' else None), method=meth)\n"
            "with urllib.request.urlopen(req, timeout=to, context=ctx) as r:\n"
            "    body = r.read(65536).decode('utf-8', 'replace')\n"
            "    if r.status >= 400:\n"
            "        raise SystemExit(f'HTTP {r.status}')\n"
            "    if exp and exp not in body:\n"
            "        raise SystemExit(f'body missing {exp!r}')\n"
        )
        r = rt.sh(["nsenter", f"--net=/proc/{netns_pid}/ns/net", sys.executable, "-c", script,
                   url, "1" if insecure else "0", expect or "", method, str(int(timeout))], timeout=int(timeout) + 10)
        if r.returncode != 0:
            raise RuntimeError((r.stderr.strip().splitlines() or r.stdout.strip().splitlines() or ["http probe failed"])[-1])
        return
    c = ssl._create_unverified_context() if insecure else None
    req = rt.urllib.request.Request(url, data=(b"" if method == "POST" else None), method=method) if method != "GET" else url
    with rt.urllib.request.urlopen(req, timeout=int(timeout), context=c) as r:
        body = r.read(65536).decode("utf-8", "replace")
        if r.status >= 400:
            raise RuntimeError(f"HTTP {r.status}")
        if expect and expect not in body:
            raise RuntimeError(f"body missing {expect!r}")


def reload_app(name, reload_spec, ctx):
    """Attempt in-place config reload for file-only changes (http_post, signal, or method=none).
    Raises RuntimeError on failure so the caller can fall back cleanly to app.redeploy."""
    method = reload_spec.get("method")
    if method == "none":
        ctx.log(f"{name}: config hot-reloaded by app watcher (no container restart)")
        return True
    svc = reload_spec.get("service", name)
    timeout = int(reload_spec.get("timeout", 15))
    if "http_post" in reload_spec:
        use_netns = reload_spec.get("netns", True)
        pid = rt.container_pid(name, svc) if use_netns else None
        rt._http_probe(reload_spec["http_post"], bool(reload_spec.get("insecure")),
                       reload_spec.get("expect"), netns_pid=pid, method="POST", timeout=timeout)
        ctx.log(f"{name}: reloaded in-place via POST {reload_spec['http_post']}")
        return True
    if "signal" in reload_spec:
        sig = str(reload_spec["signal"])
        cid = container_id(name, svc)
        r = rt.sh(["docker", "kill", f"--signal={sig}", cid], timeout=timeout)
        if r.returncode != 0:
            raise RuntimeError(r.stderr.strip()[-300:] or f"docker kill {sig} failed")
        ctx.log(f"{name}: reloaded in-place via signal {sig}")
        return True
    raise RuntimeError(f"invalid reload spec for {name}")


def healthy(meta, name, ctx, timeout_override=None, skip_min_ready=False):
    """Probe after RUNNING. Supports tcp and http inside `netns: <service>`, `expect` body checks, and `min_ready`
    restart-stability confirmation."""
    h = meta.get("health")
    if not h:
        return True
    expect = h.get("expect")
    min_ready = 0 if skip_min_ready else int(h.get("min_ready", rt.cfg_get(ctx.cfg, "min_ready_seconds")) or 0)

    def probe_once():
        if "tcp" in h and h.get("netns"):
            host, port = h["tcp"].rsplit(":", 1)
            pid = rt.container_pid(name, h["netns"])
            r = rt.sh(["nsenter", f"--net=/proc/{pid}/ns/net", sys.executable, "-c",
                       "import socket,sys;socket.create_connection((sys.argv[1],int(sys.argv[2])),5).close()",
                       host, port], timeout=20)
            if r.returncode != 0:
                raise RuntimeError((r.stderr.strip().splitlines() or ["probe failed"])[-1])
        elif "tcp" in h:
            host, port = h["tcp"].rsplit(":", 1)
            socket.create_connection((host, int(port)), timeout=5).close()
        elif "http" in h and h.get("netns"):
            pid = rt.container_pid(name, h["netns"])
            rt._http_probe(h["http"], bool(h.get("insecure")), expect, netns_pid=pid)
        else:
            rt._http_probe(h["http"], bool(h.get("insecure")), expect)

    budget = int(timeout_override if timeout_override is not None else h.get("timeout", 120))
    deadline, err = rt._now() + budget, None
    while rt._now() < deadline:
        try:
            probe_once()
            if min_ready > 0:
                before = rt.container_restarts(name)
                if not before or any(not run for run, _ in before.values()):
                    raise RuntimeError("app containers not running for min_ready check")
                rt._sleep(min_ready)
                after = rt.container_restarts(name)
                if set(after) != set(before) or any(not run for run, _ in after.values()):
                    raise RuntimeError("container restarted/disappeared during min_ready soak")
                for cid, (_, cnt_b) in before.items():
                    if after[cid][1] != cnt_b:
                        raise RuntimeError(f"container {cid[:12]} restarted during min_ready soak")
                probe_once()
            return True
        except Exception as e:  # noqa: BLE001
            err = e
            rt._sleep(5)
    ctx.log(f"{name}: health probe failed: {err}; containers: {rt.container_status(name)}")
    return False


def ensure_datasets(meta, ctx, name):
    """Create declared ZFS datasets via TrueNAS middleware if missing (create-only; never deletes datasets).
    Fast-paths via os.path.ismount('/mnt/<dataset>') so existing datasets incur zero midclt overhead."""
    changed = False
    for ds in meta.get("datasets") or []:
        ds_name = ds["name"].strip("/")
        mountpoint = f"/mnt/{ds_name}"
        exists = os.path.ismount(mountpoint)
        if not exists:
            q = rt.midclt("pool.dataset.query", json.dumps([["id", "=", ds_name]]))
            exists = bool(q)
        if not exists:
            if os.path.lexists(mountpoint) and os.path.isdir(mountpoint) and os.listdir(mountpoint):
                raise RuntimeError(f"dataset {ds_name}: non-empty directory exists at {mountpoint} -- migrate by hand")
            props = dict(ds.get("properties") or {})
            payload = {"name": ds_name, **props}
            ctx.log(f"{name}: create ZFS dataset {ds_name}" + (" (dry-run)" if ctx.dry else ""))
            if not ctx.dry:
                rt.midclt("pool.dataset.create", payload=payload)
            changed = True
        if ("owner" in ds or "mode" in ds) and (exists or not ctx.dry):
            dir_spec = {"path": mountpoint}
            if "owner" in ds:
                dir_spec["owner"] = ds["owner"]
            if "mode" in ds:
                dir_spec["mode"] = ds["mode"]
            if os.path.isdir(mountpoint):
                changed |= rt.ensure_dir(dir_spec, ctx, name)
    return changed


def load_networks(path):
    if not os.path.exists(path):
        return []
    with open(path) as f:
        return (yaml.safe_load(f) or {}).get("networks") or []


def ensure_networks(path, ctx):
    """Create the shared networks from truenas/networks.yaml that do not exist yet. Returns False on any problem."""
    nets = load_networks(path)
    ctx.shared_nets = {n["name"]: n for n in nets}
    ok = True
    for n in nets:
        name = n["name"]
        r = rt.sh(["docker", "network", "inspect", name], timeout=30)
        if r.returncode == 0:
            live = json.loads(r.stdout)[0]
            subnets = [c.get("Subnet") for c in (live.get("IPAM") or {}).get("Config") or []]
            parent = (live.get("Options") or {}).get("parent")
            if live.get("Driver") != n["driver"] or n["subnet"] not in subnets or parent != n.get("parent"):
                ctx.log(f"network {name}: live spec differs from networks.yaml (driver={live.get('Driver')} "
                        f"subnets={subnets} parent={parent}) -- not changed")
                ok = False
            continue
        cmd = ["docker", "network", "create", "--driver", n["driver"], "--subnet", n["subnet"],
               "--ipv6=false", "--label", "managed-by=truenas-reconciler"]
        if n.get("gateway"):
            cmd += ["--gateway", n["gateway"]]
        if n.get("parent"):
            cmd += ["-o", f"parent={n['parent']}"]
        if n.get("internal"):
            cmd.append("--internal")
        if ctx.dry:
            ctx.log(f"network {name}: absent -- would create ({n['driver']} {n['subnet']})")
            continue
        r = rt.sh(cmd + [name], timeout=60)
        if r.returncode != 0:
            ctx.log(f"network {name}: create FAILED: {r.stderr.strip()[-300:]}")
            ok = False
        else:
            ctx.log(f"network {name}: created ({n['driver']} {n['subnet']})")
    return ok


def deploy_compose(name, compose, exists):
    if exists:
        rt.midclt("app.update", name, payload={"custom_compose_config": compose}, job=True)
    else:
        rt.midclt("app.create", payload={"app_name": name, "custom_app": True, "custom_compose_config": compose}, job=True)
