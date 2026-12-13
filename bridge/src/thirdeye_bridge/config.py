"""YAML config loading with environment variable expansion."""

import os
import re
from dataclasses import dataclass, field, fields
from pathlib import Path

import yaml


_ENV_VAR_RE = re.compile(r"\$\{([A-Za-z_][A-Za-z0-9_]*)\}")


def _expand_env(value: str) -> str:
    """Replace ${VAR_NAME} placeholders with environment variable values."""

    def _replace(match: re.Match) -> str:
        name = match.group(1)
        val = os.environ.get(name)
        if val is None:
            raise ValueError(f"environment variable {name} is not set")
        return val

    return _ENV_VAR_RE.sub(_replace, value)


def _expand_recursive(obj):
    """Recursively expand env vars in strings throughout a data structure."""
    if isinstance(obj, str):
        return _expand_env(obj)
    if isinstance(obj, dict):
        return {k: _expand_recursive(v) for k, v in obj.items()}
    if isinstance(obj, list):
        return [_expand_recursive(v) for v in obj]
    return obj


@dataclass
class InjectorConfig:
    url: str = "http://192.168.1.1:9090"
    token: str = ""


@dataclass
class CameraCredentials:
    username: str = "admin"
    password: str = ""


@dataclass
class DiscoveryConfig:
    poll_interval_sec: int = 60
    # Per-camera connect back-off: starts at poll_interval_sec, doubles, capped.
    backoff_max_sec: int = 1800
    # Bad credentials / locked login: start higher so the camera lock can expire.
    credentials_backoff_sec: int = 900
    credentials_backoff_max_sec: int = 7200
    # Baichuan connection health check
    health_check_interval_sec: int = 60
    health_fail_threshold: int = 3


@dataclass
class DetectionConfig:
    debounce_sec: float = 2.0
    snapshot_on_detect: bool = True
    # Reolink stream used for snapshots: "main" (full resolution, reolink_aio default) or "sub".
    snapshot_stream: str = "main"
    default_score: int = 85
    # Force-end an event that has been open longer than this (0 = never).
    max_event_duration_sec: float = 600.0
    # --- Features that need the updated injector (keep OFF until it is deployed) ---
    # One Protect event with several smartDetectTypes per camera (POST /event/attach).
    multi_type_events: bool = False
    # Reolink motion -> Protect "motion" events.
    motion_events: bool = False
    motion_debounce_sec: float = 5.0
    motion_snapshot: bool = False
    # Doorbell press (visitor) -> Protect "ring" events.
    doorbell_events: bool = False


@dataclass
class LoggingConfig:
    level: str = "INFO"
    file: str | None = None


@dataclass
class BridgeConfig:
    injector: InjectorConfig = field(default_factory=InjectorConfig)
    camera_defaults: CameraCredentials = field(default_factory=CameraCredentials)
    camera_overrides: dict[str, CameraCredentials] = field(default_factory=dict)
    discovery: DiscoveryConfig = field(default_factory=DiscoveryConfig)
    detection: DetectionConfig = field(default_factory=DetectionConfig)
    logging: LoggingConfig = field(default_factory=LoggingConfig)


def _merge_dataclass(obj, values: dict | None):
    """Copy known keys from a YAML mapping onto a dataclass instance (unknown keys are ignored)."""
    for f in fields(obj):
        if values and f.name in values and values[f.name] is not None:
            setattr(obj, f.name, values[f.name])
    return obj


def load_config(path: str | Path) -> BridgeConfig:
    """Load and validate config from a YAML file."""
    with open(path) as f:
        raw = yaml.safe_load(f) or {}

    raw = _expand_recursive(raw)

    cfg = BridgeConfig()

    if "injector" in raw:
        inj = raw["injector"]
        cfg.injector = InjectorConfig(
            url=inj.get("url", cfg.injector.url),
            token=inj.get("token", cfg.injector.token),
        )

    if "camera_defaults" in raw:
        cd = raw["camera_defaults"]
        cfg.camera_defaults = CameraCredentials(
            username=cd.get("username", cfg.camera_defaults.username),
            password=cd.get("password", cfg.camera_defaults.password),
        )

    if "camera_overrides" in raw:
        for ip, creds in raw["camera_overrides"].items():
            cfg.camera_overrides[ip] = CameraCredentials(
                username=creds.get("username", cfg.camera_defaults.username),
                password=creds.get("password", cfg.camera_defaults.password),
            )

    if "discovery" in raw:
        d = raw["discovery"]
        cfg.discovery = _merge_dataclass(DiscoveryConfig(), d)

    if "detection" in raw:
        det = raw["detection"]
        cfg.detection = _merge_dataclass(DetectionConfig(), det)

    if "logging" in raw:
        log = raw["logging"]
        cfg.logging = LoggingConfig(
            level=log.get("level", cfg.logging.level),
            file=log.get("file", cfg.logging.file),
        )

    if not cfg.injector.token:
        raise ValueError("injector.token is required")
    if not cfg.camera_defaults.password:
        raise ValueError("camera_defaults.password is required")

    return cfg
