"""Tests for CameraManager: back-off, health check, push processing, feature flags.

No network: Host and InjectorClient are replaced by fakes.
"""

import asyncio
import logging
import time

import pytest
from reolink_aio.exceptions import CredentialsInvalidError, ReolinkConnectionError

from thirdeye_bridge.camera_manager import CameraManager
from thirdeye_bridge.config import BridgeConfig
from thirdeye_bridge.injector_client import EventStartResult

JPEG_B64 = "/9j/AA=="


class FakeBaichuan:
    def __init__(self):
        self.callbacks = {}
        self.subscribed = False
        self.session_active = True
        self.check_calls = 0

    def register_callback(self, callback_id, callback, cmd_id=None, channel=None):
        self.callbacks[callback_id] = callback

    def unregister_callback(self, callback_id):
        self.callbacks.pop(callback_id, None)

    async def subscribe_events(self):
        self.subscribed = True

    async def unsubscribe_events(self):
        self.subscribed = False

    async def check_subscribe_events(self):
        self.check_calls += 1

    def push(self):
        for cb in list(self.callbacks.values()):
            cb()


class FakeHost:
    instances: list["FakeHost"] = []
    fail_with: dict[str, BaseException] = {}

    def __init__(self, host, username, password):
        self.host = host
        self.channels = [0]
        self.baichuan = FakeBaichuan()
        self.ai = {}
        self.motion = False
        self.visitor = False
        self.logged_out = False
        FakeHost.instances.append(self)

    async def get_host_data(self):
        exc = FakeHost.fail_with.get(self.host)
        if exc is not None:
            raise exc

    async def logout(self):
        self.logged_out = True

    async def get_snapshot(self, channel=0, stream=None):
        return b"\xff\xd8\xff\x00"

    def ai_detected(self, channel, t):
        return self.ai.get(t, False)

    def motion_detected(self, channel):
        return self.motion

    def visitor_detected(self, channel):
        return self.visitor


class FakeClient:
    def __init__(self, cameras):
        self.cameras = cameras
        self.calls = []
        self._n = 0

    async def list_cameras(self):
        return self.cameras

    async def start_event(self, camera_id, detect_type, timestamp_ms, score, thumbnail_b64=None):
        self._n += 1
        self.calls.append(("start", camera_id, detect_type, score, thumbnail_b64 is not None))
        return EventStartResult(f"evt-{self._n}", "sdo")

    async def attach_type(self, event_id, detect_type, timestamp_ms, score, thumbnail_b64=None):
        self.calls.append(("attach", event_id, detect_type))
        return "sdo2"

    async def start_motion_event(self, camera_id, timestamp_ms, score, thumbnail_b64=None):
        self._n += 1
        self.calls.append(("motion", camera_id))
        return EventStartResult(f"evt-{self._n}", "")

    async def ring_event(self, camera_id, timestamp_ms, thumbnail_b64=None):
        self.calls.append(("ring", camera_id))
        return "ring-1"

    async def end_event(self, event_id, timestamp_ms):
        self.calls.append(("end", event_id))


CAM1 = {"id": "672e862e0133bb03e40003f1", "host": "10.0.0.1", "mac": "AA"}
CAM2 = {"id": "672e862e0190bb03e40003f4", "host": "10.0.0.2", "mac": "BB"}


@pytest.fixture(autouse=True)
def reset_fakes():
    FakeHost.instances = []
    FakeHost.fail_with = {}
    yield


def make_manager(cameras, **det):
    cfg = BridgeConfig()
    cfg.discovery.poll_interval_sec = 60
    cfg.detection.debounce_sec = 0.01
    for k, v in det.items():
        setattr(cfg.detection, k, v)
    client = FakeClient(cameras)
    return CameraManager(cfg, client, host_factory=FakeHost), client


def host_for(ip):
    return [h for h in FakeHost.instances if h.host == ip][-1]


