"""Detection type mapping and race-free start/end tracking.

The camera pushes raw on/off states. The :class:`DetectionTracker` turns them
into Protect event start/end calls:

* State is changed *synchronously* on every on/off edge, before any await, so a
  second "on" cannot start a duplicate event and an "off" arriving while the
  start request is still in flight is never lost (the start task checks the
  latest state when it returns and schedules the end itself).
* All injector calls for one key are serialised with an ``asyncio.Lock``
  (key = camera + type, or camera-wide when multi-type events are enabled).
* Debounce = "delay the end". An "off" schedules the end ``debounce_sec`` later;
  an "on" within that window cancels the pending end and the same Protect event
  continues (merging).
* A failed start clears the state, so the next push showing the object retries.
* ``force_end_stuck`` ends events that have been open longer than
  ``max_duration_sec`` (lost "off", dropped connection, ...).
"""

from __future__ import annotations

import asyncio
import logging
import time
from dataclasses import dataclass
from typing import Awaitable, Callable

logger = logging.getLogger(__name__)

# Reolink Baichuan AI type -> Protect smartDetectObject type
TYPE_MAP: dict[str, str] = {
    "people": "person",
    "vehicle": "vehicle",
    "dog_cat": "animal",
}

# All Reolink AI types we monitor
WATCHED_TYPES = list(TYPE_MAP.keys())

# (camera_id, protect_type, channel, timestamp_ms) -> event_id
StartFn = Callable[[str, str, int, int], Awaitable[str]]
# (event_id, camera_id, protect_type, channel, timestamp_ms) -> None
AttachFn = Callable[[str, str, str, int, int], Awaitable[None]]
# (event_id, camera_id, timestamp_ms) -> None
EndFn = Callable[[str, str, int], Awaitable[None]]

Key = tuple[str, str]  # (camera_id, kind)


def _now_ms() -> int:
    return int(time.time() * 1000)


@dataclass
class KeyState:
    """Per camera+type detection state."""
    camera_id: str
    kind: str
    protect_type: str
    detected: bool = False          # latest raw state reported by the camera
    starting: bool = False          # start (or attach) request in flight
    event_id: str | None = None     # open Protect event
    started_mono: float = 0.0
    off_ts_ms: int = 0              # wall-clock time of the last on->off edge
    off_mono: float = 0.0
    channel: int = 0
    end_task: asyncio.Task | None = None  # pending (debounced) end

    @property
    def key(self) -> Key:
        return (self.camera_id, self.kind)


