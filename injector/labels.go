package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"image"
	_ "image/jpeg" // registers the JPEG decoder for image.DecodeConfig
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lib/pq"
)

// Protect's Search (GET /api/detection-search) only returns events that have a row in
// "detectionLabels". Native Protect builds that row in refreshDetectionLabels() from the
// event; this file mirrors that so thirdeye events are searchable too.
//
//   labels:            int[] of labels.lid for the names below
//   flattenIdentities: plate / face text (trigram matched), <= 255 chars
//
// Label names (labels.name):
//   camera:<cameraId>
//   eventType:<event.type>                       smartDetectZone, motion, ring, ...
//   smartDetectType:<t>                          each metadata.detectedThumbnails[].type
//   color:<val>, vehicleType:<val>               from detectedThumbnails[].attributes

// flattenIdentitiesMaxLen is the varchar limit of "detectionLabels"."flattenIdentities".
const flattenIdentitiesMaxLen = 255

// detectedThumbnail is one entry of the native events.metadata.detectedThumbnails array.
type detectedThumbnail struct {
	Type          string                     `json:"type"`
	ObjectID      string                     `json:"objectId"`
	Confidence    int                        `json:"confidence"`
	ClockBestWall int64                      `json:"clockBestWall"`
	CroppedID     string                     `json:"croppedId"`
	Attributes    map[string]json.RawMessage `json:"attributes"`
	Name          string                     `json:"name,omitempty"`  // license plate text
	Group         *thumbnailGroup            `json:"group,omitempty"` // face match
}

type thumbnailGroup struct {
	MatchedName string `json:"matchedName"`
}

// licensePlateMeta is events.metadata.licensePlate.
type licensePlateMeta struct {
	Name            string `json:"name"`
	ConfidenceLevel int    `json:"confidenceLevel"`
}

// identity carries optional recognition results from the bridge.
type identity struct {
	LicensePlate string // plate text
	FaceName     string // matched face name
}

// newDetectedThumbnail builds the native-style entry for one smart detection.
func newDetectedThumbnail(detectType, sdoID, thumbnailID string, score int, detectedAt int64, id identity) detectedThumbnail {
	t := detectedThumbnail{
		Type:          detectType,
		ObjectID:      sdoID,
		Confidence:    score,
		ClockBestWall: detectedAt,
		CroppedID:     thumbnailID,
		Attributes:    map[string]json.RawMessage{},
		Name:          id.LicensePlate,
	}
	if id.FaceName != "" {
		t.Group = &thumbnailGroup{MatchedName: id.FaceName}
	}
	return t
}

// parseMetadata parses events.metadata into a key-preserving map ("" / null → empty).
func parseMetadata(s string) (map[string]json.RawMessage, error) {
	m := map[string]json.RawMessage{}
	if s == "" || s == "null" {
		return m, nil
	}
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		return nil, fmt.Errorf("parsing event metadata: %w", err)
	}
	if m == nil {
		m = map[string]json.RawMessage{}
	}
	return m, nil
}

func metadataThumbnails(m map[string]json.RawMessage) ([]detectedThumbnail, error) {
	raw, ok := m["detectedThumbnails"]
	if !ok || string(raw) == "null" {
		return nil, nil
	}
	var thumbs []detectedThumbnail
	if err := json.Unmarshal(raw, &thumbs); err != nil {
		return nil, fmt.Errorf("parsing metadata.detectedThumbnails: %w", err)
	}
	return thumbs, nil
}

func metadataLicensePlate(m map[string]json.RawMessage) *licensePlateMeta {
	raw, ok := m["licensePlate"]
	if !ok {
		return nil
	}
	var lp licensePlateMeta
	if json.Unmarshal(raw, &lp) != nil || lp.Name == "" {
		return nil
	}
	return &lp
}

// newEventMetadata returns the metadata JSON for a freshly created thirdeye event.
func newEventMetadata(thumbs []detectedThumbnail, plate *licensePlateMeta) (string, error) {
	base := fmt.Sprintf(`{"source":"thirdeye","version":%q}`, Version)
	return mergeMetadata(base, thumbs, plate)
}

