package main

import (
	"bytes"
	"database/sql/driver"
	"encoding/json"
	"image"
	"image/jpeg"
	"reflect"
	"strings"
	"testing"
)

const testCam = "672e862e0133bb03e40003f1"

func TestDetectionLabelNamesSmartDetect(t *testing.T) {
	thumbs := []detectedThumbnail{
		{Type: "person"},
		{Type: "vehicle", Attributes: map[string]json.RawMessage{
			"color":       json.RawMessage(`{"val":"red","confidence":80}`),
			"vehicleType": json.RawMessage(`"suv"`),
		}},
		{Type: "person"}, // duplicate type
	}
	got := detectionLabelNames(testCam, EventTypeSmartDetect, []string{"person", "animal"}, thumbs)
	want := []string{
		"camera:" + testCam,
		"eventType:smartDetectZone",
		"smartDetectType:person",
		"smartDetectType:vehicle",
		"smartDetectType:animal", // from smartDetectTypes only (pre-1.2 events)
		"color:red",
		"vehicleType:suv",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("labels =\n%v\nwant\n%v", got, want)
	}
}

func TestDetectionLabelNamesMotionAndRing(t *testing.T) {
	for _, et := range []string{EventTypeMotion, EventTypeRing} {
		got := detectionLabelNames(testCam, et, nil, nil)
		want := []string{"camera:" + testCam, "eventType:" + et}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: labels = %v, want %v", et, got, want)
		}
	}
}

func TestNewEventMetadataNativeShape(t *testing.T) {
	th := newDetectedThumbnail("licensePlate", "sdo-1", "aabbccddeeff001122334455", 87, 1765560000000,
		identity{LicensePlate: "B-AB 123", FaceName: "Alice"})
	meta, err := newEventMetadata([]detectedThumbnail{th}, &licensePlateMeta{Name: "B-AB 123", ConfidenceLevel: 87})
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(meta), &m); err != nil {
		t.Fatal(err)
	}
	if m["source"] != "thirdeye" || m["version"] != Version {
		t.Errorf("source/version missing: %s", meta)
	}
	dts := m["detectedThumbnails"].([]any)
	if len(dts) != 1 {
		t.Fatalf("detectedThumbnails = %v", dts)
	}
	d := dts[0].(map[string]any)
	wantFields := map[string]any{
		"type": "licensePlate", "objectId": "sdo-1", "confidence": 87.0,
		"clockBestWall": 1765560000000.0, "croppedId": "aabbccddeeff001122334455",
		"name": "B-AB 123",
	}
	for k, v := range wantFields {
		if d[k] != v {
			t.Errorf("detectedThumbnails[0].%s = %v, want %v", k, d[k], v)
		}
	}
	if a, ok := d["attributes"].(map[string]any); !ok || len(a) != 0 {
		t.Errorf("attributes = %v, want {}", d["attributes"])
	}
	if g := d["group"].(map[string]any); g["matchedName"] != "Alice" {
		t.Errorf("group = %v", g)
	}
	lp := m["licensePlate"].(map[string]any)
	if lp["name"] != "B-AB 123" || lp["confidenceLevel"] != 87.0 {
		t.Errorf("licensePlate = %v", lp)
	}
}

