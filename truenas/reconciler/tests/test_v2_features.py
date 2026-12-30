"""Unit tests for reconciler v2 upgrades: batch prefetch, circuit breaker, suspend/resume,
in-place reload, declarative ZFS datasets, Docker GC, Connect isolation, compiler, and cross-app lint."""

import importlib.util, json, os, subprocess, sys, types

import pytest
import yaml
from prometheus_client.parser import text_string_to_metric_families

from conftest import ME, compose, make_app, rc

REPO_ROOT = os.path.abspath(os.path.join(os.path.dirname(__file__), "..", "..", ".."))
EAST_WEST_PATH = os.path.join(REPO_ROOT, "truenas", "host", "apps-east-west-nft.py")
LAUNCHER_PATH = os.path.join(REPO_ROOT, "truenas", "host", "launcher.py")
LINT_PATH = os.path.join(REPO_ROOT, "truenas", "reconciler", "lint.py")
CI_VAL_PATH = os.path.join(REPO_ROOT, "truenas", "reconciler", "ci_validate.py")


def _load(name, path):
    spec = importlib.util.spec_from_file_location(name, path)
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


def _cp(rc_=0, out="", err=""):
    return subprocess.CompletedProcess([], rc_, out, err)


# ---- 1. Batch prefetch ----------------------------------------------------------------------------------
def test_prefetch_apps_populates_cache_and_avoids_per_app_queries(ctx, monkeypatch):
    calls = []

    def fake_mid(*args, **kw):
        calls.append(args)
        if args[0] == "app.query" and len(args) == 3:
            return [
                {"name": "alpha", "state": "RUNNING", "custom_app": True, "config": {"services": {"a": {}}}},
                {"name": "beta", "state": "STOPPED", "custom_app": True, "config": {"services": {"b": {}}}},
            ]
        raise AssertionError(f"unexpected midclt call: {args}")

    monkeypatch.setattr(rc, "midclt", fake_mid)
    assert rc.prefetch_apps(ctx) is True
    app, live = rc.get_app_and_config("alpha", ctx)
    assert app["state"] == "RUNNING" and live == {"services": {"a": {}}}
    assert rc.get_app_and_config("missing", ctx) == (None, None)
    assert len(calls) == 1


# ---- 2. Rollback circuit breaker ------------------------------------------------------------------------
def test_circuit_breaker_stops_flapping_and_force_bypasses(tmp_path, ctx, mid, clock, monkeypatch):
    monkeypatch.setattr(rc, "apply_ui", lambda *a: False)
    monkeypatch.setattr(rc, "preflight", lambda *a: [])
    monkeypatch.setattr(rc, "container_status", lambda n: "c1 Up")

    old_c = compose("repo/x:1.0@sha256:aa")
    bad_c = compose("repo/x:2.0@sha256:bb")
    mid.add("app", old_c)
    d = make_app(tmp_path / "apps", "app", bad_c, {})

    # Forward deploy fails health, rollback succeeds -> RUNNING on old_c
    calls = {"h": 0}
    monkeypatch.setattr(rc, "healthy", lambda *a, **k: (calls.__setitem__("h", calls["h"] + 1) or calls["h"] >= 2))
    mid.script["app"] = ["RUNNING"]
    assert rc.reconcile_app(d, ctx) is False
    assert "app" in ctx.state["failed_deploys"]
    assert mid.apps["app"]["config"] == old_c

    # Next 10-min tick: circuit breaker is OPEN -> zero mutating midclt calls!
    mid.calls.clear()
    clock.now += 600
    assert rc.reconcile_app(d, ctx) is False
    assert mid.mutations() == []
    assert ctx.circuit_open["app"] is True
    assert any("circuit breaker OPEN" in ln for ln in ctx.log_lines)

    # Metrics expose app_circuit_open == 1
    prom = rc.render_metrics({"app": False}, 0, False, int(clock.now), {}, {"circuit_open": ctx.circuit_open})
    fams = {f.name: f for f in text_string_to_metric_families(prom)}
    assert fams["truenas_apps_gitops_app_circuit_open"].samples[0].value == 1.0

    # --force bypasses circuit breaker and clears it on success
    ctx.force = True
    monkeypatch.setattr(rc, "healthy", lambda *a, **k: True)
    assert rc.reconcile_app(d, ctx) is True
    assert mid.apps["app"]["config"] == bad_c
    assert "app" not in ctx.state.get("failed_deploys", {})
    assert ctx.circuit_open["app"] is False