// mergeMetadata adds detected thumbnails (replacing entries with the same objectId) and
// an optional licensePlate to existing metadata JSON. All other keys (source, version,
// anything Protect added) are kept as they are.
func mergeMetadata(current string, add []detectedThumbnail, plate *licensePlateMeta) (string, error) {
	m, err := parseMetadata(current)
	if err != nil {
		return "", err
	}
	if len(add) > 0 {
		thumbs, err := metadataThumbnails(m)
		if err != nil {
			return "", err
		}
		for _, a := range add {
			if a.Attributes == nil {
				a.Attributes = map[string]json.RawMessage{}
			}
			replaced := false
			for i := range thumbs {
				if a.ObjectID != "" && thumbs[i].ObjectID == a.ObjectID {
					thumbs[i] = a
					replaced = true
					break
				}
			}
			if !replaced {
				thumbs = append(thumbs, a)
			}
		}
		raw, err := json.Marshal(thumbs)
		if err != nil {
			return "", err
		}
		m["detectedThumbnails"] = raw
	}
	if plate != nil && plate.Name != "" {
		raw, err := json.Marshal(plate)
		if err != nil {
			return "", err
		}
		m["licensePlate"] = raw
	}
	out, err := json.Marshal(m)
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// attributeValue extracts a label value from a thumbnail attribute, which native Protect
// stores either as {"val": "...", "confidence": n} or as a plain string.
func attributeValue(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var obj struct {
		Val string `json:"val"`
	}
	if json.Unmarshal(raw, &obj) == nil {
		return obj.Val
	}
	return ""
}

// detectionLabelNames returns the label names native Protect would derive for an event,
// in a stable order without duplicates. smartTypes (events.smartDetectTypes) is merged in
// so events written before detectedThumbnails existed still get their type labels.
func detectionLabelNames(cameraID, eventType string, smartTypes []string, thumbs []detectedThumbnail) []string {
	var names []string
	seen := map[string]bool{}
	add := func(n string) {
		if n != "" && !seen[n] {
			seen[n] = true
			names = append(names, n)
		}
	}
	add("camera:" + cameraID)
	add("eventType:" + eventType)
	for _, t := range thumbs {
		if t.Type != "" {
			add("smartDetectType:" + t.Type)
		}
	}
	for _, t := range smartTypes {
		if t != "" {
			add("smartDetectType:" + t)
		}
	}
	for _, t := range thumbs {
		for _, key := range []string{"color", "vehicleType"} {
			if raw, ok := t.Attributes[key]; ok {
				if v := attributeValue(raw); v != "" {
					add(key + ":" + v)
				}
			}
		}
	}
	return names
}

// flattenIdentities joins plate texts and face names (deduplicated, space separated),
// truncated to the column's 255 characters.
func flattenIdentities(thumbs []detectedThumbnail, plate *licensePlateMeta) string {
	var parts []string
	seen := map[string]bool{}
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s != "" && !seen[s] {
			seen[s] = true
			parts = append(parts, s)
		}
	}
	if plate != nil {
		add(plate.Name)
	}
	for _, t := range thumbs {
		add(t.Name)
		if t.Group != nil {
			add(t.Group.MatchedName)
		}
	}
	return truncateRunes(strings.Join(parts, " "), flattenIdentitiesMaxLen)
}

func truncateRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return strings.TrimSpace(string(r[:n]))
}

// jpegDimensions reads width and height from the JPEG header (0, 0 if unreadable).
func jpegDimensions(data []byte) (int, int) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return 0, 0
	}
	return cfg.Width, cfg.Height
}

// --- SQL ---

const selectLabelIDsSQL = `SELECT name, lid FROM labels WHERE name = ANY($1)`

const insertLabelSQL = `INSERT INTO labels (id, name, "lastSeen", "createdAt", "updatedAt")
	VALUES ($1, $2, $3, NOW(), NOW())
	ON CONFLICT (name) DO NOTHING
	RETURNING lid`

const upsertDetectionLabelsSQL = `INSERT INTO "detectionLabels" (id, "eventId", labels, "flattenIdentities", "createdAt", "updatedAt")
	VALUES ($1, $2, $3::int[], $4, NOW(), NOW())
	ON CONFLICT ("eventId") DO UPDATE
	SET labels = EXCLUDED.labels, "flattenIdentities" = EXCLUDED."flattenIdentities", "updatedAt" = NOW()`

const selectEventForLabelsSQL = `SELECT type, "cameraId", COALESCE("smartDetectTypes"::text, '[]'), COALESCE(metadata::text, '{}')
	FROM events
	WHERE id = $1 AND metadata::jsonb->>'source' = 'thirdeye'`

// detectionLabelsArgs returns the arguments for upsertDetectionLabelsSQL.
func detectionLabelsArgs(rowID, eventID string, lids []int64, flatten string) []any {
	return []any{rowID, eventID, pq.Array(lids), flatten}
}

// queryer is the subset of *sql.Tx used here (lets tests stub it if needed).
type queryer interface {
	Exec(query string, args ...any) (sql.Result, error)
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
}

