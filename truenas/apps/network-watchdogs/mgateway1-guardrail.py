#!/usr/bin/env python3
"""Confined Watchdog #26: mgateway1 hard-hang smartplug guardrail (vmalert:8880 -> Home Assistant)."""

from __future__ import annotations

import argparse
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
import ssl
import sys
import tempfile
import threading
import time
import urllib.request
from typing import Any


def atomic_write_text(path: str, content: str) -> None:
    parent = os.path.dirname(path) or "."
    os.makedirs(parent, exist_ok=True)
    fd, tmp_path = tempfile.mkstemp(dir=parent, prefix=".mgateway1.tmp.", suffix=".prom")
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as handle:
            handle.write(content)
            handle.flush()
            os.fchmod(handle.fileno(), 0o644)
        os.replace(tmp_path, path)
    except Exception:
        try:
            os.unlink(tmp_path)
        except OSError:
            pass
        raise


def http_json(url: str, *, headers: dict[str, str] | None = None, method: str = "GET", body: bytes | None = None, ssl_ctx: ssl.SSLContext | None = None, timeout: float = 8.0) -> Any:
    req = urllib.request.Request(url, data=body, headers=headers or {}, method=method)
    with urllib.request.urlopen(req, context=ssl_ctx, timeout=timeout) as resp:
        raw = resp.read().decode("utf-8")
        return json.loads(raw) if raw.strip() else {}


class GuardrailState:
    def __init__(self) -> None:
        self.lock = threading.Lock()
        self.last_check_ts: int = 0
        self.firing: int = 0
        self.cycles_total: int = 0
        self.last_error: str = ""

    def render_prom(self) -> str:
        with self.lock:
            lines = [
                "# HELP mgateway1_guardrail_up 1 when the last guardrail poll completed cleanly.",
                "# TYPE mgateway1_guardrail_up gauge",
                f"mgateway1_guardrail_up {0 if self.last_error else 1}",
                "# HELP mgateway1_guardrail_firing 1 when vmalert reports ModemHardHung firing.",
                "# TYPE mgateway1_guardrail_firing gauge",
                f"mgateway1_guardrail_firing {self.firing}",
                "# HELP mgateway1_guardrail_cycles_total Total smartplug power-cycle invocations.",
                "# TYPE mgateway1_guardrail_cycles_total counter",
                f"mgateway1_guardrail_cycles_total {self.cycles_total}",
                "# HELP mgateway1_guardrail_last_check_timestamp_seconds Unix epoch of last check.",
                "# TYPE mgateway1_guardrail_last_check_timestamp_seconds gauge",
                f"mgateway1_guardrail_last_check_timestamp_seconds {self.last_check_ts}",
            ]
        return "\n".join(lines) + "\n"


