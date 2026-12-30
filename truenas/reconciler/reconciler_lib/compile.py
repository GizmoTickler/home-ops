"""Deterministic compiler for cross-app Envoy ingress, Gatus endpoints, East-West policy, and compose defaults."""

import copy, os
import yaml

from . import runtime as rt

DOMAIN_REF = "{{ op://Infrastructure/cluster-config/SECRET_DOMAIN }}"
DEFAULT_ENVOY_IP = "172.31.200.254"
DEFAULT_WEBHOOK_IP = "172.31.200.253"

_OAUTH2_FILTER_TYPE = "type.googleapis.com/envoy.extensions.filters.http.oauth2.v3.OAuth2"
_LUA_PER_ROUTE_TYPE = "type.googleapis.com/envoy.extensions.filters.http.lua.v3.LuaPerRoute"
_FILTER_CFG_TYPE = "type.googleapis.com/envoy.config.route.v3.FilterConfig"
_DNS_CLUSTER_TYPE = "type.googleapis.com/envoy.extensions.clusters.dns.v3.DnsCluster"


def _slug_underscore(s):
    return str(s).replace("-", "_")


def iter_ingress(app_name, meta):
    """Yield normalized ingress entries for an app (accepts dict or list under `ingress:`)."""
    raw = (meta or {}).get("ingress")
    if not raw:
        return
    items = raw if isinstance(raw, list) else [raw]
    single = len(items) == 1
    for item in items:
        if not isinstance(item, dict):
            continue
        host = str(item["host"])
        extra_hosts = [str(x) for x in (item.get("extra_hosts") or [])]
        name = str(item.get("name") or (_slug_underscore(app_name) if single else _slug_underscore(host)))
        service = str(item.get("service") or app_name)
        cluster = str(item.get("cluster") or name)
        auth_raw = item.get("auth")
        auth = None
        if auth_raw == "pocket-id":
            auth = {"provider": "pocket-id"}
        elif isinstance(auth_raw, dict) and auth_raw.get("provider", "pocket-id") != "none":
            auth = dict(auth_raw)
            auth.setdefault("provider", "pocket-id")
        if auth is not None:
            fkey = str(auth.get("filter_name") or (app_name if single else host))
            sec_name = str(auth.get("secret_name") or f"oidc_{_slug_underscore(fkey)}")
            sec_ref = str(auth.get("secret_ref") or f"op://Infrastructure/{app_name}/OIDC_CLIENT_SECRET")
            if not sec_ref.startswith("{{"):
                sec_ref = "{{ " + sec_ref + " }}"
            auth = {
                "provider": auth["provider"],
                "filter_key": fkey,
                "filter_name": f"envoy.filters.http.oauth2/{fkey}",
                "client_id": str(auth.get("client_id") or fkey),
                "secret_name": sec_name,
                "secret_ref": sec_ref,
                "cookie_suffix": str(auth.get("cookie_suffix") or fkey),
            }
        signout_pill = bool(item["signout_pill"]) if "signout_pill" in item else (auth is not None)
        yield {
            "app": app_name,
            "name": name,
            "host": host,
            "extra_hosts": extra_hosts,
            "domains": [f"{h}.{DOMAIN_REF}" for h in [host, *extra_hosts]],
            "service": service,
            "port": item.get("port"),
            "cluster": cluster,
            "auth": auth,
            "signout_pill": signout_pill,
            "timeout": str(item.get("timeout", "0s")),
            "health_check": item.get("health_check"),
            "response_headers": item.get("response_headers") or {},
            "request_headers": item.get("request_headers") or {},
            "extra_routes": item.get("extra_routes") or [],
            "default_route": item.get("default_route"),
            "gatus": item.get("gatus"),
        }


