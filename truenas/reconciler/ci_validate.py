#!/usr/bin/env python3
"""Pre-merge CI validation and PR diff generator for truenas/apps.

Runs without real 1Password secrets by substituting deterministic safe dummy values for {{ op://... }} refs:
  1. `docker compose config --quiet` on every rendered compose (with defaults + compiled aliases).
  2. Target-image `app.yaml` `validate:` commands (Envoy, vmalert, blackbox-exporter, etc.) on changed/selected apps.
  3. PR diff summary comparing base ref vs HEAD (affected apps, changed compose key paths, compiled artifact impact).
"""

import argparse, hashlib, os, shutil, subprocess, sys, tempfile
import yaml

_DIR = os.path.dirname(os.path.abspath(__file__))
if _DIR not in sys.path:
    sys.path.insert(0, _DIR)

import reconciler_lib.runtime as rt  # noqa: E402

DUMMY_DOMAIN = "example.invalid"


def _dummy_value(ref):
    low = ref.lower()
    if low.endswith("/secret_domain"):
        return DUMMY_DOMAIN
    if "email" in low:
        return "ci@example.invalid"
    if "url" in low or "endpoint" in low:
        return "https://ci.example.invalid"
    if "port" in low:
        return "8080"
    h = hashlib.sha256(ref.encode()).hexdigest()[:16]
    return f"ci-dummy-{h}"


def render_dummy_str(text):
    return rt.REF.sub(lambda m: _dummy_value(m.group(1)), text)


def render_dummy_obj(obj):
    if isinstance(obj, dict):
        return {k: render_dummy_obj(v) for k, v in obj.items()}
    if isinstance(obj, list):
        return [render_dummy_obj(v) for v in obj]
    if isinstance(obj, str):
        return render_dummy_str(obj)
    return obj


def render_app_dummy(repo_root, app_name, comp):
    appdir = os.path.join(repo_root, "truenas", "apps", app_name)
    src, meta = rt.load_app(appdir)
    out = rt.apply_compose_defaults(src, defaults_doc=comp.get("defaults"), meta=meta)
    tr = (comp.get("compose_transforms") or {}).get(app_name)
    if callable(tr):
        out = tr(out)
    desired = render_dummy_obj(out)
    rendered_files = []
    for fs in meta.get("files") or []:
        if "compiled" in fs:
            raw = (comp.get("files") or {})[fs["compiled"]]
        else:
            raw = open(os.path.join(appdir, fs["template"])).read()
        rendered_files.append((fs, render_dummy_str(raw)))
    return desired, meta, rendered_files


def check_compose_config(app_name, desired):
    tmp = tempfile.mkdtemp(prefix=f"ci-compose-{app_name}-")
    try:
        p = os.path.join(tmp, "compose.yaml")
        with open(p, "w") as f:
            yaml.safe_dump(desired, f, sort_keys=False, default_flow_style=False, width=1000)
        # Strip env_file entries that point to host-only secret paths on nas01 before docker compose config
        r = subprocess.run(["docker", "compose", "-f", p, "-p", f"ci-{app_name}", "config", "--quiet"],
                           capture_output=True, text=True, timeout=60)
        if r.returncode != 0:
            # Retry without host-only env_file if missing on CI runner
            if "env file" in r.stderr.lower() or "no such file or directory" in r.stderr.lower():
                stripped = yaml.safe_load(open(p).read())
                for s in (stripped.get("services") or {}).values():
                    if isinstance(s, dict):
                        s.pop("env_file", None)
                with open(p, "w") as f:
                    yaml.safe_dump(stripped, f, sort_keys=False, default_flow_style=False, width=1000)
                r = subprocess.run(["docker", "compose", "-f", p, "-p", f"ci-{app_name}", "config", "--quiet"],
                                   capture_output=True, text=True, timeout=60)
        return None if r.returncode == 0 else (r.stderr.strip()[-400:] or f"exit {r.returncode}")
    finally:
        shutil.rmtree(tmp, ignore_errors=True)


