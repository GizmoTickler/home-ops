"""Tests for truenas/apps/node-exporter/ntp-probe.py HyperCore textfile syncing."""

import importlib.util
import json
import os
import stat

SCRIPT_PATH = os.path.abspath(
    os.path.join(os.path.dirname(__file__), "..", "..", "apps", "node-exporter", "ntp-probe.py")
)


def _load_mod():
    spec = importlib.util.spec_from_file_location("ntp_probe", SCRIPT_PATH)
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


def test_sync_handles_missing_and_empty_source_preserving_existing(tmp_path):
    mod = _load_mod()
    dst = tmp_path / "textfile"
    dst.mkdir()
    (dst / "zfs.prom").write_text("node_zfs_pool_ok 1\n")
    (dst / "ntp_probe.prom").write_text("zonecore_ntp_probe_success 1\n")

    missing_src = tmp_path / "does-not-exist"
    synced, removed = mod.sync_hypercore_textfile(str(missing_src), str(dst))
    assert synced == []
    assert removed == []
    assert (dst / "zfs.prom").read_text() == "node_zfs_pool_ok 1\n"
    assert (dst / "ntp_probe.prom").read_text() == "zonecore_ntp_probe_success 1\n"

    empty_src = tmp_path / "hypercore-textfile"
    empty_src.mkdir()
    synced, removed = mod.sync_hypercore_textfile(str(empty_src), str(dst))
    assert synced == []
    assert removed == []
    assert (dst / "zfs.prom").exists()
    assert (dst / "ntp_probe.prom").exists()


def test_sync_writes_0644_atomically_updates_and_prunes_stale_only(tmp_path):
    mod = _load_mod()
    src = tmp_path / "hypercore-textfile"
    dst = tmp_path / "textfile"
    src.mkdir()
    dst.mkdir()

    (dst / "zfs.prom").write_text("zfs 1\n")
    (dst / "ntp_probe.prom").write_text("ntp 1\n")
    (dst / "custom_untracked.prom").write_text("untracked 1\n")

    (src / "uxg_bbr.prom").write_text("uxg_bbr_ok 1\n")
    (src / "uxg_wan_health.prom").write_text("uxg_wan_ok 1\n")
    (src / "notes.txt").write_text("ignored\n")
    (src / ".hidden.prom").write_text("ignored\n")
    # Protected filenames inside src must never overwrite dst zfs.prom / ntp_probe.prom
    (src / "zfs.prom").write_text("evil 0\n")
    (src / "ntp_probe.prom").write_text("evil 0\n")
    # Symlinks in src must be skipped
    (src / "symlink.prom").symlink_to(dst / "zfs.prom")

    synced, removed = mod.sync_hypercore_textfile(str(src), str(dst))
    assert synced == ["uxg_bbr.prom", "uxg_wan_health.prom"]
    assert removed == []
    assert (dst / "uxg_bbr.prom").read_text() == "uxg_bbr_ok 1\n"
    assert (dst / "uxg_wan_health.prom").read_text() == "uxg_wan_ok 1\n"
    assert stat.S_IMODE((dst / "uxg_bbr.prom").stat().st_mode) == 0o644
    assert stat.S_IMODE((dst / "uxg_wan_health.prom").stat().st_mode) == 0o644
    assert not (dst / "notes.txt").exists()
    assert not (dst / ".hidden.prom").exists()
    assert not (dst / "symlink.prom").exists()
    assert (dst / "zfs.prom").read_text() == "zfs 1\n"
    assert (dst / "ntp_probe.prom").read_text() == "ntp 1\n"
    assert (dst / "custom_untracked.prom").read_text() == "untracked 1\n"

    manifest = json.loads((dst / mod.HYPERCORE_SYNC_MANIFEST).read_text())
    assert manifest == ["uxg_bbr.prom", "uxg_wan_health.prom"]
    assert not mod.HYPERCORE_SYNC_MANIFEST.endswith(".prom")

    # Update one file and remove the other upstream
    (src / "uxg_bbr.prom").write_text("uxg_bbr_ok 2\n")
    (src / "uxg_wan_health.prom").unlink()

    synced, removed = mod.sync_hypercore_textfile(str(src), str(dst))
    assert synced == ["uxg_bbr.prom"]
    assert removed == ["uxg_wan_health.prom"]
    assert (dst / "uxg_bbr.prom").read_text() == "uxg_bbr_ok 2\n"
    assert not (dst / "uxg_wan_health.prom").exists()
    assert (dst / "zfs.prom").exists()
    assert (dst / "ntp_probe.prom").exists()
    assert (dst / "custom_untracked.prom").exists()
    assert json.loads((dst / mod.HYPERCORE_SYNC_MANIFEST).read_text()) == ["uxg_bbr.prom"]