# ---- 3. Suspend & resume --------------------------------------------------------------------------------
def test_suspend_via_cli_app_yaml_and_expiry(tmp_path, mid, clock, monkeypatch):
    monkeypatch.setattr(rc, "apply_ui", lambda *a: False)
    monkeypatch.setattr(rc, "preflight", lambda *a: [])
    monkeypatch.setattr(rc, "sh", lambda cmd, **k: _cp(1, "", "none"))

    co = tmp_path / "co"
    apps = co / "truenas" / "apps"
    old_c, new_c = compose("repo/a:1@sha256:aa"), compose("repo/a:2@sha256:bb")
    make_app(apps, "alpha", new_c, {})
    make_app(apps, "paused", new_c, {"suspend": True})
    mid.add("alpha", old_c)
    mid.add("paused", old_c)

    sd = tmp_path / "state"
    tf = tmp_path / "tf"
    tf.mkdir()
    cfg_p = tmp_path / "cfg.json"
    cfg_p.write_text(json.dumps({
        "repo": "https://github.com/o/r.git", "checkout": str(co),
        "state_dir": str(sd), "metrics_dir": str(tf),
        "connect_url": "http://c", "connect_token": "t",
    }))

    # Imperative --suspend alpha --for 1h
    assert rc.main(["--config", str(cfg_p), "--suspend", "alpha", "--for", "1h", "--reason", "debug"]) == 0
    assert rc.main(["--config", str(cfg_p), "--no-pull"]) == 0
    assert mid.mutations() == []  # both alpha and paused skipped
    prom = (tf / "apps_gitops.prom").read_text()
    fams = {f.name: f for f in text_string_to_metric_families(prom)}
    susp_vals = {s.labels["app"]: s.value for s in fams["truenas_apps_gitops_app_suspended"].samples}
    assert susp_vals == {"alpha": 1.0, "paused": 1.0}

    # Advance clock past 1h -> alpha auto-resumes and deploys; paused stays suspended
    clock.now += 3601
    mid.script["alpha"] = ["RUNNING"]
    assert rc.main(["--config", str(cfg_p), "--no-pull"]) == 0
    assert mid.apps["alpha"]["config"] == new_c
    assert mid.apps["paused"]["config"] == old_c

    # --resume clears explicit pause
    assert rc.main(["--config", str(cfg_p), "--suspend", "alpha", "--for", "indefinite"]) == 0
    assert rc.main(["--config", str(cfg_p), "--resume", "alpha"]) == 0
    st = json.loads((sd / "state.json").read_text())
    assert "alpha" not in st.get("suspended", {})