def _build_oauth2_filter(ing):
    a = ing["auth"]
    sfx = a["cookie_suffix"]
    return {
        "name": a["filter_name"],
        "disabled": True,
        "typed_config": {
            "@type": _OAUTH2_FILTER_TYPE,
            "config": {
                "token_endpoint": {
                    "cluster": "pocket_id",
                    "uri": f"https://id.{DOMAIN_REF}/api/oidc/token",
                    "timeout": "15s",
                },
                "authorization_endpoint": f"https://id.{DOMAIN_REF}/authorize",
                "end_session_endpoint": f"https://id.{DOMAIN_REF}/api/oidc/end-session",
                "credentials": {
                    "client_id": a["client_id"],
                    "token_secret": {"name": a["secret_name"]},
                    "hmac_secret": {"name": "oauth2_hmac"},
                    "cookie_names": {
                        "bearer_token": f"AccessToken-{sfx}",
                        "oauth_hmac": f"OauthHMAC-{sfx}",
                        "oauth_expires": f"OauthExpires-{sfx}",
                        "id_token": f"IdToken-{sfx}",
                        "refresh_token": f"RefreshToken-{sfx}",
                        "oauth_nonce": f"OauthNonce-{sfx}",
                        "code_verifier": f"OauthCodeVerifier-{sfx}",
                    },
                },
                "redirect_uri": f"https://{ing['host']}.{DOMAIN_REF}/oauth2/callback",
                "redirect_path_matcher": {"path": {"exact": "/oauth2/callback"}},
                "signout_path": {"path": {"exact": "/oauth2/logout"}},
                "auth_scopes": ["openid", "email", "profile", "groups"],
                "preserve_authorization_header": True,
            },
        },
    }


def _build_virtual_host(ing):
    vh = {"name": ing["name"], "domains": list(ing["domains"])}
    if ing["response_headers"]:
        vh["response_headers_to_add"] = [
            {"header": {"key": str(k), "value": str(v)}, "append_action": "OVERWRITE_IF_EXISTS_OR_ADD"}
            for k, v in ing["response_headers"].items()
        ]
    routes = [copy.deepcopy(r) for r in ing["extra_routes"]]
    if ing["default_route"] is not None:
        dr = copy.deepcopy(ing["default_route"])
        dr.setdefault("match", {"prefix": "/"})
        routes.append(dr)
    else:
        dr = {
            "match": {"prefix": "/"},
            "route": {"cluster": ing["cluster"], "timeout": ing["timeout"]},
        }
        if ing["request_headers"]:
            dr["request_headers_to_add"] = [
                {"header": {"key": str(k), "value": str(v)}, "append_action": "OVERWRITE_IF_EXISTS_OR_ADD"}
                for k, v in ing["request_headers"].items()
            ]
        pfc = {}
        if ing["auth"] is not None:
            pfc[ing["auth"]["filter_name"]] = {"@type": _FILTER_CFG_TYPE, "config": {}}
        if ing["signout_pill"]:
            pfc["envoy.filters.http.lua"] = {"@type": _LUA_PER_ROUTE_TYPE, "name": "signout_pill"}
        if pfc:
            dr["typed_per_filter_config"] = pfc
        routes.append(dr)
    vh["routes"] = routes
    return vh


def _build_cluster(ing):
    c = {
        "name": ing["cluster"],
        "cluster_type": {
            "name": "envoy.clusters.dns",
            "typed_config": {
                "@type": _DNS_CLUSTER_TYPE,
                "dns_lookup_family": "V4_ONLY",
                "dns_refresh_rate": "5s",
            },
        },
        "connect_timeout": "5s",
    }
    hc = ing["health_check"]
    if hc:
        if isinstance(hc, str):
            http_hc = {"path": hc}
        else:
            http_hc = copy.deepcopy(hc)
        c["health_checks"] = [{
            "timeout": "5s",
            "interval": "30s",
            "no_traffic_interval": "30s",
            "unhealthy_threshold": 3,
            "healthy_threshold": 1,
            "http_health_check": http_hc,
        }]
    c["load_assignment"] = {
        "cluster_name": ing["cluster"],
        "endpoints": [{
            "lb_endpoints": [{
                "endpoint": {
                    "address": {
                        "socket_address": {
                            "address": ing["service"],
                            "port_value": int(ing["port"]),
                        },
                    },
                },
            }],
        }],
    }
    return c


