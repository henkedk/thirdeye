"""Tests for config loading of the new options."""

import textwrap

import pytest

from thirdeye_bridge.config import load_config

BASE = """
injector:
  url: "http://127.0.0.1:9090"
  token: "t"
camera_defaults:
  password: "p"
"""


def write(tmp_path, extra=""):
    p = tmp_path / "c.yaml"
    p.write_text(textwrap.dedent(BASE) + textwrap.dedent(extra))
    return p


def test_defaults_keep_injector_features_off(tmp_path):
    cfg = load_config(write(tmp_path))
    d = cfg.detection
    assert (d.multi_type_events, d.motion_events, d.doorbell_events) == (False, False, False)
    assert d.max_event_duration_sec == 600
    assert d.debounce_sec == 2.0 and d.default_score == 85
    disc = cfg.discovery
    assert disc.poll_interval_sec == 60 and disc.backoff_max_sec == 1800
    assert disc.credentials_backoff_sec == 900 and disc.health_fail_threshold == 3


def test_overrides_and_partial_sections(tmp_path):
    cfg = load_config(write(tmp_path, """
    discovery:
      poll_interval_sec: 30
      backoff_max_sec: 600
    detection:
      debounce_sec: 3
      multi_type_events: true
      motion_events: true
      unknown_key: 1
    """))
    assert cfg.discovery.poll_interval_sec == 30
    assert cfg.discovery.backoff_max_sec == 600
    assert cfg.discovery.health_check_interval_sec == 60  # default kept
    assert cfg.detection.debounce_sec == 3
    assert cfg.detection.multi_type_events and cfg.detection.motion_events
    assert not cfg.detection.doorbell_events
    assert cfg.detection.snapshot_on_detect is True


def test_token_required(tmp_path):
    p = tmp_path / "c.yaml"
    p.write_text("camera_defaults:\n  password: p\n")
    with pytest.raises(ValueError):
        load_config(p)