// ensureLabelIDs returns the lid for each name (same order). Names missing from "labels"
// are inserted; those are returned in created, because Protect caches labels in memory
// and must be restarted once before its search knows them.
func ensureLabelIDs(q queryer, names []string) (lids []int64, created []string, err error) {
	byName := make(map[string]int64, len(names))
	rows, err := q.Query(selectLabelIDsSQL, pq.Array(names))
	if err != nil {
		return nil, nil, fmt.Errorf("looking up labels: %w", err)
	}
	for rows.Next() {
		var name string
		var lid int64
		if err := rows.Scan(&name, &lid); err != nil {
			rows.Close()
			return nil, nil, fmt.Errorf("scanning label: %w", err)
		}
		byName[name] = lid
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("iterating labels: %w", err)
	}

	nowMs := time.Now().UnixMilli()
	for _, name := range names {
		if _, ok := byName[name]; ok {
			continue
		}
		id, err := generate24HexID()
		if err != nil {
			return nil, nil, fmt.Errorf("generating label id: %w", err)
		}
		var lid int64
		err = q.QueryRow(insertLabelSQL, id, name, nowMs).Scan(&lid)
		if err == sql.ErrNoRows {
			// Inserted concurrently by someone else; it is committed now, read it.
			err = q.QueryRow(`SELECT lid FROM labels WHERE name = $1`, name).Scan(&lid)
		} else if err == nil {
			created = append(created, name)
		}
		if err != nil {
			return nil, nil, fmt.Errorf("creating label %q: %w", name, err)
		}
		byName[name] = lid
	}

	lids = make([]int64, len(names))
	for i, name := range names {
		lids[i] = byName[name]
	}
	return lids, created, nil
}

// refreshDetectionLabels rebuilds the "detectionLabels" row of a thirdeye event from the
// event row, like Protect's own refreshDetectionLabels(). Non-thirdeye events are left
// alone. Returns label names that had to be created.
func refreshDetectionLabels(q queryer, eventID string) ([]string, error) {
	var eventType, cameraID, typesJSON, metaJSON string
	err := q.QueryRow(selectEventForLabelsSQL, eventID).Scan(&eventType, &cameraID, &typesJSON, &metaJSON)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("loading event for labels: %w", err)
	}

	var smartTypes []string
	if typesJSON != "" && typesJSON != "null" {
		if err := json.Unmarshal([]byte(typesJSON), &smartTypes); err != nil {
			return nil, fmt.Errorf("parsing smartDetectTypes: %w", err)
		}
	}
	meta, err := parseMetadata(metaJSON)
	if err != nil {
		return nil, err
	}
	thumbs, err := metadataThumbnails(meta)
	if err != nil {
		return nil, err
	}

	names := detectionLabelNames(cameraID, eventType, smartTypes, thumbs)
	lids, created, err := ensureLabelIDs(q, names)
	if err != nil {
		return nil, err
	}

	rowID, err := generate24HexID()
	if err != nil {
		return nil, fmt.Errorf("generating detectionLabels id: %w", err)
	}
	flatten := flattenIdentities(thumbs, metadataLicensePlate(meta))
	if _, err := q.Exec(upsertDetectionLabelsSQL, detectionLabelsArgs(rowID, eventID, lids, flatten)...); err != nil {
		return nil, fmt.Errorf("upserting detectionLabels: %w", err)
	}
	return created, nil
}

// labelOutcome reports the search-label side effects of a write. A failure here does
// not fail the event write (it runs inside a savepoint); the handler logs it.
type labelOutcome struct {
	NewLabels []string `json:"-"`
	LabelErr  error    `json:"-"`
}

// refreshLabelsInSavepoint runs refreshDetectionLabels inside a savepoint of tx so that a
// labels problem rolls back only the label writes and the event itself still commits.
func refreshLabelsInSavepoint(tx *sql.Tx, eventID string) labelOutcome {
	if _, err := tx.Exec(`SAVEPOINT thirdeye_labels`); err != nil {
		return labelOutcome{LabelErr: fmt.Errorf("creating savepoint: %w", err)}
	}
	created, err := refreshDetectionLabels(tx, eventID)
	if err != nil {
		if _, rbErr := tx.Exec(`ROLLBACK TO SAVEPOINT thirdeye_labels`); rbErr != nil {
			return labelOutcome{LabelErr: fmt.Errorf("%v; rollback to savepoint: %w", err, rbErr)}
		}
		return labelOutcome{LabelErr: err}
	}
	if _, err := tx.Exec(`RELEASE SAVEPOINT thirdeye_labels`); err != nil {
		return labelOutcome{LabelErr: fmt.Errorf("releasing savepoint: %w", err)}
	}
	return labelOutcome{NewLabels: created}
}