def compile_envoy(base_doc, app_metas):
    """Merge per-app `ingress:` declarations into Envoy base config. Returns (envoy_doc, sorted_internal_domains)."""
    doc = copy.deepcopy(base_doc)
    sr = doc.setdefault("static_resources", {})
    secrets = sr.setdefault("secrets", [])
    seen_secrets = {s["name"] for s in secrets if isinstance(s, dict) and "name" in s}

    ingresses = []
    for app_name in sorted(app_metas):
        for ing in iter_ingress(app_name, app_metas[app_name]):
            ingresses.append(ing)

    # 1. Deduplicated OIDC secrets sorted by name
    extra_secrets = {}
    for ing in ingresses:
        a = ing["auth"]
        if a and a["secret_name"] not in seen_secrets and a["secret_name"] not in extra_secrets:
            extra_secrets[a["secret_name"]] = {
                "name": a["secret_name"],
                "generic_secret": {"secret": {"inline_string": a["secret_ref"]}},
            }
    for sname in sorted(extra_secrets):
        secrets.append(extra_secrets[sname])

    # 2. Inject virtual hosts & OAuth2 HTTP filters into https_internal listener
    https_int = next(
        (l for l in (sr.get("listeners") or []) if isinstance(l, dict) and l.get("name") == "https_internal"),
        None,
    )
    all_domains = []
    if https_int is not None:
        hcm = https_int["filter_chains"][0]["filters"][0]["typed_config"]
        vhs = hcm["route_config"].setdefault("virtual_hosts", [])
        existing_vh_names = {vh["name"] for vh in vhs}
        for ing in sorted(ingresses, key=lambda x: (x["host"], x["name"])):
            if ing["name"] not in existing_vh_names:
                vhs.append(_build_virtual_host(ing))
                existing_vh_names.add(ing["name"])
        for vh in vhs:
            all_domains.extend(vh.get("domains") or [])

        hfs = hcm.setdefault("http_filters", [])
        existing_hf = {f["name"] for f in hfs}
        oauth_filters = []
        for ing in ingresses:
            a = ing["auth"]
            if a and a["filter_name"] not in existing_hf:
                oauth_filters.append(_build_oauth2_filter(ing))
                existing_hf.add(a["filter_name"])
        oauth_filters.sort(key=lambda f: f["name"])
        # Place OAuth2 filters immediately after RBAC (and before Lua / Router)
        insert_at = 0
        for idx, f in enumerate(hfs):
            if f.get("name") == "envoy.filters.http.rbac":
                insert_at = idx + 1
                break
            if f.get("name") in ("envoy.filters.http.lua", "envoy.filters.http.router"):
                insert_at = idx
                break
        hfs[insert_at:insert_at] = oauth_filters

    # 3. Inject backend clusters
    clusters = sr.setdefault("clusters", [])
    existing_clusters = {c["name"] for c in clusters}
    app_clusters = []
    for ing in ingresses:
        if ing["port"] is None or ing["cluster"] in existing_clusters:
            continue
        app_clusters.append(_build_cluster(ing))
        existing_clusters.add(ing["cluster"])
    app_clusters.sort(key=lambda c: c["name"])
    clusters.extend(app_clusters)

    return doc, sorted(set(all_domains))


def _normalize_gatus_entry(entry, default_name):
    ep = {
        "name": str(entry.get("name") or default_name),
        "group": str(entry.get("group") or "Apps"),
        "url": str(entry["url"]),
    }
    if entry.get("client"):
        ep["client"] = copy.deepcopy(entry["client"])
    ep["interval"] = str(entry.get("interval") or "1m")
    if entry.get("conditions"):
        ep["conditions"] = [str(c) for c in entry["conditions"]]
    else:
        ep["conditions"] = [f"[STATUS] == {int(entry.get('status', 200))}"]
    return ep


def compile_gatus(app_metas):
    """Build Gatus `endpoints-apps.yaml` dict from per-app `ingress:` and `gatus:` declarations."""
    endpoints = []
    for app_name in sorted(app_metas):
        meta = app_metas[app_name] or {}
        ui_title = str((meta.get("ui") or {}).get("title") or app_name)

        # App-level explicit `gatus:` entries (dict or list)
        explicit = meta.get("gatus")
        if explicit is not False and explicit is not None:
            ex_list = explicit if isinstance(explicit, list) else [explicit]
            for item in ex_list:
                if isinstance(item, dict) and item.get("url"):
                    endpoints.append(_normalize_gatus_entry(item, ui_title))

        # Auto-derived endpoints from `ingress:` unless opted out via `gatus: false`
        for ing in iter_ingress(app_name, meta):
            g = ing.get("gatus")
            if g is False:
                continue
            g = dict(g) if isinstance(g, dict) else {}
            if "url" not in g:
                is_oauth = ing["auth"] is not None
                path = g.get("path", "/" if is_oauth else "")
                g["url"] = f"https://{ing['host']}.{DOMAIN_REF}{path}"
                if is_oauth and "status" not in g and "conditions" not in g:
                    g.setdefault("client", {"ignore-redirect": True})
                    g["conditions"] = ["[STATUS] == 302"]
            endpoints.append(_normalize_gatus_entry(g, ui_title))

    group_rank = {"Apps": 0, "Monitoring": 1}
    endpoints.sort(key=lambda e: (group_rank.get(e["group"], 2), e["group"], e["name"].lower()))
    return {"endpoints": endpoints}


