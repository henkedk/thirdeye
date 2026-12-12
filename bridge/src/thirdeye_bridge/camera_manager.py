"""Manages Baichuan TCP connections to Reolink cameras."""

from __future__ import annotations

import asyncio
import logging
import time
from dataclasses import dataclass
from typing import Callable

from reolink_aio.api import Host
from reolink_aio.exceptions import CredentialsInvalidError

from .classifier import WATCHED_TYPES, DetectionTracker
from .config import BridgeConfig
from .injector_client import InjectorClient
from .snapshot import capture_snapshot_b64

logger = logging.getLogger(__name__)

MOTION_KIND = "motion"


class ManagedCamera:
    """A connected Reolink camera."""

    def __init__(self, camera_id: str, host_ip: str, mac: str, reolink_host: Host):
        self.camera_id = camera_id
        self.host_ip = host_ip
        self.mac = mac
        self.host = reolink_host
        self.connected = False
        self.unhealthy_checks = 0
        self.visitor = False


@dataclass
class ConnectBackoff:
    failures: int = 0
    delay: float = 0.0
    next_attempt: float = 0.0  # monotonic


def _short_error(exc: BaseException, limit: int = 200) -> str:
    msg = " ".join(str(exc).split())
    if len(msg) > limit:
        msg = msg[: limit - 3] + "..."
    return f"{type(exc).__name__}: {msg}" if msg else type(exc).__name__


