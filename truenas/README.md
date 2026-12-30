# nas01 (TrueNAS) apps — GitOps

Every app on nas01 is a **TrueNAS custom app** defined here and deployed by one reconciler. No catalog apps,
no `include:` of files on disk, no hand-run deploy scripts. Merging to `main` is deploying.

```
truenas/
├── apps/<app>/
│   ├── compose.yaml   # required: app compose (safe defaults injected from truenas/defaults.yaml), secrets as {{ op://... }}
│   ├── app.yaml       # required: health, ui, optional ingress / gatus / east_west / reload / datasets / dirs / files / ini / suspend / dashboards
│   └── *.tmpl         # optional: config templates rendered to host paths (app.yaml `files:`)
├── defaults.yaml      # universal safe compose defaults (restart, json-file logging, TZ, TCP BBR)
├── networks.yaml      # shared Docker networks (`apps`, `monitoring`, `mgmt`, `iot`)
├── retired.yaml       # custom apps stopped and deleted cleanly on nas01 (datasets preserved)
├── host/              # host-side launcher, trigger wrapper, East-West nftables, & systemd path scripts synced via host.yaml
└── reconciler/
    ├── reconcile.py   # entrypoint + test facade (supervised by /mnt/.../launcher.py with N-1 fallback + crash stderr capture)
    ├── compile.py     # inspect dynamically compiled Envoy, Gatus, East-West policy, aliases, or defaulted compose
    ├── ci_validate.py # CI docker compose config, target-image validate, and PR diff generator
    ├── lint.py        # per-app + cross-app static linter (unique services, static IPs, ports, ingress hosts, compiler)
    ├── reconciler_lib/# single-responsibility modules (compile, gate, preflight, deploy, grafana, host, housekeeping, cli)
    └── export_app.py  # one-off: export a live app as a git-safe compose.yaml
```

## How it works
`reconcile.py` (on nas01, cron job "apps-gitops reconcile") per run:
1. `git fetch` this repo (public, sparse checkout of `truenas/`) into the encrypted dataset.
2. **CI gate:** only a commit whose `truenas/` changes passed the **Lint nas01 apps** check (`.github/workflows/truenas-apps.yaml`:
   `lint.py` + `docker compose config` across all apps + reconciler unit tests) is checked out. PRs also run
   **Validate & Diff nas01 apps** (target-image `validate:` on affected apps + PR diff comment). Failing/pending/missing
   checks hold deploys on the last good commit (it never rewinds) and GitHub API outages fail closed.
3. **Compile & batch prefetch:** `compile.py` dynamically compiles per-app `ingress:`, `gatus:`, and `east_west:` declarations
   into Envoy's config (`envoy.base.yaml.tmpl` + app VHs/OAuth2/clusters), Envoy's `apps`/`monitoring` network aliases,
   Gatus's `endpoints-apps.yaml`, and the host East-West nftables policy (`state/east-west-policy.json`). A single
   `midclt call app.query '[]' '{"extra":{"retrieve_config":true}}'` fetches all live apps + configs in ~0.6 s.
4. For each `apps/<app>/`: skip if `suspend: true` or temporarily paused (`--suspend`); inject safe defaults from
   `truenas/defaults.yaml`; render `{{ op://Vault/Item/[Section/]field }}` through 1Password Connect; compare with live state.
   Edits made outside git are logged as **DRIFT** (+ metric) and re-applied.
5. Only if something differs:
   - **Circuit breaker:** if the exact desired fingerprint already failed and rolled back while the live app is still `RUNNING`,
     retries are skipped (leaving `app_ok == 0` + `app_circuit_open == 1`) until git changes or `--force` is passed.
   - **Preflight** (nothing running is touched unless all pass): `docker compose config`, static-IP / host-port / LAN ARP
     conflicts, pull of new images, and the app's `validate:` target-image check.
   - **Apply / hot reload / rollback:** create declared ZFS `datasets:` (`pool.dataset.create`, create-only), ensure `dirs:`,
     write `files:` / patch `ini:`. For file-only changes on apps declaring `reload:` (`http_post`, `signal`, or `method: none`),
     reload in-place with zero container downtime (falling back to `app.redeploy` if reload fails). Otherwise update/redeploy,
     verify `RUNNING` + `health` probe (`tcp`/`http`, `netns`, `expect`, `min_ready`), and automatically roll back on failure
     using pinned `ix-rollback/<app>/<svc>:prev` images.
6. **Ordering & Connect isolation:** `bootstrap: true` (`onepassword-connect`) converges first and verifies its health probe even
   when `RUNNING`; if Connect is unavailable, `op://`-using apps fast-fail while zero-`op://` apps still converge. Normal apps
   run next, then `critical: true` (`pocket-id`, `envoy`) in `order`.
7. Apps listed in `truenas/retired.yaml` are deleted cleanly (datasets preserved); `truenas/host/` keeps host scripts synced;
   `apps-east-west-nft.py` skips rewrites when the ruleset hash and nft table are unchanged.