def compile_east_west(app_metas):
    """Build East-West bridge policy dict from per-app `east_west:` declarations."""
    cloudflared = []
    groups = {}
    for app_name in sorted(app_metas):
        ew = (app_metas[app_name] or {}).get("east_west") or []
        if isinstance(ew, str):
            ew = [ew]
        for grp in ew:
            grp = str(grp)
            if grp == "cloudflared":
                cloudflared.append(app_name)
            else:
                groups.setdefault(grp, []).append(app_name)
    return {
        "envoy_ip": DEFAULT_ENVOY_IP,
        "webhook_ip": DEFAULT_WEBHOOK_IP,
        "cloudflared": sorted(set(cloudflared)),
        "groups": {k: sorted(set(v)) for k, v in sorted(groups.items())},
    }


def _make_envoy_alias_transform(net_names, aliases):
    def transform(compose_doc):
        out = copy.deepcopy(compose_doc)
        svcs = out.get("services") or {}
        envoy_svc = svcs.get("envoy")
        if not isinstance(envoy_svc, dict):
            return out
        nets = envoy_svc.setdefault("networks", {})
        if not isinstance(nets, dict):
            return out
        for net_name in net_names:
            ncfg = nets.get(net_name)
            if isinstance(ncfg, dict):
                existing = list(ncfg.get("aliases") or [])
                ncfg["aliases"] = sorted(set(existing) | set(aliases))
        return out
    return transform


def compile_checkout(checkout):
    """Compile all cross-app derived artifacts from `checkout/truenas/`."""
    apps_root = os.path.join(checkout, "truenas", "apps")
    app_metas = {}
    if os.path.isdir(apps_root):
        for name in sorted(os.listdir(apps_root)):
            app_dir = os.path.join(apps_root, name)
            if not os.path.isfile(os.path.join(app_dir, "compose.yaml")):
                continue
            ay = os.path.join(app_dir, "app.yaml")
            if os.path.isfile(ay):
                with open(ay) as f:
                    app_metas[name] = yaml.safe_load(f) or {}
            else:
                app_metas[name] = {}

    defaults_doc = rt.load_defaults(checkout)
    files_out = {}
    compose_transforms = {}
    envoy_aliases = []

    envoy_base_p = os.path.join(apps_root, "envoy", "envoy.base.yaml.tmpl")
    if os.path.isfile(envoy_base_p):
        with open(envoy_base_p) as f:
            base_doc = yaml.safe_load(f) or {}
        envoy_doc, envoy_aliases = compile_envoy(base_doc, app_metas)
        files_out["envoy_config"] = (
            "# Compiled dynamically by truenas/reconciler from envoy.base.yaml.tmpl + apps/*/app.yaml\n"
            + yaml.safe_dump(envoy_doc, sort_keys=False, default_flow_style=False, width=200)
        )
        envoy_meta = app_metas.get("envoy") or {}
        alias_nets = envoy_meta.get("compile_aliases")
        if alias_nets:
            compose_transforms["envoy"] = _make_envoy_alias_transform(list(alias_nets), envoy_aliases)

    gatus_doc = compile_gatus(app_metas)
    if gatus_doc["endpoints"]:
        files_out["gatus_endpoints"] = (
            "# Compiled dynamically by truenas/reconciler from apps/*/app.yaml\n"
            + yaml.safe_dump(gatus_doc, sort_keys=False, default_flow_style=False, width=200)
        )

    ew_policy = compile_east_west(app_metas)
    has_ew = bool(ew_policy["cloudflared"] or ew_policy["groups"])

    return {
        "defaults": defaults_doc,
        "files": files_out,
        "compose_transforms": compose_transforms,
        "envoy_aliases": envoy_aliases,
        "east_west_policy": ew_policy if has_ew else None,
    }
