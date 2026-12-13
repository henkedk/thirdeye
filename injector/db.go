package main

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	_ "github.com/lib/pq"
)

type DB struct {
	conn *sql.DB
}

func NewDB(cfg DBConfig) (*DB, error) {
	dsn := fmt.Sprintf("host=%s port=%d dbname=%s user=%s sslmode=disable",
		cfg.Socket, cfg.Port, cfg.Name, cfg.User)

	conn, err := sql.Open("postgres", dsn)
	if err != nil {
		return nil, fmt.Errorf("opening database: %w", err)
	}

	conn.SetMaxOpenConns(5)
	conn.SetMaxIdleConns(2)
	conn.SetConnMaxLifetime(5 * time.Minute)

	if err := conn.Ping(); err != nil {
		return nil, fmt.Errorf("pinging database: %w", err)
	}

	return &DB{conn: conn}, nil
}

func (d *DB) Close() error {
	return d.conn.Close()
}

func (d *DB) Raw() *sql.DB {
	return d.conn
}

// generate24HexID generates a 24-char hex string (12 random bytes).
// This length is critical: Protect routes 24-char thumbnailIds to the local thumbnails table.
func generate24HexID() (string, error) {
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

type EventStartResult struct {
	EventID             string `json:"eventId"`
	SmartDetectObjectID string `json:"smartDetectObjectId,omitempty"`
	labelOutcome
}

// InsertEvent creates an event, smartDetectObject, and thumbnail in a single transaction.
// Kept for the original smartDetectZone code path.
func (d *DB) InsertEvent(cameraID, detectType string, timestamp int64, score int, thumbnailData []byte, preBufferMs, postBufferMs int64) (*EventStartResult, error) {
	return d.InsertTypedEvent(EventTypeSmartDetect, cameraID, detectType, timestamp, score, thumbnailData, preBufferMs, postBufferMs, identity{})
}

// InsertTypedEvent creates an event of the given Protect type in one transaction:
//
//   - smartDetectZone: event + smartDetectObject + thumbnail (thumbnail required),
//     metadata.detectedThumbnails like native events
//   - motion:          event (smartDetectTypes []) + optional thumbnail, buffered start
//   - ring:            instantaneous event (end = start) + optional thumbnail, no buffers
//
// All types also get their "detectionLabels" row so Protect's Search finds them.
func (d *DB) InsertTypedEvent(eventType, cameraID, detectType string, timestamp int64, score int, thumbnailData []byte, preBufferMs, postBufferMs int64, id identity) (*EventStartResult, error) {
	eventID := newUUID()
	now := time.Now().UTC().Format(time.RFC3339)

	start := timestamp - preBufferMs
	var end sql.NullInt64
	smartDetectTypes := `[]`
	switch eventType {
	case EventTypeSmartDetect:
		smartDetectTypes = fmt.Sprintf(`["%s"]`, detectType)
	case EventTypeRing:
		start = timestamp
		end = sql.NullInt64{Int64: timestamp, Valid: true}
	case EventTypeMotion:
	default:
		return nil, fmt.Errorf("unsupported event type %q", eventType)
	}
	if eventType == EventTypeSmartDetect && thumbnailData == nil {
		return nil, fmt.Errorf("smartDetectZone events require a thumbnail")
	}

	// IDs are generated up front so the event metadata can reference them.
	var thumbnailID, sdoID string
	var err error
	if thumbnailData != nil {
		if thumbnailID, err = generate24HexID(); err != nil {
			return nil, fmt.Errorf("generating thumbnailId: %w", err)
		}
	}
	var thumbs []detectedThumbnail
	var plate *licensePlateMeta
	if eventType == EventTypeSmartDetect {
		sdoID = newUUID()
		thumbs = []detectedThumbnail{newDetectedThumbnail(detectType, sdoID, thumbnailID, score, timestamp, id)}
		if id.LicensePlate != "" {
			plate = &licensePlateMeta{Name: id.LicensePlate, ConfidenceLevel: score}
		}
	}
	metadata, err := newEventMetadata(thumbs, plate)
	if err != nil {
		return nil, fmt.Errorf("building metadata: %w", err)
	}

	tx, err := d.conn.Begin()
	if err != nil {
		return nil, fmt.Errorf("beginning transaction: %w", err)
	}
	defer tx.Rollback()

	_, err = tx.Exec(`INSERT INTO events (id, type, start, "end", "cameraId", score, "smartDetectTypes",
		metadata, locked, "createdAt", "updatedAt")
		VALUES ($1, $2, $3, $4, $5, $6, $7::json,
		$8::json, false, $9, $10)`,
		eventID, eventType, start, end, cameraID, score, smartDetectTypes,
		metadata, now, now)
	if err != nil {
		return nil, fmt.Errorf("inserting event: %w", err)
	}

	if thumbnailData != nil {
		if err := insertThumbnail(tx, thumbnailID, eventID, cameraID, thumbnailData, timestamp, now); err != nil {
			return nil, err
		}
	}

	result := &EventStartResult{EventID: eventID}
	if eventType == EventTypeSmartDetect {
		if err := insertSmartDetectObject(tx, sdoID, eventID, cameraID, detectType, thumbnailID, timestamp, score, now); err != nil {
			return nil, err
		}
		result.SmartDetectObjectID = sdoID
	}

	result.labelOutcome = refreshLabelsInSavepoint(tx, eventID)

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("committing transaction: %w", err)
	}
	return result, nil
}

