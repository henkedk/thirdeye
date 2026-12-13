//go:build integration

// Integration tests against a real PostgreSQL with a minimal Protect-like schema.
//
//	docker run -d --name te-pg -e POSTGRES_HOST_AUTH_METHOD=trust -p 55432:5432 postgres:16-alpine
//	THIRDEYE_TEST_DSN="host=127.0.0.1 port=55432 user=postgres dbname=postgres sslmode=disable" \
//	  go test -tags integration -run Integration -v ./...
//
// The schema is a reduced copy of the Protect 5.3 tables the injector touches; it is
// recreated on every run, so never point this at a real Protect database.
package main

import (
	"database/sql"
	"encoding/json"
	"os"
	"sort"
	"testing"
	"time"

	"github.com/lib/pq"
)

const integrationSchema = `
DROP TABLE IF EXISTS "detectionLabels", labels, thumbnails, "smartDetectObjects", events, cameras;
CREATE TABLE cameras (id varchar PRIMARY KEY, mac varchar, host varchar, "isThirdPartyCamera" boolean,
	"isAdopted" boolean, "thirdPartyCameraInfo" json, "featureFlags" json, "smartDetectSettings" json, "updatedAt" timestamptz);
CREATE TABLE events (id varchar PRIMARY KEY, type varchar NOT NULL, start bigint NOT NULL, "end" bigint,
	"cameraId" varchar, score int, "smartDetectTypes" json, metadata json, locked boolean,
	"createdAt" timestamptz NOT NULL, "updatedAt" timestamptz NOT NULL);
CREATE TABLE "smartDetectObjects" (id varchar PRIMARY KEY, "eventId" varchar, "thumbnailId" varchar,
	"cameraId" varchar, type varchar, attributes json, "detectedAt" bigint, metadata json,
	"createdAt" timestamptz NOT NULL, "updatedAt" timestamptz NOT NULL);
CREATE TABLE thumbnails (id varchar(24) PRIMARY KEY, "eventId" varchar, "cameraId" varchar, content bytea,
	"isFullfov" boolean NOT NULL DEFAULT false, "timestamp" bigint, width int, height int,
	"createdAt" timestamptz NOT NULL, "updatedAt" timestamptz NOT NULL);
CREATE TABLE labels (id varchar(24) PRIMARY KEY, lid serial UNIQUE, name varchar NOT NULL UNIQUE,
	"lastSeen" bigint, "createdAt" timestamptz NOT NULL, "updatedAt" timestamptz NOT NULL);
CREATE TABLE "detectionLabels" (id varchar(24) PRIMARY KEY, "eventId" varchar NOT NULL UNIQUE,
	labels int[] NOT NULL, "flattenIdentities" varchar(255),
	"createdAt" timestamptz NOT NULL, "updatedAt" timestamptz NOT NULL);
INSERT INTO cameras VALUES ('672e862e0133bb03e40003f1', 'aa', '10.0.0.2', true, true, NULL, '{}', '{}', NOW());
-- pre-seeded like the manual setup on the UDM
INSERT INTO labels (id, name, "lastSeen", "createdAt", "updatedAt") VALUES
	('000000000000000000000001', 'camera:672e862e0133bb03e40003f1', 0, NOW(), NOW()),
	('000000000000000000000002', 'eventType:smartDetectZone', 0, NOW(), NOW()),
	('000000000000000000000003', 'smartDetectType:person', 0, NOW(), NOW());
`

func integrationDB(t *testing.T) *DB {
	t.Helper()
	dsn := os.Getenv("THIRDEYE_TEST_DSN")
	if dsn == "" {
		t.Skip("THIRDEYE_TEST_DSN not set")
	}
	conn, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	if _, err := conn.Exec(integrationSchema); err != nil {
		t.Fatalf("creating schema: %v", err)
	}
	if err := ValidateSchema(conn); err != nil {
		t.Fatalf("ValidateSchema: %v", err)
	}
	return &DB{conn: conn}
}

