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
}

// InsertEvent creates an event, smartDetectObject, and thumbnail in a single transaction.
// Kept for the original smartDetectZone code path.
func (d *DB) InsertEvent(cameraID, detectType string, timestamp int64, score int, thumbnailData []byte, preBufferMs, postBufferMs int64) (*EventStartResult, error) {
	return d.InsertTypedEvent(EventTypeSmartDetect, cameraID, detectType, timestamp, score, thumbnailData, preBufferMs, postBufferMs)
}

// InsertTypedEvent creates an event of the given Protect type in one transaction:
//
//   - smartDetectZone: event + smartDetectObject + thumbnail (thumbnail required)
//   - motion:          event (smartDetectTypes []) + optional thumbnail, buffered start
//   - ring:            instantaneous event (end = start) + optional thumbnail, no buffers
func (d *DB) InsertTypedEvent(eventType, cameraID, detectType string, timestamp int64, score int, thumbnailData []byte, preBufferMs, postBufferMs int64) (*EventStartResult, error) {
	eventID := newUUID()
	now := time.Now().UTC().Format(time.RFC3339)
	metadata := fmt.Sprintf(`{"source": "thirdeye", "version": "%s"}`, Version)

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

	var thumbnailID string
	if thumbnailData != nil {
		if thumbnailID, err = insertThumbnail(tx, eventID, cameraID, thumbnailData, now); err != nil {
			return nil, err
		}
	}

	result := &EventStartResult{EventID: eventID}
	if eventType == EventTypeSmartDetect {
		if thumbnailID == "" {
			return nil, fmt.Errorf("smartDetectZone events require a thumbnail")
		}
		sdoID, err := insertSmartDetectObject(tx, eventID, cameraID, detectType, thumbnailID, timestamp, score, now)
		if err != nil {
			return nil, err
		}
		result.SmartDetectObjectID = sdoID
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("committing transaction: %w", err)
	}
	return result, nil
}

func insertThumbnail(tx *sql.Tx, eventID, cameraID string, data []byte, now string) (string, error) {
	// 24-char hex id: Protect routes these to the local thumbnails table.
	thumbnailID, err := generate24HexID()
	if err != nil {
		return "", fmt.Errorf("generating thumbnailId: %w", err)
	}
	// "updatedAt" matches the deployed 1.0.0 binary (that column was added there but never committed).
	_, err = tx.Exec(`INSERT INTO thumbnails (id, "eventId", "cameraId", "createdAt", "updatedAt", content)
		VALUES ($1, $2, $3, $4, $5, $6)`,
		thumbnailID, eventID, cameraID, now, now, data)
	if err != nil {
		return "", fmt.Errorf("inserting thumbnail: %w", err)
	}
	return thumbnailID, nil
}

func insertSmartDetectObject(tx *sql.Tx, eventID, cameraID, detectType, thumbnailID string, detectedAt int64, score int, now string) (string, error) {
	sdoID := newUUID()
	attributes := fmt.Sprintf(`{"confidence": %d}`, score)
	_, err := tx.Exec(`INSERT INTO "smartDetectObjects" (id, "eventId", "thumbnailId", "cameraId",
		type, attributes, "detectedAt", metadata, "createdAt", "updatedAt")
		VALUES ($1, $2, $3, $4, $5, $6::json, $7, '{}'::json, $8, $9)`,
		sdoID, eventID, thumbnailID, cameraID, detectType, attributes,
		detectedAt, now, now)
	if err != nil {
		return "", fmt.Errorf("inserting smartDetectObject: %w", err)
	}
	return sdoID, nil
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

// AttachType adds a smart detect type to an existing thirdeye smartDetectZone event:
// appends to events.smartDetectTypes, raises events.score if higher, and inserts a
// smartDetectObject (with its own thumbnail if given, otherwise reusing the event's).
// Idempotent: attaching a type the event already has returns the existing SDO id.
func (d *DB) AttachType(eventID, detectType string, timestamp int64, score int, thumbnailData []byte) (string, error) {
	now := time.Now().UTC().Format(time.RFC3339)

	tx, err := d.conn.Begin()
	if err != nil {
		return "", fmt.Errorf("beginning transaction: %w", err)
	}
	defer tx.Rollback()

	var cameraID, eventType string
	var types sql.NullString
	var curScore sql.NullInt64
	err = tx.QueryRow(`SELECT "cameraId", type, "smartDetectTypes"::text, score
		FROM events
		WHERE id = $1 AND metadata::jsonb->>'source' = 'thirdeye'
		FOR UPDATE`, eventID).Scan(&cameraID, &eventType, &types, &curScore)
	if err == sql.ErrNoRows {
		return "", ErrEventNotAttachable
	}
	if err != nil {
		return "", fmt.Errorf("loading event: %w", err)
	}
	if eventType != EventTypeSmartDetect {
		return "", ErrEventNotAttachable
	}

	merged, changed, err := mergeSmartDetectTypes(types.String, detectType)
	if err != nil {
		return "", err
	}
	if !changed {
		var existing string
		err = tx.QueryRow(`SELECT id FROM "smartDetectObjects" WHERE "eventId" = $1 AND type = $2 LIMIT 1`,
			eventID, detectType).Scan(&existing)
		if err == nil {
			return existing, tx.Commit()
		}
		if err != sql.ErrNoRows {
			return "", fmt.Errorf("loading smartDetectObject: %w", err)
		}
	}

	newScore := score
	if curScore.Valid && int(curScore.Int64) > newScore {
		newScore = int(curScore.Int64)
	}
	if _, err = tx.Exec(`UPDATE events SET "smartDetectTypes" = $1::json, score = $2, "updatedAt" = $3 WHERE id = $4`,
		merged, newScore, now, eventID); err != nil {
		return "", fmt.Errorf("updating event types: %w", err)
	}

	var thumbnailID string
	if thumbnailData != nil {
		if thumbnailID, err = insertThumbnail(tx, eventID, cameraID, thumbnailData, now); err != nil {
			return "", err
		}
	} else {
		err = tx.QueryRow(`SELECT "thumbnailId" FROM "smartDetectObjects" WHERE "eventId" = $1
			ORDER BY "detectedAt" LIMIT 1`, eventID).Scan(&thumbnailID)
		if err != nil {
			return "", fmt.Errorf("no thumbnail given and none to reuse: %w", err)
		}
	}

	sdoID, err := insertSmartDetectObject(tx, eventID, cameraID, detectType, thumbnailID, timestamp, score, now)
	if err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("committing transaction: %w", err)
	}
	return sdoID, nil
}

// UpdateEventEnd sets the end timestamp on an event.
func (d *DB) UpdateEventEnd(eventID string, timestamp int64, postBufferMs int64) error {
	adjustedEnd := timestamp + postBufferMs
	now := time.Now().UTC().Format(time.RFC3339)

	result, err := d.conn.Exec(`UPDATE events SET "end" = $1, "updatedAt" = $2 WHERE id = $3`,
		adjustedEnd, now, eventID)
	if err != nil {
		return fmt.Errorf("updating event end: %w", err)
	}

	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("checking rows affected: %w", err)
	}
	if rows == 0 {
		return fmt.Errorf("event not found: %s", eventID)
	}
	return nil
}

type Camera struct {
	ID                  string `json:"id"`
	MAC                 string `json:"mac"`
	Host                string `json:"host"`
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