def run_once(state: GuardrailState, *, vmalert_url: str, ha_url: str, ha_token: str, state_dir: str, cooldown_secs: int, verify_tls: bool, textfile_path: str) -> None:
    log_path = os.path.join(state_dir, "mgateway1-hardhang.log")
    cooldown_file = os.path.join(state_dir, "last_cycle_epoch")
    ssl_ctx = ssl.create_default_context() if verify_tls else ssl._create_unverified_context()

    def log_line(msg: str) -> None:
        ts = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())
        with open(log_path, "a", encoding="utf-8") as fh:
            fh.write(f"{ts} {msg}\n")

    try:
        alerts_doc = http_json(vmalert_url, timeout=5.0)
        alerts = (alerts_doc.get("data") or {}).get("alerts") or []
        firing = any(a.get("name") == "ModemHardHung" and a.get("state") == "firing" for a in alerts)
        with state.lock:
            state.firing = 1 if firing else 0
            state.last_check_ts = int(time.time())
            state.last_error = ""

        if firing and ha_token:
            hdrs = {"Authorization": f"Bearer {ha_token}", "Content-Type": "application/json"}
            plug = http_json(f"{ha_url}/api/states/switch.mgateway1_smartplug", headers=hdrs, ssl_ctx=ssl_ctx).get("state", "")
            maint = http_json(f"{ha_url}/api/states/input_boolean.mgateway1_maintenance", headers=hdrs, ssl_ctx=ssl_ctx).get("state", "")
            auto = http_json(f"{ha_url}/api/states/input_boolean.mgateway1_auto_power_cycle", headers=hdrs, ssl_ctx=ssl_ctx).get("state", "")
            if plug != "on":
                log_line(f"SKIP: ModemHardHung firing but switch.mgateway1_smartplug={plug}")
            elif maint == "on":
                log_line("SKIP: ModemHardHung firing but input_boolean.mgateway1_maintenance=on")
            elif auto == "off":
                log_line("SKIP: ModemHardHung firing but input_boolean.mgateway1_auto_power_cycle=off")
            else:
                now = int(time.time())
                last = 0
                if os.path.isfile(cooldown_file):
                    try:
                        last = int(open(cooldown_file, encoding="utf-8").read().strip() or "0")
                    except ValueError:
                        last = 0
                if (now - last) < cooldown_secs:
                    log_line(f"SKIP: ModemHardHung firing within {cooldown_secs}s cooldown (elapsed={now - last}s)")
                else:
                    atomic_write_text(cooldown_file, f"{now}\n")
                    log_line("TRIGGER: ModemHardHung firing >=10m; invoking HA script.mgateway1_power_cycle")
                    http_json(
                        f"{ha_url}/api/services/script/mgateway1_power_cycle",
                        headers=hdrs,
                        method="POST",
                        body=b"{}",
                        ssl_ctx=ssl_ctx,
                        timeout=10.0,
                    )
                    with state.lock:
                        state.cycles_total += 1
        if textfile_path:
            atomic_write_text(textfile_path, state.render_prom())
    except Exception as exc:  # noqa: BLE001
        with state.lock:
            state.last_check_ts = int(time.time())
            state.last_error = str(exc)
        log_line(f"ERROR: {exc}")


def make_handler(state: GuardrailState) -> type[BaseHTTPRequestHandler]:
    class Handler(BaseHTTPRequestHandler):
        def do_GET(self) -> None:  # noqa: N802
            path = self.path.split("?", 1)[0]
            if path == "/healthz":
                body = b"ok\n"
                self.send_response(200)
                self.send_header("Content-Type", "text/plain; charset=utf-8")
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)
                return
            if path == "/metrics":
                body = state.render_prom().encode("utf-8")
                self.send_response(200)
                self.send_header("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)
                return
            self.send_response(404)
            self.end_headers()

        def log_message(self, format: str, *args: Any) -> None:  # noqa: A002
            return

    return Handler


class ReusableThreadingHTTPServer(ThreadingHTTPServer):
    allow_reuse_address = True
    daemon_threads = True


def main() -> int:
    ap = argparse.ArgumentParser(description="Confined mgateway1 hard-hang guardrail")
    ap.add_argument("--check", action="store_true", help="Validate syntax and exit")
    args = ap.parse_args()
    if args.check:
        print("mgateway1-guardrail: syntax and imports OK")
        return 0

    vmalert_url = os.environ.get("VMALERT_URL", "http://vmalert:8880/api/v1/alerts")
    ha_url = os.environ.get("HA_URL", "http://home-assistant:8123").rstrip("/")
    ha_token = os.environ.get("HA_TOKEN", "").strip()
    verify_tls = os.environ.get("HA_VERIFY_TLS", "false").lower() in ("1", "true", "yes")
    state_dir = os.environ.get("STATE_DIR", "/state")
    textfile_path = os.environ.get("TEXTFILE_PATH", "/textfile/mgateway1_guardrail.prom")
    cooldown_secs = int(os.environ.get("COOLDOWN_SECS", "21600"))
    interval_secs = max(30, int(os.environ.get("INTERVAL_SECS", "300")))
    listen_port = int(os.environ.get("LISTEN_PORT", "9145"))

    os.makedirs(state_dir, exist_ok=True)
    state = GuardrailState()

    def loop() -> None:
        while True:
            run_once(
                state,
                vmalert_url=vmalert_url,
                ha_url=ha_url,
                ha_token=ha_token,
                state_dir=state_dir,
                cooldown_secs=cooldown_secs,
                verify_tls=verify_tls,
                textfile_path=textfile_path,
            )
            time.sleep(interval_secs)

    threading.Thread(target=loop, daemon=True).start()
    server = ReusableThreadingHTTPServer(("0.0.0.0", listen_port), make_handler(state))
    print(f"mgateway1-guardrail listening on :{listen_port} vmalert={vmalert_url}", flush=True)
    server.serve_forever()
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