def run_ci_validate_image(app_name, desired, meta, rendered_files):
    v = meta.get("validate")
    if not v:
        return None
    svc = (desired.get("services") or {}).get(v["service"])
    if not svc:
        return f"validate service {v['service']!r} missing"
    img = svc["image"]
    tmp = tempfile.mkdtemp(prefix=f"ci-val-{app_name}-")
    try:
        args = ["docker", "run", "--rm", "--network", "none", "--read-only", "--cap-drop", "ALL",
                "--security-opt", "no-new-privileges:true", "--tmpfs", "/tmp:size=64m",
                "--entrypoint", v.get("entrypoint", v["service"])]
        if svc.get("user"):
            args += ["--user", str(svc["user"])]
        for idx, vol in enumerate(svc.get("volumes") or []):
            if not isinstance(vol, str):
                continue
            parts = vol.split(":")
            src, dst = parts[0], parts[1] if len(parts) > 1 else parts[0]
            if not src.startswith("/"):
                continue
            src_c = os.path.normpath(src)
            single = next(((fs, c) for fs, c in rendered_files if os.path.normpath(fs["dest"]) == src_c), None)
            if single is not None:
                fs, content = single
                f = os.path.join(tmp, f"f{idx}-{os.path.basename(src_c)}")
                open(f, "w").write(content)
                os.chmod(f, 0o644)
                args += ["-v", f"{f}:{dst}:ro"]
                continue
            mine = [(fs, c) for fs, c in rendered_files
                    if os.path.normpath(fs["dest"]) != src_c
                    and os.path.commonpath([src_c, os.path.normpath(fs["dest"])]) == src_c]
            if mine:
                d = os.path.join(tmp, f"d{idx}")
                os.makedirs(d, mode=0o755, exist_ok=True)
                for fs, content in mine:
                    out_p = os.path.join(d, os.path.relpath(os.path.normpath(fs["dest"]), src_c))
                    os.makedirs(os.path.dirname(out_p), mode=0o755, exist_ok=True)
                    open(out_p, "w").write(content)
                    os.chmod(out_p, 0o644)
                args += ["-v", f"{d}:{dst}:ro"]
            elif dst == "/certs" and app_name == "envoy":
                # Synthesize ephemeral self-signed wildcard cert so Envoy validates TLS contexts cleanly in CI
                cdir = os.path.join(tmp, "certs", "certificates")
                os.makedirs(cdir, mode=0o755, exist_ok=True)
                crt = os.path.join(cdir, f"{DUMMY_DOMAIN}.crt")
                key = os.path.join(cdir, f"{DUMMY_DOMAIN}.key")
                subprocess.run([
                    "openssl", "req", "-x509", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:prime256v1",
                    "-keyout", key, "-out", crt, "-days", "1", "-nodes", "-subj", f"/CN=*.{DUMMY_DOMAIN}",
                ], check=True, capture_output=True, timeout=30)
                os.chmod(crt, 0o644)
                os.chmod(key, 0o644)
                args += ["-v", f"{os.path.join(tmp, 'certs')}:/certs:ro"]
        r = subprocess.run(args + [img] + [str(a) for a in v.get("args", [])],
                           capture_output=True, text=True, timeout=int(v.get("timeout", 180)))
        if r.returncode != 0:
            return (r.stderr.strip() or r.stdout.strip())[-600:] or f"exit {r.returncode}"
        return None
    finally:
        shutil.rmtree(tmp, ignore_errors=True)


