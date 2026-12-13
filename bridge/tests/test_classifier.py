"""Tests for thirdeye_bridge.classifier (type mapping + DetectionTracker)."""

import asyncio
import time

import pytest

from thirdeye_bridge.classifier import TYPE_MAP, WATCHED_TYPES, DetectionTracker

DEB = 0.05  # debounce used in tests (seconds)


class TestTypeMapping:
    def test_people_maps_to_person(self):
        assert TYPE_MAP["people"] == "person"

    def test_vehicle_maps_to_vehicle(self):
        assert TYPE_MAP["vehicle"] == "vehicle"

    def test_dog_cat_maps_to_animal(self):
        assert TYPE_MAP["dog_cat"] == "animal"

    def test_unknown_type_not_in_map(self):
        assert "face" not in TYPE_MAP
        assert "visitor" not in TYPE_MAP

    def test_watched_types_matches_map_keys(self):
        assert set(WATCHED_TYPES) == set(TYPE_MAP.keys())


class FakeInjector:
    """Records calls; start/attach can be gated or made to fail."""

    def __init__(self):
        self.calls: list[tuple] = []
        self.gate: asyncio.Event | None = None
        self.fail_start = 0
        self._n = 0

    async def start(self, camera_id, protect_type, channel, ts):
        self.calls.append(("start", camera_id, protect_type, ts))
        if self.gate is not None:
            await self.gate.wait()
        if self.fail_start:
            self.fail_start -= 1
            raise RuntimeError("injector down")
        self._n += 1
        return f"evt-{self._n}"

    async def attach(self, event_id, camera_id, protect_type, channel, ts):
        self.calls.append(("attach", event_id, protect_type, ts))

    async def end(self, event_id, camera_id, ts):
        self.calls.append(("end", event_id, ts))

    def kinds(self):
        return [c[0] for c in self.calls]


def make(inj, **kw):
    kw.setdefault("debounce_sec", DEB)
    return DetectionTracker(inj.start, inj.end, attach_fn=inj.attach, **kw)


async def settle(tracker, extra=0.0):
    await asyncio.sleep(DEB * 2 + extra)
    await tracker.drain()


class TestLifecycle:
    async def test_start_then_end_after_debounce(self):
        inj = FakeInjector()
        t = make(inj)
        t.update("cam1", "people", True, timestamp_ms=1000)
        await t.drain()
        assert inj.calls == [("start", "cam1", "person", 1000)]
        t.update("cam1", "people", False, timestamp_ms=2000)
        await asyncio.sleep(DEB / 3)
        assert inj.kinds() == ["start"], "end must be delayed by debounce"
        await settle(t)
        assert inj.calls[-1] == ("end", "evt-1", 2000), "end uses the off-edge timestamp"
        assert t.open_events() == {}

    async def test_unknown_type_ignored(self):
        inj = FakeInjector()
        t = make(inj)
        t.update("cam1", "face", True)
        await t.drain()
        assert inj.calls == []

    async def test_repeated_on_is_single_start(self):
        inj = FakeInjector()
        t = make(inj)
        for _ in range(5):
            t.update("cam1", "people", True)
        await t.drain()
        assert inj.kinds() == ["start"]

    async def test_end_without_start_is_noop(self):
        inj = FakeInjector()
        t = make(inj)
        t.update("cam1", "people", False)
        await settle(t)
        assert inj.calls == []