const insertThumbnailSQL = `INSERT INTO thumbnails (id, "eventId", "cameraId", "createdAt", "updatedAt", content,
	"isFullfov", "timestamp", width, height)
	VALUES ($1, $2, $3, $4, $5, $6, true, $7, $8, $9)`

// thumbnailArgs returns the arguments for insertThumbnailSQL. Width and height come from
// the JPEG header, timestamp is the detection time, like native full-FOV thumbnails.
func thumbnailArgs(thumbnailID, eventID, cameraID string, data []byte, timestamp int64, now string) []any {
	w, h := jpegDimensions(data)
	return []any{thumbnailID, eventID, cameraID, now, now, data, timestamp, w, h}
}

// insertThumbnail stores a JPEG. thumbnailID must be 24 hex chars: Protect routes those
// to the local thumbnails table.
func insertThumbnail(tx *sql.Tx, thumbnailID, eventID, cameraID string, data []byte, timestamp int64, now string) error {
	if _, err := tx.Exec(insertThumbnailSQL, thumbnailArgs(thumbnailID, eventID, cameraID, data, timestamp, now)...); err != nil {
		return fmt.Errorf("inserting thumbnail: %w", err)
	}
	return nil
}

func insertSmartDetectObject(tx *sql.Tx, sdoID, eventID, cameraID, detectType, thumbnailID string, detectedAt int64, score int, now string) error {
	attributes := fmt.Sprintf(`{"confidence": %d}`, score)
	_, err := tx.Exec(`INSERT INTO "smartDetectObjects" (id, "eventId", "thumbnailId", "cameraId",
		type, attributes, "detectedAt", metadata, "createdAt", "updatedAt")
		VALUES ($1, $2, $3, $4, $5, $6::json, $7, '{}'::json, $8, $9)`,
		sdoID, eventID, thumbnailID, cameraID, detectType, attributes,
		detectedAt, now, now)
	if err != nil {
		return fmt.Errorf("inserting smartDetectObject: %w", err)
	}
	return nil
}

// ErrEventNotAttachable is returned when the event does not exist, was not created by
// thirdeye, or is not a smartDetectZone event.
var ErrEventNotAttachable = errors.New("event not found or not a thirdeye smartDetectZone event")

// mergeSmartDetectTypes appends detectType to a JSON array of types if missing.
// Returns the new JSON and whether it changed.
func mergeSmartDetectTypes(current string, detectType string) (string, bool, error) {
	var types []string
	if current != "" && current != "null" {
		if err := json.Unmarshal([]byte(current), &types); err != nil {
			return "", false, fmt.Errorf("parsing smartDetectTypes %q: %w", current, err)
		}
	}
	for _, t := range types {
		if t == detectType {
			out, _ := json.Marshal(types)
			return string(out), false, nil
		}
	}
	types = append(types, detectType)
	out, err := json.Marshal(types)
	if err != nil {
		return "", false, err
	}
	return string(out), true, nil
}