def compute_pr_diff(repo_root, base_ref):
    """Compare compiled state at `base_ref` vs working tree and return (affected_apps, markdown_report)."""
    wt = tempfile.mkdtemp(prefix="ci-base-wt-")
    try:
        r = subprocess.run(["git", "-C", repo_root, "worktree", "add", "--detach", wt, base_ref],
                           capture_output=True, text=True, timeout=60)
        if r.returncode != 0:
            return [], f"Unable to compare against `{base_ref}`: {r.stderr.strip()}"
        base_comp = rt.compile_checkout(wt)
        head_comp = rt.compile_checkout(repo_root)
        base_root = os.path.join(wt, "truenas", "apps")
        head_root = os.path.join(repo_root, "truenas", "apps")
        base_apps = set(d for d in os.listdir(base_root) if os.path.isfile(os.path.join(base_root, d, "compose.yaml"))) if os.path.isdir(base_root) else set()
        head_apps = set(d for d in os.listdir(head_root) if os.path.isfile(os.path.join(head_root, d, "compose.yaml"))) if os.path.isdir(head_root) else set()

        affected = []
        rows = []
        for app in sorted(base_apps | head_apps):
            if app not in base_apps:
                affected.append(app)
                rows.append((app, "create", "new app"))
                continue
            if app not in head_apps:
                rows.append((app, "removed", "removed from truenas/apps"))
                continue
            bc, bmeta, bfiles = render_app_dummy(wt, app, base_comp)
            hc, hmeta, hfiles = render_app_dummy(repo_root, app, head_comp)
            changes = []
            if bc != hc:
                paths = rt.changed_paths(bc, hc)
                changes.append("compose: " + ", ".join(paths[:6]) + (" ..." if len(paths) > 6 else ""))
            bm = {fs["dest"]: c for fs, c in bfiles}
            hm = {fs["dest"]: c for fs, c in hfiles}
            fdiff = sorted(k for k in set(bm) | set(hm) if bm.get(k) != hm.get(k))
            if fdiff:
                action = "reload" if (not changes and hmeta.get("reload")) else "redeploy"
                changes.append(f"files ({action}): " + ", ".join(os.path.basename(k) for k in fdiff))
            if changes:
                affected.append(app)
                kind = "update" if bc != hc else ("reload" if hmeta.get("reload") else "redeploy")
                rows.append((app, kind, "; ".join(changes)))

        ew_changed = base_comp.get("east_west_policy") != head_comp.get("east_west_policy")
        lines = ["### nas01 TrueNAS Apps Diff", ""]
        if not rows and not ew_changed:
            lines.append("No rendered app or policy changes detected.")
        else:
            if rows:
                lines += ["| App | Action | Changes |", "|---|---|---|"]
                for app, kind, desc in rows:
                    lines.append(f"| `{app}` | `{kind}` | {desc} |")
            if ew_changed:
                lines += ["", "- **East-West bridge nftables policy** changed."]
        return affected, "\n".join(lines) + "\n"
    finally:
        subprocess.run(["git", "-C", repo_root, "worktree", "remove", "--force", wt],
                       capture_output=True, text=True, timeout=60)
        shutil.rmtree(wt, ignore_errors=True)


def main(argv=None):
    ap = argparse.ArgumentParser(description="CI compose validation, target-image validate, and PR diff for nas01 apps")
    ap.add_argument("--root", default=os.path.abspath(os.path.join(_DIR, "..", "..")))
    ap.add_argument("--compose-only", action="store_true", help="only run docker compose config across apps")
    ap.add_argument("--validate-images", action="store_true", help="run app.yaml validate: containers")
    ap.add_argument("--app", action="append", help="restrict to specific app(s)")
    ap.add_argument("--base-ref", default=None, help="git base ref to compute PR diff and affected apps")
    ap.add_argument("--markdown-out", default=None, help="write PR summary markdown to file")
    a = ap.parse_args(argv)

    comp = rt.compile_checkout(a.root)
    apps_root = os.path.join(a.root, "truenas", "apps")
    all_apps = sorted(d for d in os.listdir(apps_root) if os.path.isfile(os.path.join(apps_root, d, "compose.yaml")))

    affected, md = [], ""
    if a.base_ref:
        affected, md = compute_pr_diff(a.root, a.base_ref)

    if a.app:
        targets = [x for x in all_apps if x in a.app]
    elif a.base_ref and a.validate_images and not a.compose_only:
        targets = [x for x in all_apps if x in affected]
    else:
        targets = all_apps

    errs = []
    val_rows = []
    if a.compose_only or not a.validate_images:
        for app in targets:
            desired, _, _ = render_app_dummy(a.root, app, comp)
            err = check_compose_config(app, desired)
            if err:
                errs.append(f"{app}: docker compose config failed: {err}")

    if a.validate_images:
        for app in targets:
            desired, meta, rfiles = render_app_dummy(a.root, app, comp)
            if not meta.get("validate"):
                continue
            err = run_ci_validate_image(app, desired, meta, rfiles)
            if err:
                errs.append(f"{app}: validate failed: {err}")
                val_rows.append((app, "FAIL", err.splitlines()[-1][:120]))
            else:
                val_rows.append((app, "PASS", meta["validate"]["service"]))

    if val_rows:
        md += "\n#### Target-Image Validation\n\n| App | Result | Detail |\n|---|---|---|\n"
        for app, res, det in val_rows:
            md += f"| `{app}` | **{res}** | `{det}` |\n"

    if a.markdown_out and md:
        with open(a.markdown_out, "w") as f:
            f.write(md)
    elif md:
        print(md)

    for e in errs:
        print(f"::error::{e}" if os.environ.get("GITHUB_ACTIONS") else e, file=sys.stderr)
    print(f"ci_validate: {'FAIL' if errs else 'OK'} ({len(targets)} app(s) checked, {len(errs)} error(s))")
    return 1 if errs else 0


if __name__ == "__main__":
    raise SystemExit(main())
