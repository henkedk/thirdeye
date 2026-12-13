# Changelog

## v1.2.0 (2026-12-13)

### Injector
- Protect Search support: every event gets a native `detectionLabels` row (`camera:`, `eventType:`, `smartDetectType:` labels from the `labels` table) plus `flattenIdentities` for plate/face text. Missing label names are created (Protect needs one restart to load new names).
- Native `metadata.detectedThumbnails` on events (type, objectId, croppedId, confidence, clockBestWall), which the Protect app needs to list smart detections and resolve plate/face names.
- Thumbnail rows now carry `isFullfov`, `timestamp`, width and height.
- New event types: `motion` and `ring`; multiple smart detect types per event (add-type endpoint).
- Optional plate text / face name on event start.
- `build-injector.sh` now actually writes the arm64 binary.

### Bridge
- Race-free detection tracking: no more lost or stuck detections when an end arrives during snapshot capture; debounce merges re-detections into the same event; max event duration safety.
- Per-camera login back-off (exponential, up to 30 min) with one-line logging instead of tracebacks.
- Connection health check and automatic reconnect of dropped Baichuan push connections.
- Feature flags (default off): `multi_type_events`, `motion_events`, `doorbell_events`.