class DetectionTracker:
    """Turns raw on/off detection states into injector start/attach/end calls."""

    def __init__(
        self,
        start_fn: StartFn,
        end_fn: EndFn,
        *,
        debounce_sec: float = 2.0,
        max_duration_sec: float = 600.0,
        attach_fn: AttachFn | None = None,
        multi_type: bool = False,
        type_map: dict[str, str] | None = None,
        name: str = "detection",
        clock_ms: Callable[[], int] = _now_ms,
    ):
        self._start_fn = start_fn
        self._end_fn = end_fn
        self._attach_fn = attach_fn
        self.debounce_sec = debounce_sec
        self.max_duration_sec = max_duration_sec
        self.multi_type = multi_type and attach_fn is not None
        self._type_map = type_map if type_map is not None else TYPE_MAP
        self._name = name
        self._clock_ms = clock_ms
        self._states: dict[Key, KeyState] = {}
        self._locks: dict[Key, asyncio.Lock] = {}
        # event_id -> keys currently contributing to that Protect event
        self._members: dict[str, set[Key]] = {}
        self._tasks: set[asyncio.Task] = set()

    # ------------------------------------------------------------------ helpers

    def get_state(self, camera_id: str, kind: str) -> KeyState | None:
        return self._states.get((camera_id, kind))

    def open_events(self) -> dict[str, set[Key]]:
        """event_id -> contributing keys (copy, for inspection/tests)."""
        return {k: set(v) for k, v in self._members.items()}

    def _lock_for(self, key: Key) -> asyncio.Lock:
        lk = (key[0], "*") if self.multi_type else key
        lock = self._locks.get(lk)
        if lock is None:
            lock = self._locks[lk] = asyncio.Lock()
        return lock

    def _spawn(self, coro) -> asyncio.Task:
        task = asyncio.get_running_loop().create_task(coro)
        self._tasks.add(task)
        task.add_done_callback(self._tasks.discard)
        return task

    async def drain(self) -> None:
        """Wait until all in-flight work has finished (used by tests/shutdown)."""
        while self._tasks:
            await asyncio.gather(*list(self._tasks), return_exceptions=True)

    # ------------------------------------------------------------- state input

    def update(
        self,
        camera_id: str,
        kind: str,
        detected: bool,
        channel: int = 0,
        timestamp_ms: int | None = None,
    ) -> None:
        """Feed the latest raw state. Synchronous; never awaits."""
        protect_type = self._type_map.get(kind)
        if protect_type is None:
            return
        key = (camera_id, kind)
        st = self._states.get(key)
        if st is None:
            st = self._states[key] = KeyState(camera_id, kind, protect_type)
        ts = timestamp_ms if timestamp_ms is not None else self._clock_ms()

        if detected:
            if st.detected:
                return  # unchanged
            st.detected = True
            st.channel = channel
            if st.end_task is not None:
                # Came back within the debounce window: keep the same event.
                st.end_task.cancel()
                st.end_task = None
                logger.debug("%s %s on camera %s resumed within debounce, merged into event %s",
                             self._name, protect_type, camera_id, st.event_id)
                return
            if st.event_id is None and not st.starting:
                st.starting = True
                self._spawn(self._run_start(st, ts))
            return

        # off edge
        if not st.detected:
            return
        st.detected = False
        st.off_ts_ms = ts
        st.off_mono = time.monotonic()
        if st.event_id is not None and not st.starting:
            self._schedule_end(st, self.debounce_sec)
        # If a start is in flight, _run_start sees detected=False and ends it.

    # ---------------------------------------------------------------- internals

    def _find_shared_event(self, st: KeyState) -> str | None:
        for other in self._states.values():
            if other is st or other.camera_id != st.camera_id:
                continue
            if other.event_id is not None and other.event_id in self._members:
                return other.event_id
        return None

    async def _run_start(self, st: KeyState, ts: int) -> None:
        key = st.key
        success = False
        try:
            async with self._lock_for(key):
                event_id: str | None = None
                shared = self._find_shared_event(st) if self.multi_type else None
                if shared is not None:
                    try:
                        await self._attach_fn(shared, st.camera_id, st.protect_type, st.channel, ts)  # type: ignore[misc]
                        event_id = shared
                        logger.info("%s %s on camera %s attached to event %s",
                                    self._name, st.protect_type, st.camera_id, shared)
                    except Exception as exc:
                        logger.warning("%s attach of %s to event %s failed (%s), starting a separate event",
                                       self._name, st.protect_type, shared, exc)
                if event_id is None:
                    event_id = await self._start_fn(st.camera_id, st.protect_type, st.channel, ts)
                    logger.info("%s started: %s on camera %s (event %s)",
                                self._name, st.protect_type, st.camera_id, event_id)

                st.event_id = event_id
                st.started_mono = time.monotonic()
                self._members.setdefault(event_id, set()).add(key)
                success = True

                if not st.detected:
                    # "off" arrived while the start was in flight: queue the end now.
                    elapsed = time.monotonic() - st.off_mono
                    self._schedule_end(st, max(0.0, self.debounce_sec - elapsed))
        except asyncio.CancelledError:
            raise
        except Exception as exc:
            logger.error("%s start failed for %s on camera %s: %s",
                         self._name, st.protect_type, st.camera_id, exc)
        finally:
            st.starting = False
            if not success:
                # Clear so the next push that still shows the object retries.
                st.detected = False
                st.event_id = None

    def _schedule_end(self, st: KeyState, delay: float) -> None:
        if st.end_task is not None:
            st.end_task.cancel()
        st.end_task = self._spawn(self._delayed_end(st, delay))

    async def _delayed_end(self, st: KeyState, delay: float) -> None:
        if delay > 0:
            await asyncio.sleep(delay)
        if st.end_task is not asyncio.current_task():
            return  # superseded
        # Commit point: from here on the end can no longer be cancelled by a
        # resumed detection; a new "on" will start a fresh event instead.
        st.end_task = None
        event_id = st.event_id
        st.event_id = None
        if event_id is not None:
            await self._finish(st.key, event_id, st.off_ts_ms)

    async def _finish(self, key: Key, event_id: str, ts: int) -> None:
        async with self._lock_for(key):
            members = self._members.get(event_id)
            if members is not None:
                members.discard(key)
                if members:
                    logger.debug("%s %s left event %s, %d type(s) still active",
                                 self._name, key[1], event_id, len(members))
                    return
                self._members.pop(event_id, None)
            try:
                await self._end_fn(event_id, key[0], ts)
                logger.info("%s ended: %s on camera %s (event %s)", self._name, key[1], key[0], event_id)
            except Exception as exc:
                logger.error("%s end failed for event %s on camera %s: %s", self._name, event_id, key[0], exc)

    # ------------------------------------------------------------ maintenance

    def _end_now(self, st: KeyState, ts: int) -> asyncio.Task | None:
        if st.end_task is not None:
            st.end_task.cancel()
            st.end_task = None
        st.detected = False
        event_id = st.event_id
        st.event_id = None
        if event_id is None:
            return None
        return self._spawn(self._finish(st.key, event_id, ts))

    def force_end_stuck(self) -> int:
        """End events open longer than max_duration_sec. Returns count."""
        if self.max_duration_sec <= 0:
            return 0
        now = time.monotonic()
        ts = self._clock_ms()
        count = 0
        for st in list(self._states.values()):
            if st.event_id is None or st.starting:
                continue
            if now - st.started_mono < self.max_duration_sec:
                continue
            logger.warning("%s %s on camera %s open for %.0fs (> %.0fs), force-ending event %s",
                           self._name, st.protect_type, st.camera_id, now - st.started_mono,
                           self.max_duration_sec, st.event_id)
            self._end_now(st, ts)
            count += 1
        return count

    async def end_camera(self, camera_id: str) -> None:
        """End every open event of a camera (disconnect / removal) and reset its state."""
        ts = self._clock_ms()
        tasks = [t for st in list(self._states.values())
                 if st.camera_id == camera_id and (t := self._end_now(st, ts)) is not None]
        if tasks:
            await asyncio.gather(*tasks, return_exceptions=True)
        for key in [k for k, st in self._states.items() if st.camera_id == camera_id and not st.starting]:
            del self._states[key]

    async def end_all(self) -> None:
        """End all open events (shutdown)."""
        for cam in {st.camera_id for st in self._states.values()}:
            await self.end_camera(cam)