8. **Housekeeping:** backup retention, daily Docker GC of unused images older than 7 days (protecting active containers,
   `ix-rollback/*:prev`, and current git images) + anonymous volume prune, state dirs `0700`, log rotation, Prometheus
   metrics (`truenas_apps_gitops_*`), and GitHub commit status (`nas01/apps-gitops`).

## Day-2 CLI (`homeops-cli nas`)
Operate nas01 from your workstation without long SSH invocations:
```bash
homeops-cli nas dashboard                       # interactive Bubbletea TUI (filter, diff, apply, logs, suspend/resume, gc)
homeops-cli nas status                          # live app table, commits, suspended/circuit-open flags (--json)
homeops-cli nas diff [app...]                   # dry-run on nas01 against origin/main (live Bubbletea progress bar on TTY)
homeops-cli nas diff --local [app...]           # stream uncommitted local truenas/ to nas01 for live dry-run & Envoy validate
homeops-cli nas apply [app...] [--force]        # trigger reconcile on nas01 (alias: reconcile)
homeops-cli nas logs [app] [-n 100] [-f] [-p]   # tail reconcile.log or an app's Docker container logs (-p fuzzy picker)
homeops-cli nas suspend [app] --for 2h          # pause an app temporarily (fuzzy app + duration picker when omitted)
homeops-cli nas resume [app]                    # resume app & clear any open circuit breaker (fuzzy picker when omitted)
homeops-cli nas gc [--dry-run]                  # run Docker image/volume GC on demand
homeops-cli nas compile [envoy|gatus|east-west|aliases|compose <app>]
```

Merging to `main` wakes the reconciler automatically once CI (`Lint nas01 apps`) passes: GitHub delivers signed
`check_run` (`completed`/`success`) events via Cloudflare Tunnel → Envoy `:8443` → `apps/webhook` → `/trigger/poke` →
host `systemd.path` → `trigger-run.py` → `launcher.py` → `reconcile.py --from-trigger`. The 10-minute cron invokes
`launcher.py` for drift detection and fallback runs.

## Adding an app (1 directory)
Adding a standard web app only requires `truenas/apps/<app>/compose.yaml` + `truenas/apps/<app>/app.yaml` —
Envoy virtual hosts, OAuth2 filters, OIDC secrets, clusters, network aliases, Gatus endpoints, and East-West bridge
groups are all compiled automatically from `app.yaml`:

```yaml
# Minimal compose.yaml (restart, json-file logging, TZ, and TCP BBR come from truenas/defaults.yaml)
# MyApp — One-line purpose.
# Managed by truenas/reconciler — edit here and merge (see truenas/README.md).
services:
  myapp:
    image: ghcr.io/org/myapp:1.2.3@sha256:...
    user: "1000:1000"
    networks: [apps]
    volumes:
      - /mnt/flashstor/apps/myapp-config:/config
    deploy:
      resources:
        limits: {cpus: "1", memory: 512M}
networks:
  apps: {external: true}
```

```yaml
# app.yaml
datasets: [{name: flashstor/apps/myapp-config, owner: "1000:1000", mode: "0755"}]
ingress:
  host: myapp                # -> https://myapp.<domain> (Envoy VH + cluster + aliases + Gatus check)
  port: 80
  auth: pocket-id            # enables Envoy OAuth2 + signout_pill Lua + Gatus 302 probe
  health_check: /ping
east_west: [media_cluster]   # optional: join an L2 East-West bridge peer group
reload: {http_post: "http://127.0.0.1:80/-/reload"}  # optional: hot-reload on file-only edits
health: {tcp: "127.0.0.1:80", netns: myapp}
ui: {title: MyApp, description: "...", icon: https://cdn.jsdelivr.net/gh/homarr-labs/dashboard-icons/png/myapp.png}
```

## Rules & Config
- **Public repo:** no domain, no secrets. Use `{{ op://Infrastructure/cluster-config/SECRET_DOMAIN }}` and `{{ op://Infrastructure/<item>/<field> }}`.
- **Pin images** as `tag@sha256:digest`. Renovate auto-merges digest/patch; minor/major require review (`.renovaterc.json5`).
- **`onepassword-connect` must not contain `op://` refs** — it resolves them.
- Config on nas01: `/mnt/flashstor/secure-scripts/apps-gitops/config.json` (root `0600`, not in git). Optional keys:
  `connect_fallback_url`, `deploy_timeout` (600), `backup_dir`, `backup_retention_days` (14), `backup_keep_newest` (5),
  `log_max_bytes` (5000000), `log_keep` (5), `docker_gc` (`{enabled: true, interval_hours: 24, image_min_age_days: 7, prune_volumes: true}`),
  `preflight`, `ci_gate`, `github_status`.
- Tests: `python3 -m pytest truenas/reconciler/tests` and `python3 truenas/reconciler/lint.py truenas/apps`.