class TestStartInFlightRace:
    async def test_duplicate_on_while_start_in_flight(self):
        inj = FakeInjector()
        inj.gate = asyncio.Event()
        t = make(inj)
        t.update("cam1", "people", True)
        await asyncio.sleep(0)
        t.update("cam1", "people", False)
        t.update("cam1", "people", True)  # flaps back on while start in flight
        t.update("cam1", "people", True)
        inj.gate.set()
        await settle(t)
        assert inj.kinds() == ["start"], "no duplicate start, no end (still detected)"
        assert t.get_state("cam1", "people").event_id == "evt-1"

    async def test_off_while_start_in_flight_is_queued(self):
        inj = FakeInjector()
        inj.gate = asyncio.Event()
        t = make(inj)
        t.update("cam1", "people", True, timestamp_ms=1000)
        await asyncio.sleep(0)
        t.update("cam1", "people", False, timestamp_ms=1500)
        await asyncio.sleep(DEB * 2)
        assert inj.kinds() == ["start"]  # still blocked
        inj.gate.set()
        await settle(t)
        assert inj.calls == [("start", "cam1", "person", 1000), ("end", "evt-1", 1500)]
        st = t.get_state("cam1", "people")
        assert st.event_id is None and not st.detected and not st.starting

    async def test_new_detection_after_queued_end_starts_new_event(self):
        inj = FakeInjector()
        inj.gate = asyncio.Event()
        t = make(inj)
        t.update("cam1", "people", True)
        await asyncio.sleep(0)
        t.update("cam1", "people", False)
        inj.gate.set()
        await settle(t)
        t.update("cam1", "people", True)
        await t.drain()
        assert inj.kinds() == ["start", "end", "start"]


class TestStartFailure:
    async def test_failure_clears_state_and_next_push_retries(self):
        inj = FakeInjector()
        inj.fail_start = 1
        t = make(inj)
        t.update("cam1", "people", True)
        await t.drain()
        st = t.get_state("cam1", "people")
        assert st.event_id is None and not st.detected and not st.starting
        # Next push still reports the person -> retry
        t.update("cam1", "people", True)
        await t.drain()
        assert inj.kinds() == ["start", "start"]
        assert t.get_state("cam1", "people").event_id == "evt-1"

    async def test_failure_with_off_in_flight_sends_no_end(self):
        inj = FakeInjector()
        inj.fail_start = 1
        inj.gate = asyncio.Event()
        t = make(inj)
        t.update("cam1", "people", True)
        await asyncio.sleep(0)
        t.update("cam1", "people", False)
        inj.gate.set()
        await settle(t)
        assert inj.kinds() == ["start"]


class TestDebounceMerge:
    async def test_resume_within_debounce_keeps_same_event(self):
        inj = FakeInjector()
        t = make(inj)
        t.update("cam1", "people", True)
        await t.drain()
        t.update("cam1", "people", False, timestamp_ms=2000)
        await asyncio.sleep(DEB / 3)
        t.update("cam1", "people", True)  # back within debounce
        await settle(t)
        assert inj.kinds() == ["start"], "pending end cancelled, no new start"
        assert t.get_state("cam1", "people").event_id == "evt-1"
        t.update("cam1", "people", False, timestamp_ms=5000)
        await settle(t)
        assert inj.calls[-1] == ("end", "evt-1", 5000)
        assert inj.kinds() == ["start", "end"]

    async def test_restart_after_debounce_is_new_event(self):
        inj = FakeInjector()
        t = make(inj)
        t.update("cam1", "people", True)
        await t.drain()
        t.update("cam1", "people", False)
        await settle(t)
        t.update("cam1", "people", True)
        await t.drain()
        assert inj.kinds() == ["start", "end", "start"]
        assert t.get_state("cam1", "people").event_id == "evt-2"


class TestIndependence:
    async def test_cameras_and_types_independent(self):
        inj = FakeInjector()
        t = make(inj)
        t.update("cam1", "people", True)
        t.update("cam2", "people", True)
        t.update("cam1", "vehicle", True)
        await t.drain()
        starts = sorted((c[1], c[2]) for c in inj.calls if c[0] == "start")
        assert starts == [("cam1", "person"), ("cam1", "vehicle"), ("cam2", "person")]


