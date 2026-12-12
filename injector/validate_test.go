package main

import (
	"encoding/base64"
	"testing"
	"time"
)

func TestValidateUUIDAccepts24HexAndUUID(t *testing.T) {
	ok := []string{
		"672e862e0133bb03e40003f1",             // Protect camera id (24 hex)
		"3f80d674-db0a-4de9-b16d-4b564975cc5a", // event uuid
	}
	for _, id := range ok {
		if err := validateUUID(id); err != nil {
			t.Errorf("validateUUID(%q) = %v, want nil", id, err)
		}
	}
	bad := []string{"", "672e862e0133bb03e40003f", "672E862E0133BB03E40003F1", "x'; DROP TABLE events;--",
		"3f80d674db0a4de9b16d4b564975cc5a"}
	for _, id := range bad {
		if err := validateUUID(id); err == nil {
			t.Errorf("validateUUID(%q) = nil, want error", id)
		}
	}
}

func TestNormalizeEventType(t *testing.T) {
	cases := map[string]string{"": EventTypeSmartDetect, "smartDetectZone": EventTypeSmartDetect, "motion": "motion", "ring": "ring"}
	for in, want := range cases {
		got, err := normalizeEventType(in)
		if err != nil || got != want {
			t.Errorf("normalizeEventType(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	if _, err := normalizeEventType("smartDetectLine"); err == nil {
		t.Error("expected error for unsupported event type")
	}
}

func TestThumbnailValidation(t *testing.T) {
	jpeg := base64.StdEncoding.EncodeToString([]byte{0xFF, 0xD8, 0xFF, 0xE0})
	if _, err := validateThumbnail(""); err == nil {
		t.Error("required thumbnail: empty must fail")
	}
	if d, err := validateOptionalThumbnail(""); err != nil || d != nil {
		t.Errorf("optional thumbnail empty = %v, %v", d, err)
	}
	if _, err := validateOptionalThumbnail(jpeg); err != nil {
		t.Errorf("optional thumbnail jpeg: %v", err)
	}
	png := base64.StdEncoding.EncodeToString([]byte{0x89, 'P', 'N', 'G'})
	if _, err := validateOptionalThumbnail(png); err == nil {
		t.Error("non-JPEG must fail")
	}
}

func TestValidateTimestamp(t *testing.T) {
	now := time.Now().UnixMilli()
	if err := validateTimestamp(now); err != nil {
		t.Error(err)
	}
	if err := validateTimestamp(now + 120_000); err == nil {
		t.Error("future timestamp accepted")
	}
	if err := validateTimestamp(now - 90_000_000); err == nil {
		t.Error("old timestamp accepted")
	}
}

func TestMergeSmartDetectTypes(t *testing.T) {
	got, changed, err := mergeSmartDetectTypes(`["person"]`, "animal")
	if err != nil || !changed || got != `["person","animal"]` {
		t.Errorf("merge add = %s %v %v", got, changed, err)
	}
	got, changed, err = mergeSmartDetectTypes(`["person","animal"]`, "person")
	if err != nil || changed || got != `["person","animal"]` {
		t.Errorf("merge existing = %s %v %v", got, changed, err)
	}
	got, changed, err = mergeSmartDetectTypes("", "vehicle")
	if err != nil || !changed || got != `["vehicle"]` {
		t.Errorf("merge empty = %s %v %v", got, changed, err)
	}
	if _, _, err = mergeSmartDetectTypes(`{bad`, "person"); err == nil {
		t.Error("expected parse error")
	}
}