# ---- 4. In-place reload hooks ---------------------------------------------------------------------------
def test_inplace_reload_avoids_redeploy_and_falls_back_on_error(tmp_path, ctx, mid, clock, monkeypatch):
    monkeypatch.setattr(rc, "apply_ui", lambda *a: False)
    monkeypatch.setattr(rc, "preflight", lambda *a: [])
    monkeypatch.setattr(rc, "healthy", lambda *a, **k: True)

    dest = tmp_path / "cfg" / "rules.yaml"
    dest.parent.mkdir()
    dest.write_text("v1\n")
    c = compose()
    mid.add("vmalert", c)
    meta = {
        "files": [{"template": "rules.tmpl", "dest": str(dest), "owner": ME, "mode": "0644"}],
        "reload": {"http_post": "http://127.0.0.1:8880/-/reload"},
    }
    d = make_app(tmp_path / "apps", "vmalert", c, meta, {"rules.tmpl": "v2\n"})

    reloaded = []
    monkeypatch.setattr(rc, "reload_app", lambda n, spec, c_: reloaded.append((n, spec)) or True)
    assert rc.reconcile_app(d, ctx) is True
    assert reloaded == [("vmalert", meta["reload"])]
    assert mid.mutations() == []  # zero container recreate!
    assert dest.read_text() == "v2\n"

    # If reload raises, cleanly fall back to app.redeploy
    (tmp_path / "apps" / "vmalert" / "rules.tmpl").write_text("v3\n")
    mid.script["vmalert"] = ["RUNNING"]
    monkeypatch.setattr(rc, "reload_app", lambda *a: (_ for _ in ()).throw(RuntimeError("HTTP 500")))
    assert rc.reconcile_app(d, ctx) is True
    assert [m for m, *_ in mid.mutations()] == ["app.redeploy"]
    assert dest.read_text() == "v3\n"


# ---- 5. Declarative ZFS datasets ------------------------------------------------------------------------
def test_ensure_datasets_creates_missing_and_skips_mounted(tmp_path, ctx, mid, monkeypatch):
    created = []
    orig_mid = mid.__call__

    def fake_mid(*args, payload=None, **kw):
        if args[0] == "pool.dataset.query":
            return []
        if args[0] == "pool.dataset.create":
            created.append(payload)
            return {"id": payload["name"]}
        return orig_mid(*args, payload=payload, **kw)

    monkeypatch.setattr(rc, "midclt", fake_mid)
    monkeypatch.setattr(rc.os.path, "ismount", lambda p: p == "/mnt/flashstor/apps/existing")
    meta = {
        "datasets": [
            {"name": "flashstor/apps/existing"},
            {"name": "flashstor/apps/newapp-config", "properties": {"recordsize": "16K"}},
        ]
    }
    assert rc.ensure_datasets(meta, ctx, "newapp") is True
    assert created == [{"name": "flashstor/apps/newapp-config", "recordsize": "16K"}]


# ---- 6. Connect outage isolates op:// apps while non-op:// apps continue --------------------------------
def test_connect_outage_lets_non_op_apps_converge(tmp_path, ctx, mid, monkeypatch):
    monkeypatch.setattr(rc, "apply_ui", lambda *a: False)
    monkeypatch.setattr(rc, "preflight", lambda *a: [])
    apps = tmp_path / "apps"
    c_op = compose("repo/a:1@sha256:aa")
    c_op["services"]["web"]["environment"] = {"TOK": "{{ op://Infra/a/TOK }}"}
    c_plain = compose("repo/b:1@sha256:bb")
    make_app(apps, "aaa-needs-op", c_op, {})
    make_app(apps, "bbb-plain", c_plain, {})
    make_app(apps, "ccc-needs-op", c_op, {})
    mid.add("bbb-plain", c_plain)

    monkeypatch.setattr(ctx, "_connect", lambda path: (_ for _ in ()).throw(rc.ConnectUnavailableError("down")))
    metas = {"aaa-needs-op": {}, "bbb-plain": {}, "ccc-needs-op": {}}
    res = rc.run_apps(str(apps), list(metas), metas, ctx)
    assert res == {"aaa-needs-op": False, "bbb-plain": True, "ccc-needs-op": False}
    assert ctx.connect_ok is False