class TestMaxDuration:
    async def test_stuck_event_force_ended(self):
        inj = FakeInjector()
        t = make(inj, max_duration_sec=0.05, clock_ms=lambda: 9999)
        t.update("cam1", "people", True)
        await t.drain()
        assert t.force_end_stuck() == 0
        await asyncio.sleep(0.06)
        assert t.force_end_stuck() == 1
        await t.drain()
        assert inj.calls[-1] == ("end", "evt-1", 9999)
        st = t.get_state("cam1", "people")
        assert st.event_id is None and not st.detected
        # Still detected on the next push -> a fresh event
        t.update("cam1", "people", True)
        await t.drain()
        assert inj.kinds() == ["start", "end", "start"]

    async def test_zero_disables(self):
        inj = FakeInjector()
        t = make(inj, max_duration_sec=0)
        t.update("cam1", "people", True)
        await t.drain()
        assert t.force_end_stuck() == 0


class TestEndCamera:
    async def test_end_camera_ends_open_and_pending(self):
        inj = FakeInjector()
        t = make(inj, clock_ms=lambda: 7777)
        t.update("cam1", "people", True)
        t.update("cam1", "vehicle", True)
        t.update("cam2", "people", True)
        await t.drain()
        t.update("cam1", "vehicle", False)  # pending debounced end
        await t.end_camera("cam1")
        await settle(t)
        ends = sorted(c[1] for c in inj.calls if c[0] == "end")
        assert len(ends) == 2, "each cam1 event ended exactly once"
        assert set(t.open_events()) == {"evt-3"}  # cam2 untouched
        assert t.get_state("cam1", "people") is None

    async def test_end_camera_during_start_in_flight(self):
        inj = FakeInjector()
        inj.gate = asyncio.Event()
        t = make(inj)
        t.update("cam1", "people", True)
        await asyncio.sleep(0)
        await t.end_camera("cam1")
        inj.gate.set()
        await settle(t)
        assert inj.kinds() == ["start", "end"]


class TestMultiType:
    async def test_second_type_attaches_to_open_event(self):
        inj = FakeInjector()
        t = make(inj, multi_type=True)
        t.update("cam1", "people", True, timestamp_ms=1000)
        await t.drain()
        t.update("cam1", "dog_cat", True, timestamp_ms=1500)
        await t.drain()
        assert inj.calls == [("start", "cam1", "person", 1000), ("attach", "evt-1", "animal", 1500)]
        t.update("cam1", "people", False, timestamp_ms=2000)
        await settle(t)
        assert "end" not in inj.kinds(), "event stays open while animal is detected"
        t.update("cam1", "dog_cat", False, timestamp_ms=3000)
        await settle(t)
        assert inj.calls[-1] == ("end", "evt-1", 3000)
        assert inj.kinds().count("end") == 1

    async def test_simultaneous_types_serialised(self):
        inj = FakeInjector()
        t = make(inj, multi_type=True)
        t.update("cam1", "people", True)
        t.update("cam1", "dog_cat", True)  # same push, before first start returns
        await t.drain()
        assert inj.kinds() == ["start", "attach"]

    async def test_other_camera_not_attached(self):
        inj = FakeInjector()
        t = make(inj, multi_type=True)
        t.update("cam1", "people", True)
        t.update("cam2", "dog_cat", True)
        await t.drain()
        assert inj.kinds() == ["start", "start"]

    async def test_disabled_by_default(self):
        inj = FakeInjector()
        t = make(inj)
        t.update("cam1", "people", True)
        await t.drain()
        t.update("cam1", "dog_cat", True)
        await t.drain()
        assert inj.kinds() == ["start", "start"]

    async def test_attach_failure_falls_back_to_new_event(self):
        inj = FakeInjector()

        async def bad_attach(*a):
            raise RuntimeError("404 not found")

        t = DetectionTracker(inj.start, inj.end, attach_fn=bad_attach, multi_type=True, debounce_sec=DEB)
        t.update("cam1", "people", True)
        await t.drain()
        t.update("cam1", "dog_cat", True)
        await t.drain()
        assert inj.kinds() == ["start", "start"]
        assert len(t.open_events()) == 2