class TestBackoff:
    async def test_failure_sets_backoff_and_skips_until_due(self):
        m, _ = make_manager([CAM1])
        FakeHost.fail_with["10.0.0.1"] = ReolinkConnectionError("Connect call failed")
        await m._discover_and_sync()
        b = m._backoff[CAM1["id"]]
        assert b.failures == 1 and b.delay == 60
        n = len(FakeHost.instances)
        await m._discover_and_sync()  # within back-off: no new attempt
        assert len(FakeHost.instances) == n

    async def test_exponential_growth_and_cap(self):
        m, _ = make_manager([CAM1])
        FakeHost.fail_with["10.0.0.1"] = ReolinkConnectionError("x")
        delays = []
        for _ in range(8):
            m._backoff.get(CAM1["id"]) and setattr(m._backoff[CAM1["id"]], "next_attempt", 0)
            await m._discover_and_sync()
            delays.append(m._backoff[CAM1["id"]].delay)
        assert delays[:6] == [60, 120, 240, 480, 960, 1800]
        assert max(delays) == 1800

    async def test_credentials_error_backs_off_longer(self):
        m, _ = make_manager([CAM1])
        FakeHost.fail_with["10.0.0.1"] = CredentialsInvalidError("Login has been locked")
        await m._discover_and_sync()
        b = m._backoff[CAM1["id"]]
        assert b.delay == 900
        b.next_attempt = 0
        await m._discover_and_sync()
        assert m._backoff[CAM1["id"]].delay == 1800

    async def test_success_resets_backoff(self):
        m, _ = make_manager([CAM1])
        FakeHost.fail_with["10.0.0.1"] = ReolinkConnectionError("x")
        await m._discover_and_sync()
        FakeHost.fail_with.clear()
        m._backoff[CAM1["id"]].next_attempt = 0
        await m._discover_and_sync()
        assert CAM1["id"] in m.cameras
        assert CAM1["id"] not in m._backoff

    async def test_one_concise_log_line_without_traceback(self, caplog):
        m, _ = make_manager([CAM1])
        FakeHost.fail_with["10.0.0.1"] = CredentialsInvalidError("Host 10.0.0.1:443: Invalid\ncredentials")
        with caplog.at_level(logging.WARNING, logger="thirdeye_bridge.camera_manager"):
            await m._discover_and_sync()
        recs = [r for r in caplog.records if r.name == "thirdeye_bridge.camera_manager"]
        assert len(recs) == 1
        assert recs[0].exc_info is None
        msg = recs[0].getMessage()
        assert "\n" not in msg and "CredentialsInvalidError" in msg and "retry in 900s" in msg

    async def test_failing_camera_does_not_block_others(self):
        m, _ = make_manager([CAM1, CAM2])
        FakeHost.fail_with["10.0.0.1"] = ReolinkConnectionError("x")
        await m._discover_and_sync()
        assert list(m.cameras) == [CAM2["id"]]
        assert host_for("10.0.0.1").logged_out

    async def test_removed_camera_backoff_forgotten(self):
        m, client = make_manager([CAM1])
        FakeHost.fail_with["10.0.0.1"] = ReolinkConnectionError("x")
        await m._discover_and_sync()
        client.cameras = []
        await m._discover_and_sync()
        assert m._backoff == {}


class TestPushProcessing:
    async def test_push_starts_and_ends_event(self):
        m, client = make_manager([CAM1])
        await m._discover_and_sync()
        h = host_for("10.0.0.1")
        h.ai["people"] = True
        h.baichuan.push()
        h.baichuan.push()  # duplicate push, same state
        await m.tracker.drain()
        assert client.calls == [("start", CAM1["id"], "person", 85, True)]
        h.ai["people"] = False
        h.baichuan.push()
        await asyncio.sleep(0.03)
        await m.tracker.drain()
        assert client.calls[-1] == ("end", "evt-1")

    async def test_motion_and_doorbell_off_by_default(self):
        m, client = make_manager([CAM1])
        await m._discover_and_sync()
        h = host_for("10.0.0.1")
        h.motion = True
        h.visitor = True
        h.baichuan.push()
        await asyncio.sleep(0.01)
        await m.motion_tracker.drain()
        assert client.calls == []

    async def test_motion_events_when_enabled(self):
        m, client = make_manager([CAM1], motion_events=True, motion_debounce_sec=0.01)
        await m._discover_and_sync()
        h = host_for("10.0.0.1")
        h.motion = True
        h.baichuan.push()
        await m.motion_tracker.drain()
        h.motion = False
        h.baichuan.push()
        await asyncio.sleep(0.03)
        await m.motion_tracker.drain()
        assert client.calls == [("motion", CAM1["id"]), ("end", "evt-1")]

    async def test_doorbell_ring_once_per_press(self):
        m, client = make_manager([CAM1], doorbell_events=True)
        await m._discover_and_sync()
        h = host_for("10.0.0.1")
        h.visitor = True
        h.baichuan.push()
        h.baichuan.push()
        await asyncio.sleep(0.01)
        h.visitor = False
        h.baichuan.push()
        h.visitor = True
        h.baichuan.push()
        await asyncio.sleep(0.01)
        assert [c[0] for c in client.calls] == ["ring", "ring"]

    async def test_multi_type_attach_when_enabled(self):
        m, client = make_manager([CAM1], multi_type_events=True)
        await m._discover_and_sync()
        h = host_for("10.0.0.1")
        h.ai["people"] = True
        h.ai["dog_cat"] = True
        h.baichuan.push()
        await m.tracker.drain()
        assert [c[0] for c in client.calls] == ["start", "attach"]
        assert client.calls[1] == ("attach", "evt-1", "animal")