# ---- 7. Docker GC preserves active, rollback, desired, and recent images --------------------------------
def test_prune_docker_protects_rollback_active_desired_and_recent(ctx, monkeypatch):
    now = 1_800_000_000.0
    removed_ids = []
    vol_pruned = []

    def fake_sh(cmd, **kw):
        if cmd[:3] == ["docker", "ps", "-aq"]:
            return _cp(0, "c1\n")
        if cmd[:4] == ["docker", "inspect", "--format", "{{.Image}}"]:
            return _cp(0, "sha256:active\n")
        if cmd[:4] == ["docker", "images", "-aq", "--no-trunc"]:
            return _cp(0, "sha256:active\nsha256:rollback\nsha256:desired\nsha256:recent\nsha256:old_junk\n")
        if cmd[:3] == ["docker", "image", "inspect"]:
            return _cp(0, json.dumps([
                {"Id": "sha256:active", "RepoTags": ["repo/a:1"], "RepoDigests": [], "Created": "2025-01-01T00:00:00Z"},
                {"Id": "sha256:rollback", "RepoTags": ["ix-rollback/a/web:prev"], "RepoDigests": [], "Created": "2025-01-01T00:00:00Z"},
                {"Id": "sha256:desired", "RepoTags": ["repo/d:2"], "RepoDigests": ["repo/d@sha256:dd"], "Created": "2025-01-01T00:00:00Z"},
                {"Id": "sha256:recent", "RepoTags": ["repo/r:3"], "RepoDigests": [], "Created": "2027-01-14T00:00:00Z"},
                {"Id": "sha256:old_junk", "RepoTags": ["repo/old:0"], "RepoDigests": [], "Created": "2025-01-01T00:00:00Z"},
            ]))
        if cmd[:3] == ["docker", "image", "rm"]:
            removed_ids.append(cmd[3])
            return _cp(0, "")
        if cmd[:3] == ["docker", "volume", "prune"]:
            vol_pruned.append(True)
            return _cp(0, "")
        return _cp(0, "")

    monkeypatch.setattr(rc, "sh", fake_sh)
    cnt, vp = rc.prune_docker(ctx.cfg, ctx, desired_images={"repo/d:2@sha256:dd"}, now=now, force=False)
    assert cnt == 1 and vp is True
    assert removed_ids == ["sha256:old_junk"] and vol_pruned == [True]
    # Rate-limited on immediate second call
    cnt2, vp2 = rc.prune_docker(ctx.cfg, ctx, desired_images={"repo/d:2@sha256:dd"}, now=now + 600, force=False)
    assert cnt2 == 0 and vp2 is False


# ---- 8. Launcher captures crash stderr into reconcile.log -----------------------------------------------
def test_launcher_logs_crash_stderr_traceback(tmp_path):
    launcher = _load("launcher_v2", LAUNCHER_PATH)
    co = tmp_path / "co"
    (co / "truenas" / "reconciler").mkdir(parents=True)
    (co / "truenas" / "reconciler" / "reconcile.py").write_text("raise RuntimeError('kaboom-sentinel-42')\n")
    sd = tmp_path / "state"
    sd.mkdir(mode=0o700)
    cfg_p = tmp_path / "cfg.json"
    cfg_p.write_text(json.dumps({"repo": "https://github.com/o/r.git", "checkout": str(co), "state_dir": str(sd)}))
    assert launcher.main(["--config", str(cfg_p), "--no-pull"]) == 1
    log = (sd / "reconcile.log").read_text()
    assert "CRITICAL: candidate reconciler crashed" in log
    assert "kaboom-sentinel-42" in log


# ---- 9. East-West policy JSON & idempotent hash skip ----------------------------------------------------
def test_east_west_policy_file_and_idempotent_skip(tmp_path, monkeypatch):
    ew = _load("ew_v2", EAST_WEST_PATH)
    pol_file = tmp_path / "policy.json"
    pol_file.write_text(json.dumps({
        "envoy_ip": "172.31.200.254",
        "webhook_ip": "172.31.200.253",
        "cloudflared": ["cloudflared"],
        "groups": {"media_cluster": ["radarr", "webhook"], "db_mesh": ["app1", "app2"]},
    }))
    pol = ew.load_policy(str(pol_file))
    recs = [
        {"name": "ix-radarr-radarr-1", "project": "radarr", "ip": "172.31.200.21"},
        {"name": "ix-app1-app1-1", "project": "app1", "ip": "172.31.200.31"},
        {"name": "ix-app2-app2-1", "project": "app2", "ip": "172.31.200.32"},
    ]
    rs = ew.render_ruleset("br-112233445566", recs, policy=pol)
    assert "set db_mesh" in rs and "ip saddr @db_mesh ip daddr @db_mesh counter accept" in rs

    # Idempotency check
    hpath = str(tmp_path / "nft.sha256")
    ew._write_hash(rs, hpath)
    monkeypatch.setattr(ew.os.path, "isdir", lambda p: False if "nf_conntrack_bridge" in p else True)
    monkeypatch.setattr(ew.subprocess, "run", lambda *a, **k: _cp(0, ""))
    assert ew._needs_apply(rs, hash_path=hpath, force=False) is False
    assert ew._needs_apply(rs + "# changed", hash_path=hpath, force=False) is True
    assert ew._needs_apply(rs, hash_path=hpath, force=True) is True