// labelNamesFor returns the sorted label names and flattenIdentities of an event.
func labelNamesFor(t *testing.T, d *DB, eventID string) ([]string, string) {
	t.Helper()
	var lids pq.Int64Array
	var flat sql.NullString
	if err := d.conn.QueryRow(`SELECT labels, "flattenIdentities" FROM "detectionLabels" WHERE "eventId" = $1`,
		eventID).Scan(&lids, &flat); err != nil {
		t.Fatalf("detectionLabels for %s: %v", eventID, err)
	}
	var names []string
	rows, err := d.conn.Query(`SELECT name FROM labels WHERE lid = ANY($1)`, lids)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var n string
		rows.Scan(&n)
		names = append(names, n)
	}
	if len(names) != len(lids) {
		t.Fatalf("lids %v resolve to %v", lids, names)
	}
	sort.Strings(names)
	return names, flat.String
}

func eq(t *testing.T, what string, got, want any) {
	t.Helper()
	gb, _ := json.Marshal(got)
	wb, _ := json.Marshal(want)
	if string(gb) != string(wb) {
		t.Errorf("%s = %s, want %s", what, gb, wb)
	}
}

func TestIntegrationSmartDetectLifecycle(t *testing.T) {
	d := integrationDB(t)
	cam := "672e862e0133bb03e40003f1"
	ts := time.Now().UnixMilli()
	jpg := testJPEG(t, 640, 480)

	res, err := d.InsertTypedEvent(EventTypeSmartDetect, cam, "person", ts, 85, jpg, 2000, 2000, identity{})
	if err != nil {
		t.Fatal(err)
	}
	if res.LabelErr != nil || len(res.NewLabels) != 0 {
		t.Fatalf("labels: err=%v new=%v (all names were pre-seeded)", res.LabelErr, res.NewLabels)
	}
	names, flat := labelNamesFor(t, d, res.EventID)
	eq(t, "labels", names, []string{"camera:" + cam, "eventType:smartDetectZone", "smartDetectType:person"})
	eq(t, "flattenIdentities", flat, "")

	// metadata.detectedThumbnails
	var metaJSON, sdoThumb string
	d.conn.QueryRow(`SELECT metadata::text FROM events WHERE id=$1`, res.EventID).Scan(&metaJSON)
	d.conn.QueryRow(`SELECT "thumbnailId" FROM "smartDetectObjects" WHERE id=$1`, res.SmartDetectObjectID).Scan(&sdoThumb)
	meta, _ := parseMetadata(metaJSON)
	thumbs, _ := metadataThumbnails(meta)
	if len(thumbs) != 1 || thumbs[0].ObjectID != res.SmartDetectObjectID || thumbs[0].CroppedID != sdoThumb ||
		thumbs[0].ClockBestWall != ts || thumbs[0].Confidence != 85 || thumbs[0].Type != "person" {
		t.Errorf("detectedThumbnails = %+v (sdo %s thumb %s)", thumbs, res.SmartDetectObjectID, sdoThumb)
	}
	eq(t, "metadata.source", string(meta["source"]), `"thirdeye"`)

	// thumbnails row
	var full bool
	var tts int64
	var w, h int
	d.conn.QueryRow(`SELECT "isFullfov", "timestamp", width, height FROM thumbnails WHERE id=$1`, sdoThumb).Scan(&full, &tts, &w, &h)
	if !full || tts != ts || w != 640 || h != 480 {
		t.Errorf("thumbnail isFullfov=%v timestamp=%d %dx%d", full, tts, w, h)
	}

	// attach a second type with a plate → new label name gets created
	att, err := d.AttachType(res.EventID, "vehicle", ts+500, 90, nil, identity{LicensePlate: "B-AB 123"})
	if err != nil {
		t.Fatal(err)
	}
	eq(t, "new labels", att.NewLabels, []string{"smartDetectType:vehicle"})
	names, flat = labelNamesFor(t, d, res.EventID)
	eq(t, "labels after attach", names, []string{"camera:" + cam, "eventType:smartDetectZone",
		"smartDetectType:person", "smartDetectType:vehicle"})
	eq(t, "flattenIdentities after attach", flat, "B-AB 123")
	d.conn.QueryRow(`SELECT metadata::text FROM events WHERE id=$1`, res.EventID).Scan(&metaJSON)
	meta, _ = parseMetadata(metaJSON)
	thumbs, _ = metadataThumbnails(meta)
	if len(thumbs) != 2 || thumbs[1].Name != "B-AB 123" || thumbs[1].CroppedID != sdoThumb {
		t.Errorf("detectedThumbnails after attach = %+v", thumbs)
	}
	if lp := metadataLicensePlate(meta); lp == nil || lp.Name != "B-AB 123" {
		t.Errorf("metadata.licensePlate = %v", lp)
	}

	// idempotent attach
	att2, err := d.AttachType(res.EventID, "vehicle", ts+600, 90, nil, identity{})
	if err != nil || att2.SmartDetectObjectID != att.SmartDetectObjectID {
		t.Errorf("re-attach: %v %v", att2, err)
	}

	// end: row is upserted (same row, updatedAt bumped), not duplicated
	var rowID1, rowID2 string
	var upd1, upd2 time.Time
	d.conn.QueryRow(`SELECT id, "updatedAt" FROM "detectionLabels" WHERE "eventId"=$1`, res.EventID).Scan(&rowID1, &upd1)
	time.Sleep(10 * time.Millisecond)
	lo, err := d.UpdateEventEnd(res.EventID, ts+5000, 2000)
	if err != nil || lo.LabelErr != nil {
		t.Fatalf("end: %v %v", err, lo.LabelErr)
	}
	d.conn.QueryRow(`SELECT id, "updatedAt" FROM "detectionLabels" WHERE "eventId"=$1`, res.EventID).Scan(&rowID2, &upd2)
	if rowID1 != rowID2 || !upd2.After(upd1) {
		t.Errorf("upsert: id %s→%s updatedAt %v→%v", rowID1, rowID2, upd1, upd2)
	}
	var n int
	d.conn.QueryRow(`SELECT count(*) FROM "detectionLabels"`).Scan(&n)
	eq(t, "detectionLabels rows", n, 1)
}