class CameraManager:
    """Discovers cameras via injector, connects via Baichuan, dispatches events."""

    def __init__(
        self,
        config: BridgeConfig,
        client: InjectorClient,
        tracker: DetectionTracker | None = None,
        *,
        host_factory: Callable[..., Host] = Host,
    ):
        self._config = config
        self._client = client
        self._host_factory = host_factory
        det = config.detection
        self._ai = tracker or DetectionTracker(
            self._start_ai_event,
            self._end_event,
            attach_fn=self._attach_ai_type,
            debounce_sec=det.debounce_sec,
            max_duration_sec=det.max_event_duration_sec,
            multi_type=det.multi_type_events,
            name="detection",
        )
        self._motion = DetectionTracker(
            self._start_motion_event,
            self._end_event,
            debounce_sec=det.motion_debounce_sec,
            max_duration_sec=det.max_event_duration_sec,
            type_map={MOTION_KIND: "motion"},
            name="motion",
        )
        # camera_id -> ManagedCamera
        self._cameras: dict[str, ManagedCamera] = {}
        self._backoff: dict[str, ConnectBackoff] = {}
        self._running = False
        self._poll_task: asyncio.Task | None = None
        self._health_task: asyncio.Task | None = None
        self._sync_lock = asyncio.Lock()
        self._bg_tasks: set[asyncio.Task] = set()

    @property
    def cameras(self) -> dict[str, ManagedCamera]:
        return self._cameras

    @property
    def tracker(self) -> DetectionTracker:
        return self._ai

    @property
    def motion_tracker(self) -> DetectionTracker:
        return self._motion

    # ---------------------------------------------------------------- lifecycle

    async def start(self) -> None:
        """Start camera discovery, connection and health-check loops."""
        self._running = True
        try:
            await self._discover_and_sync()
        except Exception as exc:
            logger.error("initial camera discovery failed: %s", _short_error(exc))
        self._poll_task = asyncio.create_task(self._poll_loop())
        self._health_task = asyncio.create_task(self._health_loop())

    async def stop(self) -> None:
        """End open events, disconnect all cameras and stop the loops."""
        self._running = False
        for task in (self._poll_task, self._health_task):
            if task:
                task.cancel()
                try:
                    await task
                except asyncio.CancelledError:
                    pass
        try:
            async with asyncio.timeout(15):
                await self._ai.end_all()
                await self._motion.end_all()
        except Exception as exc:
            logger.warning("could not end all open events on shutdown: %s", _short_error(exc))
        for cam in list(self._cameras.values()):
            await self._disconnect_camera(cam)
        self._cameras.clear()

    async def _poll_loop(self) -> None:
        """Periodically re-discover cameras."""
        while self._running:
            await asyncio.sleep(self._config.discovery.poll_interval_sec)
            if not self._running:
                break
            try:
                await self._discover_and_sync()
            except Exception as exc:
                logger.error("camera discovery failed: %s", _short_error(exc))

    async def _health_loop(self) -> None:
        interval = max(5, self._config.discovery.health_check_interval_sec)
        while self._running:
            await asyncio.sleep(interval)
            if not self._running:
                break
            try:
                await self.health_check()
            except Exception:
                logger.error("health check failed", exc_info=True)

    # ---------------------------------------------------------------- discovery

    async def _discover_and_sync(self) -> None:
        """Fetch cameras from injector and sync connections."""
        cameras = await self._client.list_cameras()
        async with self._sync_lock:
            seen_ids = set()
            to_connect: list[tuple[str, str, str]] = []
            now = time.monotonic()

            for cam_data in cameras:
                cam_id = cam_data["id"]
                host_ip = cam_data["host"]
                mac = cam_data.get("mac", "")
                seen_ids.add(cam_id)

                if cam_id in self._cameras:
                    existing = self._cameras[cam_id]
                    if existing.host_ip == host_ip:
                        continue
                    logger.info("camera %s IP changed %s -> %s, reconnecting", cam_id, existing.host_ip, host_ip)
                    await self._drop_camera(existing)
                    self._backoff.pop(cam_id, None)

                backoff = self._backoff.get(cam_id)
                if backoff is not None and now < backoff.next_attempt:
                    continue
                to_connect.append((cam_id, host_ip, mac))

            if to_connect:
                await asyncio.gather(*(self._connect_camera(*args) for args in to_connect))

            # Hot-remove: disconnect cameras no longer in injector list
            for cam_id in list(self._cameras.keys()):
                if cam_id not in seen_ids:
                    logger.info("camera %s no longer in injector, disconnecting", cam_id)
                    await self._drop_camera(self._cameras[cam_id])
            for cam_id in list(self._backoff.keys()):
                if cam_id not in seen_ids:
                    del self._backoff[cam_id]

    def _get_credentials(self, host_ip: str) -> tuple[str, str]:
        """Get username/password for a camera, checking overrides first."""
        if host_ip in self._config.camera_overrides:
            creds = self._config.camera_overrides[host_ip]
            return creds.username, creds.password
        return self._config.camera_defaults.username, self._config.camera_defaults.password

    def _record_failure(self, camera_id: str, exc: BaseException) -> ConnectBackoff:
        disc = self._config.discovery
        b = self._backoff.setdefault(camera_id, ConnectBackoff())
        b.failures += 1
        base = float(disc.poll_interval_sec)
        cap = float(disc.backoff_max_sec)
        if isinstance(exc, CredentialsInvalidError):
            base = max(base, float(disc.credentials_backoff_sec))
            cap = max(base, float(disc.credentials_backoff_max_sec))
        b.delay = base if b.delay <= 0 else b.delay * 2
        b.delay = min(max(b.delay, base), max(cap, base))
        b.next_attempt = time.monotonic() + b.delay
        return b

    async def _connect_camera(self, camera_id: str, host_ip: str, mac: str) -> bool:
        """Connect to a camera via Baichuan TCP. Returns True on success."""
        username, password = self._get_credentials(host_ip)
        host = self._host_factory(host=host_ip, username=username, password=password)
        cam = ManagedCamera(camera_id, host_ip, mac, host)

        try:
            await host.get_host_data()
            host.baichuan.register_callback(
                callback_id=f"thirdeye_{camera_id}",
                callback=lambda cid=camera_id, h=host: self._on_push(cid, h),
                cmd_id=33,
                channel=None,
            )
            await host.baichuan.subscribe_events()
        except Exception as exc:
            b = self._record_failure(camera_id, exc)
            logger.warning("camera %s at %s: connect failed (%s); retry in %ds (failure #%d)",
                           camera_id, host_ip, _short_error(exc), int(b.delay), b.failures)
            try:
                await host.logout()
            except Exception:
                pass
            return False

        cam.connected = True
        self._cameras[camera_id] = cam
        prev = self._backoff.pop(camera_id, None)
        if prev is not None:
            logger.info("connected to camera %s at %s (after %d failed attempt(s))", camera_id, host_ip, prev.failures)
        else:
            logger.info("connected to camera %s at %s", camera_id, host_ip)
        return True

    async def _disconnect_camera(self, cam: ManagedCamera) -> None:
        """Disconnect from a camera."""
        try:
            cam.host.baichuan.unregister_callback(f"thirdeye_{cam.camera_id}")
            await cam.host.baichuan.unsubscribe_events()
        except Exception:
            pass
        try:
            await cam.host.logout()
        except Exception:
            pass
        cam.connected = False
        logger.info("disconnected from camera %s at %s", cam.camera_id, cam.host_ip)

    async def _drop_camera(self, cam: ManagedCamera) -> None:
        """End the camera's open events, disconnect and forget it."""
        self._cameras.pop(cam.camera_id, None)
        await self._ai.end_camera(cam.camera_id)
        await self._motion.end_camera(cam.camera_id)
        await self._disconnect_camera(cam)

    # ------------------------------------------------------------- health check

    async def health_check(self) -> None:
        """Detect dead Baichuan push connections and reconnect; end stuck events.

        reolink_aio's keepalive loop re-subscribes by itself after short drops
        (camera reboot), but it gives up silently in some paths (e.g. a close
        while no event had been received yet, or a second drop within 60 s), and
        the AI states of the old connection stay frozen. ``session_active`` is
        False once nothing has been received for 60 s (keepalive replies arrive
        every <=30 s on a live connection).
        """
        threshold = max(1, self._config.discovery.health_fail_threshold)
        async with self._sync_lock:
            for cam in list(self._cameras.values()):
                bc = cam.host.baichuan
                try:
                    await bc.check_subscribe_events()
                except Exception as exc:
                    logger.debug("camera %s: check_subscribe_events failed: %s", cam.camera_id, exc)

                if bc.session_active:
                    if cam.unhealthy_checks:
                        logger.info("camera %s: Baichuan connection recovered", cam.camera_id)
                    cam.unhealthy_checks = 0
                    continue

                cam.unhealthy_checks += 1
                if cam.unhealthy_checks < threshold:
                    logger.warning("camera %s: Baichuan connection not alive (%d/%d)",
                                   cam.camera_id, cam.unhealthy_checks, threshold)
                    continue

                logger.warning("camera %s at %s: Baichuan connection dead, reconnecting",
                               cam.camera_id, cam.host_ip)
                await self._drop_camera(cam)
                self._backoff.pop(cam.camera_id, None)
                await self._connect_camera(cam.camera_id, cam.host_ip, cam.mac)

        self._ai.force_end_stuck()
        self._motion.force_end_stuck()

    # -------------------------------------------------------------- push events

    def _on_push(self, camera_id: str, host: Host) -> None:
        """Callback invoked (synchronously) by reolink_aio on every cmd 33 push."""
        try:
            self.process_states(camera_id, host)
        except Exception:
            logger.error("error processing push for camera %s", camera_id, exc_info=True)

    def process_states(self, camera_id: str, host: Host) -> None:
        """Read the current detection states and feed the trackers (sync, no awaits)."""
        det = self._config.detection
        ts = int(time.time() * 1000)
        channels = list(host.channels) or [0]

        for reolink_type in WATCHED_TYPES:
            detected_ch = None
            for ch in channels:
                try:
                    if host.ai_detected(ch, reolink_type):
                        detected_ch = ch
                        break
                except Exception:
                    continue
            self._ai.update(camera_id, reolink_type, detected_ch is not None,
                            channel=detected_ch if detected_ch is not None else channels[0], timestamp_ms=ts)

        if det.motion_events:
            motion_ch = next((ch for ch in channels if self._safe(host.motion_detected, ch)), None)
            self._motion.update(camera_id, MOTION_KIND, motion_ch is not None,
                                channel=motion_ch if motion_ch is not None else channels[0], timestamp_ms=ts)

        if det.doorbell_events:
            cam = self._cameras.get(camera_id)
            visitor_ch = next((ch for ch in channels if self._safe(host.visitor_detected, ch)), None)
            pressed = visitor_ch is not None
            if cam is not None:
                if pressed and not cam.visitor:
                    self._spawn(self._send_ring(camera_id, host, visitor_ch, ts))
                cam.visitor = pressed

    @staticmethod
    def _safe(fn, ch) -> bool:
        try:
            return bool(fn(ch))
        except Exception:
            return False

    def _spawn(self, coro) -> None:
        task = asyncio.get_running_loop().create_task(coro)
        self._bg_tasks.add(task)
        task.add_done_callback(self._bg_tasks.discard)

    # ------------------------------------------------------- injector callbacks

    async def _snapshot(self, camera_id: str, channel: int) -> str | None:
        cam = self._cameras.get(camera_id)
        if cam is None:
            return None
        return await capture_snapshot_b64(cam.host, channel, self._config.detection.snapshot_stream)

    async def _start_ai_event(self, camera_id: str, protect_type: str, channel: int, timestamp_ms: int) -> str:
        thumbnail_b64 = None
        if self._config.detection.snapshot_on_detect:
            thumbnail_b64 = await self._snapshot(camera_id, channel)
        result = await self._client.start_event(
            camera_id=camera_id,
            detect_type=protect_type,
            timestamp_ms=timestamp_ms,
            score=self._config.detection.default_score,
            thumbnail_b64=thumbnail_b64,
        )
        return result.event_id

    async def _attach_ai_type(self, event_id: str, camera_id: str, protect_type: str,
                              channel: int, timestamp_ms: int) -> None:
        thumbnail_b64 = None
        if self._config.detection.snapshot_on_detect:
            thumbnail_b64 = await self._snapshot(camera_id, channel)
        await self._client.attach_type(
            event_id=event_id,
            detect_type=protect_type,
            timestamp_ms=timestamp_ms,
            score=self._config.detection.default_score,
            thumbnail_b64=thumbnail_b64,
        )

    async def _start_motion_event(self, camera_id: str, _protect_type: str, channel: int, timestamp_ms: int) -> str:
        thumbnail_b64 = None
        if self._config.detection.motion_snapshot:
            thumbnail_b64 = await self._snapshot(camera_id, channel)
        result = await self._client.start_motion_event(
            camera_id=camera_id,
            timestamp_ms=timestamp_ms,
            score=self._config.detection.default_score,
            thumbnail_b64=thumbnail_b64,
        )
        return result.event_id

    async def _end_event(self, event_id: str, _camera_id: str, timestamp_ms: int) -> None:
        await self._client.end_event(event_id, timestamp_ms)

    async def _send_ring(self, camera_id: str, host: Host, channel: int, timestamp_ms: int) -> None:
        try:
            thumbnail_b64 = (await capture_snapshot_b64(host, channel, self._config.detection.snapshot_stream)
                             if self._config.detection.snapshot_on_detect else None)
            event_id = await self._client.ring_event(camera_id, timestamp_ms, thumbnail_b64)
            logger.info("doorbell ring on camera %s (event %s)", camera_id, event_id)
        except Exception as exc:
            logger.error("failed to send ring event for camera %s: %s", camera_id, _short_error(exc))