class TestHealthCheck:
    async def test_healthy_connection_untouched(self):
        m, _ = make_manager([CAM1])
        await m._discover_and_sync()
        h = host_for("10.0.0.1")
        await m.health_check()
        assert h.baichuan.check_calls == 1
        assert m.cameras[CAM1["id"]].host is h

    async def test_dead_connection_reconnects_after_threshold_and_ends_events(self):
        m, client = make_manager([CAM1])
        m._config.discovery.health_fail_threshold = 2
        await m._discover_and_sync()
        h = host_for("10.0.0.1")
        h.ai["people"] = True
        h.baichuan.push()
        await m.tracker.drain()
        h.baichuan.session_active = False
        await m.health_check()
        assert m.cameras[CAM1["id"]].host is h  # 1/2: wait
        await m.health_check()
        await m.tracker.drain()
        new = m.cameras[CAM1["id"]].host
        assert new is not h, "reconnected with a fresh Host"
        assert h.logged_out
        assert ("end", "evt-1") in client.calls, "open event ended on dead connection"

    async def test_recovery_resets_counter(self):
        m, _ = make_manager([CAM1])
        await m._discover_and_sync()
        h = host_for("10.0.0.1")
        h.baichuan.session_active = False
        await m.health_check()
        h.baichuan.session_active = True
        await m.health_check()
        assert m.cameras[CAM1["id"]].unhealthy_checks == 0

    async def test_failed_reconnect_goes_to_backoff(self):
        m, _ = make_manager([CAM1])
        m._config.discovery.health_fail_threshold = 1
        await m._discover_and_sync()
        host_for("10.0.0.1").baichuan.session_active = False
        FakeHost.fail_with["10.0.0.1"] = ReolinkConnectionError("down")
        await m.health_check()
        assert CAM1["id"] not in m.cameras
        assert m._backoff[CAM1["id"]].failures == 1

    async def test_health_check_force_ends_stuck_events(self):
        m, client = make_manager([CAM1], max_event_duration_sec=0.01)
        await m._discover_and_sync()
        h = host_for("10.0.0.1")
        h.ai["people"] = True
        h.baichuan.push()
        await m.tracker.drain()
        await asyncio.sleep(0.02)
        await m.health_check()
        await m.tracker.drain()
        assert client.calls[-1] == ("end", "evt-1")


class TestStop:
    async def test_stop_ends_open_events_and_disconnects(self):
        m, client = make_manager([CAM1])
        await m.start()
        h = host_for("10.0.0.1")
        h.ai["vehicle"] = True
        h.baichuan.push()
        await m.tracker.drain()
        await m.stop()
        assert client.calls[-1] == ("end", "evt-1")
        assert h.logged_out and m.cameras == {}


class TestSnapshotStream:
    async def test_snapshot_stream_passed_through(self):
        m, client = make_manager([CAM1], snapshot_stream="sub")
        await m._discover_and_sync()
        h = host_for("10.0.0.1")
        seen = []

        async def snap(channel=0, stream=None):
            seen.append(stream)
            return b"\xff\xd8\xff\x00"

        h.get_snapshot = snap
        h.ai["people"] = True
        h.baichuan.push()
        await m.tracker.drain()
        assert seen == ["sub"]
        assert client.calls[0][-1] is True  # thumbnail sent