func TestIntegrationMotionRingAndFace(t *testing.T) {
	d := integrationDB(t)
	cam := "672e862e0133bb03e40003f1"
	ts := time.Now().UnixMilli()

	m, err := d.InsertTypedEvent(EventTypeMotion, cam, "", ts, 50, testJPEG(t, 320, 240), 2000, 2000, identity{})
	if err != nil {
		t.Fatal(err)
	}
	eq(t, "motion new labels", m.NewLabels, []string{"eventType:motion"})
	names, _ := labelNamesFor(t, d, m.EventID)
	eq(t, "motion labels", names, []string{"camera:" + cam, "eventType:motion"})
	var metaJSON string
	d.conn.QueryRow(`SELECT metadata::text FROM events WHERE id=$1`, m.EventID).Scan(&metaJSON)
	eq(t, "motion metadata", metaJSON, `{"source":"thirdeye","version":"`+Version+`"}`)

	r, err := d.InsertTypedEvent(EventTypeRing, cam, "", ts, 100, nil, 2000, 2000, identity{})
	if err != nil {
		t.Fatal(err)
	}
	names, _ = labelNamesFor(t, d, r.EventID)
	eq(t, "ring labels", names, []string{"camera:" + cam, "eventType:ring"})

	f, err := d.InsertTypedEvent(EventTypeSmartDetect, cam, "face", ts, 77, testJPEG(t, 64, 64), 2000, 2000,
		identity{FaceName: "Alice"})
	if err != nil {
		t.Fatal(err)
	}
	names, flat := labelNamesFor(t, d, f.EventID)
	eq(t, "face labels", names, []string{"camera:" + cam, "eventType:smartDetectZone", "smartDetectType:face"})
	eq(t, "face flattenIdentities", flat, "Alice")
}

// A broken labels setup must not lose the event (savepoint rollback).
func TestIntegrationLabelFailureKeepsEvent(t *testing.T) {
	d := integrationDB(t)
	if _, err := d.conn.Exec(`DROP TABLE "detectionLabels"`); err != nil {
		t.Fatal(err)
	}
	res, err := d.InsertTypedEvent(EventTypeSmartDetect, "672e862e0133bb03e40003f1", "animal",
		time.Now().UnixMilli(), 80, testJPEG(t, 32, 32), 2000, 2000, identity{})
	if err != nil {
		t.Fatalf("event write failed: %v", err)
	}
	if res.LabelErr == nil {
		t.Fatal("expected LabelErr")
	}
	var n int
	d.conn.QueryRow(`SELECT count(*) FROM events WHERE id=$1`, res.EventID).Scan(&n)
	eq(t, "event committed", n, 1)
	// the label created inside the rolled-back savepoint must be gone too
	d.conn.QueryRow(`SELECT count(*) FROM labels WHERE name='smartDetectType:animal'`).Scan(&n)
	eq(t, "rolled back label", n, 0)
}