// AttachResult is returned by AttachType.
type AttachResult struct {
	SmartDetectObjectID string
	labelOutcome
}

// AttachType adds a smart detect type to an existing thirdeye smartDetectZone event:
// appends to events.smartDetectTypes and metadata.detectedThumbnails, raises events.score
// if higher, inserts a smartDetectObject (with its own thumbnail if given, otherwise
// reusing the event's) and refreshes the event's "detectionLabels" row.
// Idempotent: attaching a type the event already has returns the existing SDO id.
func (d *DB) AttachType(eventID, detectType string, timestamp int64, score int, thumbnailData []byte, id identity) (*AttachResult, error) {
	now := time.Now().UTC().Format(time.RFC3339)

	tx, err := d.conn.Begin()
	if err != nil {
		return nil, fmt.Errorf("beginning transaction: %w", err)
	}
	defer tx.Rollback()

	var cameraID, eventType string
	var types, metadata sql.NullString
	var curScore sql.NullInt64
	err = tx.QueryRow(`SELECT "cameraId", type, "smartDetectTypes"::text, metadata::text, score
		FROM events
		WHERE id = $1 AND metadata::jsonb->>'source' = 'thirdeye'
		FOR UPDATE`, eventID).Scan(&cameraID, &eventType, &types, &metadata, &curScore)
	if err == sql.ErrNoRows {
		return nil, ErrEventNotAttachable
	}
	if err != nil {
		return nil, fmt.Errorf("loading event: %w", err)
	}
	if eventType != EventTypeSmartDetect {
		return nil, ErrEventNotAttachable
	}

	merged, changed, err := mergeSmartDetectTypes(types.String, detectType)
	if err != nil {
		return nil, err
	}
	if !changed {
		var existing string
		err = tx.QueryRow(`SELECT id FROM "smartDetectObjects" WHERE "eventId" = $1 AND type = $2 LIMIT 1`,
			eventID, detectType).Scan(&existing)
		if err == nil {
			return &AttachResult{SmartDetectObjectID: existing}, tx.Commit()
		}
		if err != sql.ErrNoRows {
			return nil, fmt.Errorf("loading smartDetectObject: %w", err)
		}
	}

	newScore := score
	if curScore.Valid && int(curScore.Int64) > newScore {
		newScore = int(curScore.Int64)
	}

	var thumbnailID string
	if thumbnailData != nil {
		if thumbnailID, err = generate24HexID(); err != nil {
			return nil, fmt.Errorf("generating thumbnailId: %w", err)
		}
		if err := insertThumbnail(tx, thumbnailID, eventID, cameraID, thumbnailData, timestamp, now); err != nil {
			return nil, err
		}
	} else {
		err = tx.QueryRow(`SELECT "thumbnailId" FROM "smartDetectObjects" WHERE "eventId" = $1
			ORDER BY "detectedAt" LIMIT 1`, eventID).Scan(&thumbnailID)
		if err != nil {
			return nil, fmt.Errorf("no thumbnail given and none to reuse: %w", err)
		}
	}

	sdoID := newUUID()
	if err := insertSmartDetectObject(tx, sdoID, eventID, cameraID, detectType, thumbnailID, timestamp, score, now); err != nil {
		return nil, err
	}

	var plate *licensePlateMeta
	if id.LicensePlate != "" {
		plate = &licensePlateMeta{Name: id.LicensePlate, ConfidenceLevel: score}
	}
	newMeta, err := mergeMetadata(metadata.String,
		[]detectedThumbnail{newDetectedThumbnail(detectType, sdoID, thumbnailID, score, timestamp, id)}, plate)
	if err != nil {
		return nil, err
	}
	if _, err = tx.Exec(`UPDATE events SET "smartDetectTypes" = $1::json, score = $2, metadata = $3::json, "updatedAt" = $4
		WHERE id = $5`,
		merged, newScore, newMeta, now, eventID); err != nil {
		return nil, fmt.Errorf("updating event: %w", err)
	}

	res := &AttachResult{SmartDetectObjectID: sdoID}
	res.labelOutcome = refreshLabelsInSavepoint(tx, eventID)

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("committing transaction: %w", err)
	}
	return res, nil
}