# ---- 10. Compiler, defaults injection, and cross-app lint -----------------------------------------------
def test_compose_defaults_and_compiler_end_to_end(tmp_path):
    defaults = yaml.safe_load(open(os.path.join(REPO_ROOT, "truenas", "defaults.yaml")))
    minimal = {"services": {"web": {"image": "repo/w:1.0@sha256:aa", "deploy": {"resources": {"limits": {"cpus": "1", "memory": "128M"}}}}}}
    out = rc.apply_compose_defaults(minimal, defaults_doc=defaults)
    s = out["services"]["web"]
    assert s["restart"] == "unless-stopped"
    assert s["logging"]["driver"] == "json-file"
    assert s["environment"]["TZ"] == "America/New_York"
    assert s["sysctls"]["net.ipv4.tcp_congestion_control"] == "bbr"

    # Opt-out via app.yaml defaults: false
    opted_out = rc.apply_compose_defaults(minimal, defaults_doc=defaults, meta={"defaults": False})
    assert "restart" not in opted_out["services"]["web"]

    # Real repo compile succeeds and includes Envoy, Gatus, East-West, and aliases
    comp = rc.compile_checkout(REPO_ROOT)
    assert "envoy_config" in comp["files"] and "gatus_endpoints" in comp["files"]
    assert len(comp["envoy_aliases"]) >= 30
    assert "radarr" in comp["east_west_policy"]["groups"]["media_cluster"]


def test_lint_cross_app_catches_collisions(tmp_path):
    lint = _load("lint_v2", LINT_PATH)
    troot = tmp_path / "truenas"
    (troot / "networks.yaml").parent.mkdir(parents=True)
    (troot / "networks.yaml").write_text(yaml.safe_dump({"networks": [{"name": "apps", "driver": "bridge", "subnet": "172.31.200.0/24"}]}))
    apps = troot / "apps"
    c1 = {
        "services": {"dup": {"image": "r/a:1@sha256:aa", "networks": {"apps": {"ipv4_address": "172.31.200.50"}},
                             "ports": [{"host_ip": "192.168.123.150", "published": 8080, "target": 80, "protocol": "tcp"}]}},
        "networks": {"apps": {"external": True}},
    }
    make_app(apps, "app1", c1, {"ingress": {"host": "same", "port": 80}})
    make_app(apps, "app2", c1, {"ingress": {"host": "same", "port": 80}})
    errs = lint.lint_cross_app(str(apps), ["app1", "app2"])
    joined = "\n".join(errs)
    assert "service name 'dup'" in joined
    assert "static IP 172.31.200.50" in joined
    assert "host port 192.168.123.150:8080/tcp" in joined
    assert "ingress host 'same'" in joined


def test_ci_validate_dummy_rendering():
    civ = _load("ci_val_v2", CI_VAL_PATH)
    assert civ.render_dummy_str("https://radarr.{{ op://Infrastructure/cluster-config/SECRET_DOMAIN }}") == "https://radarr.example.invalid"
    assert civ.render_dummy_str("{{ op://Infrastructure/radarr/API_KEY }}").startswith("ci-dummy-")