func TestNewEventMetadataNoThumbnails(t *testing.T) {
	meta, err := newEventMetadata(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(meta, "detectedThumbnails") || strings.Contains(meta, "licensePlate") {
		t.Errorf("motion/ring metadata should have no detections: %s", meta)
	}
	// plain thumbnails must not carry name/group keys
	th := newDetectedThumbnail("person", "s", "c", 85, 1, identity{})
	b, _ := json.Marshal(th)
	if strings.Contains(string(b), `"name"`) || strings.Contains(string(b), `"group"`) {
		t.Errorf("unexpected optional keys: %s", b)
	}
}

func TestMergeMetadataKeepsKeysAndAppends(t *testing.T) {
	current := `{"source":"thirdeye","version":"1.1.0","foo":{"bar":1},
		"detectedThumbnails":[{"type":"person","objectId":"a","confidence":80,"clockBestWall":1,"croppedId":"x","attributes":{}}]}`
	out, err := mergeMetadata(current, []detectedThumbnail{
		newDetectedThumbnail("animal", "b", "y", 70, 2, identity{}),
		newDetectedThumbnail("person", "a", "x", 95, 1, identity{}), // same objectId → replaced
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	m, _ := parseMetadata(out)
	if string(m["version"]) != `"1.1.0"` || string(m["foo"]) != `{"bar":1}` {
		t.Errorf("existing keys not kept: %s", out)
	}
	thumbs, err := metadataThumbnails(m)
	if err != nil {
		t.Fatal(err)
	}
	if len(thumbs) != 2 || thumbs[0].Confidence != 95 || thumbs[1].Type != "animal" {
		t.Errorf("thumbs = %+v", thumbs)
	}
}

func TestMergeMetadataEmptyAndNull(t *testing.T) {
	for _, cur := range []string{"", "null", "{}"} {
		out, err := mergeMetadata(cur, []detectedThumbnail{{Type: "person", ObjectID: "a"}}, nil)
		if err != nil {
			t.Fatalf("%q: %v", cur, err)
		}
		if !strings.Contains(out, `"attributes":{}`) {
			t.Errorf("%q: nil attributes should serialize as {}: %s", cur, out)
		}
	}
	if _, err := mergeMetadata("not json", nil, nil); err == nil {
		t.Error("want error for invalid metadata")
	}
}

func TestFlattenIdentities(t *testing.T) {
	thumbs := []detectedThumbnail{
		{Name: "B-AB 123"},
		{Group: &thumbnailGroup{MatchedName: "Alice"}},
		{Name: "B-AB 123"},
	}
	got := flattenIdentities(thumbs, &licensePlateMeta{Name: "B-AB 123"})
	if got != "B-AB 123 Alice" {
		t.Errorf("flattenIdentities = %q", got)
	}
	if flattenIdentities(nil, nil) != "" {
		t.Error("want empty string without identities")
	}
	long := flattenIdentities([]detectedThumbnail{{Name: strings.Repeat("ä", 300)}}, nil)
	if n := len([]rune(long)); n != flattenIdentitiesMaxLen {
		t.Errorf("truncated length = %d runes, want %d", n, flattenIdentitiesMaxLen)
	}
}

func TestUpsertDetectionLabelsSQL(t *testing.T) {
	q := upsertDetectionLabelsSQL
	for _, frag := range []string{
		`INSERT INTO "detectionLabels" (id, "eventId", labels, "flattenIdentities", "createdAt", "updatedAt")`,
		`$3::int[]`,
		`ON CONFLICT ("eventId") DO UPDATE`,
		`labels = EXCLUDED.labels`,
		`"flattenIdentities" = EXCLUDED."flattenIdentities"`,
		`"updatedAt" = NOW()`,
	} {
		if !strings.Contains(q, frag) {
			t.Errorf("upsert SQL missing %q", frag)
		}
	}
	args := detectionLabelsArgs("0123456789abcdef01234567", "ev", []int64{3, 1, 7}, "B-AB 123")
	if len(args) != 4 || args[0] != "0123456789abcdef01234567" || args[1] != "ev" || args[3] != "B-AB 123" {
		t.Fatalf("args = %v", args)
	}
	v, err := args[2].(driver.Valuer).Value()
	if err != nil || v != "{3,1,7}" {
		t.Errorf("labels arg = %v (%v), want {3,1,7}", v, err)
	}

}

func TestLabelSQL(t *testing.T) {
	if !strings.Contains(insertLabelSQL, `ON CONFLICT (name) DO NOTHING`) || !strings.Contains(insertLabelSQL, `RETURNING lid`) {
		t.Errorf("insertLabelSQL = %s", insertLabelSQL)
	}
	if strings.Contains(insertLabelSQL, "lid,") {
		t.Error("lid must come from the column default, not be inserted")
	}
	if !strings.Contains(selectEventForLabelsSQL, `metadata::jsonb->>'source' = 'thirdeye'`) {
		t.Error("label refresh must only touch thirdeye events")
	}
}

func testJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, image.NewGray(image.Rect(0, 0, w, h)), nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestThumbnailArgs(t *testing.T) {
	data := testJPEG(t, 640, 360)
	args := thumbnailArgs("tid", "ev", testCam, data, 1765560000000, "now")
	want := []any{"tid", "ev", testCam, "now", "now", data, int64(1765560000000), 640, 360}
	if !reflect.DeepEqual(args, want) {
		t.Errorf("args = %v", args[6:])
	}
	if !strings.Contains(insertThumbnailSQL, `"isFullfov", "timestamp", width, height`) ||
		!strings.Contains(insertThumbnailSQL, `true, $7, $8, $9`) {
		t.Errorf("insertThumbnailSQL = %s", insertThumbnailSQL)
	}
}

func TestJPEGDimensions(t *testing.T) {
	if w, h := jpegDimensions(testJPEG(t, 2560, 1440)); w != 2560 || h != 1440 {
		t.Errorf("got %dx%d", w, h)
	}
	if w, h := jpegDimensions([]byte{0xFF, 0xD8, 0xFF, 0x00}); w != 0 || h != 0 {
		t.Errorf("truncated JPEG: got %dx%d, want 0x0", w, h)
	}
}

func TestValidateIdentity(t *testing.T) {
	if err := validateIdentity("", "B-AB 123", "Jürgen"); err != nil {
		t.Errorf("unexpected error: %v", err)
	}
	for _, bad := range []string{strings.Repeat("x", 65), "a\nb", "\xff"} {
		if err := validateIdentity(bad); err == nil {
			t.Errorf("validateIdentity(%q) = nil", bad)
		}
	}
}