// UpdateEventEnd sets the end timestamp on an event and refreshes its "detectionLabels" row.
func (d *DB) UpdateEventEnd(eventID string, timestamp int64, postBufferMs int64) (labelOutcome, error) {
	adjustedEnd := timestamp + postBufferMs
	now := time.Now().UTC().Format(time.RFC3339)

	tx, err := d.conn.Begin()
	if err != nil {
		return labelOutcome{}, fmt.Errorf("beginning transaction: %w", err)
	}
	defer tx.Rollback()

	result, err := tx.Exec(`UPDATE events SET "end" = $1, "updatedAt" = $2 WHERE id = $3`,
		adjustedEnd, now, eventID)
	if err != nil {
		return labelOutcome{}, fmt.Errorf("updating event end: %w", err)
	}

	rows, err := result.RowsAffected()
	if err != nil {
		return labelOutcome{}, fmt.Errorf("checking rows affected: %w", err)
	}
	if rows == 0 {
		return labelOutcome{}, fmt.Errorf("event not found: %s", eventID)
	}

	lo := refreshLabelsInSavepoint(tx, eventID)
	if err := tx.Commit(); err != nil {
		return labelOutcome{}, fmt.Errorf("committing transaction: %w", err)
	}
	return lo, nil
}

type Camera struct {
	ID                   string `json:"id"`
	MAC                  string `json:"mac"`
	Host                 string `json:"host"`
	ThirdPartyCameraInfo string `json:"thirdPartyCameraInfo,omitempty"`
}

// ListCameras returns all adopted third-party cameras.
func (d *DB) ListCameras() ([]Camera, error) {
	rows, err := d.conn.Query(`SELECT id, mac, host, "thirdPartyCameraInfo"
		FROM cameras
		WHERE "isThirdPartyCamera" = true AND "isAdopted" = true AND host IS NOT NULL`)
	if err != nil {
		return nil, fmt.Errorf("querying cameras: %w", err)
	}
	defer rows.Close()

	var cameras []Camera
	for rows.Next() {
		var c Camera
		var tpInfo sql.NullString
		if err := rows.Scan(&c.ID, &c.MAC, &c.Host, &tpInfo); err != nil {
			return nil, fmt.Errorf("scanning camera: %w", err)
		}
		if tpInfo.Valid {
			c.ThirdPartyCameraInfo = tpInfo.String
		}
		cameras = append(cameras, c)
	}
	return cameras, rows.Err()
}

// CameraExists checks if a camera ID exists in the adopted third-party cameras.
func (d *DB) CameraExists(id string) (bool, error) {
	var exists bool
	err := d.conn.QueryRow(`SELECT EXISTS(
		SELECT 1 FROM cameras WHERE id = $1 AND "isThirdPartyCamera" = true AND "isAdopted" = true
	)`, id).Scan(&exists)
	return exists, err
}

// EnableSmartDetect patches featureFlags and smartDetectSettings on all adopted third-party cameras
// so Protect UI shows smart detection filters for all supported visual types.
func (d *DB) EnableSmartDetect() (int64, error) {
	result, err := d.conn.Exec(`UPDATE cameras
		SET "featureFlags" = jsonb_set(
			COALESCE("featureFlags"::jsonb, '{}'::jsonb),
			'{smartDetectTypes}',
			'["person","vehicle","animal","package","licensePlate","face"]'::jsonb
		),
		"smartDetectSettings" = jsonb_set(
			COALESCE("smartDetectSettings"::jsonb, '{}'::jsonb),
			'{objectTypes}',
			'["person","vehicle","animal","package","licensePlate","face"]'::jsonb
		),
		"updatedAt" = $1
		WHERE "isThirdPartyCamera" = true AND "isAdopted" = true AND host IS NOT NULL`,
		time.Now().UTC().Format(time.RFC3339))
	if err != nil {
		return 0, fmt.Errorf("enabling smart detect: %w", err)
	}
	return result.RowsAffected()
}

func newUUID() string {
	b := make([]byte, 16)
	rand.Read(b)
	b[6] = (b[6] & 0x0f) | 0x40 // v4
	b[8] = (b[8] & 0x3f) | 0x80 // variant
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}
