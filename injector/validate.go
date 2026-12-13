package main

import (
	"encoding/base64"
	"fmt"
	"regexp"
	"time"
	"unicode"
	"unicode/utf8"
)

// Protect IDs are either UUIDs (events, smartDetectObjects) or 24-char hex
// object ids (cameras on current Protect versions, e.g. 672e862e0133bb03e40003f1).
// The deployed 1.0.0 binary already accepted both; this keeps the source in sync.
var uuidRegex = regexp.MustCompile(`^([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}|[0-9a-f]{24})$`)

// Event types the injector can create.
const (
	EventTypeSmartDetect = "smartDetectZone"
	EventTypeMotion      = "motion"
	EventTypeRing        = "ring"
)

var validEventTypes = map[string]bool{
	EventTypeSmartDetect: true,
	EventTypeMotion:      true,
	EventTypeRing:        true,
}

// All smart detection types supported by UniFi Protect.
// The injector accepts any of these — the bridge client decides which ones it can provide.
var validDetectTypes = map[string]bool{
	// Visual detection types
	"person":       true,
	"vehicle":      true,
	"animal":       true,
	"package":      true,
	"licensePlate": true,
	"face":         true,
	// Audio detection types
	"smoke":       true,
	"cmonx":       true,
	"bark":        true,
	"burglar":     true,
	"glass_break": true,
	"car_alarm":   true,
	"car_horn":    true,
	"speak":       true,
	"baby_cry":    true,
}

func validateUUID(s string) error {
	if !uuidRegex.MatchString(s) {
		return fmt.Errorf("invalid UUID format: %s", s)
	}
	return nil
}

// normalizeEventType maps "" to smartDetectZone and validates the rest.
func normalizeEventType(t string) (string, error) {
	if t == "" {
		return EventTypeSmartDetect, nil
	}
	if !validEventTypes[t] {
		return "", fmt.Errorf("invalid event type: %s", t)
	}
	return t, nil
}

func validateTimestamp(ts int64) error {
	now := time.Now().UnixMilli()
	if ts > now+60_000 {
		return fmt.Errorf("timestamp is in the future")
	}
	if ts < now-86_400_000 {
		return fmt.Errorf("timestamp is more than 24h old")
	}
	return nil
}

func validateDetectType(t string) error {
	if !validDetectTypes[t] {
		return fmt.Errorf("invalid detect type: %s", t)
	}
	return nil
}

func validateScore(score int) error {
	if score < 0 || score > 100 {
		return fmt.Errorf("score must be 0-100, got %d", score)
	}
	return nil
}

// validateThumbnail decodes base64 and checks JPEG magic bytes.
// Returns decoded bytes on success.
func validateThumbnail(b64 string) ([]byte, error) {
	if b64 == "" {
		return nil, fmt.Errorf("thumbnail is required")
	}
	return decodeJPEG(b64)
}

// validateOptionalThumbnail is like validateThumbnail but returns (nil, nil) for "".
func validateOptionalThumbnail(b64 string) ([]byte, error) {
	if b64 == "" {
		return nil, nil
	}
	return decodeJPEG(b64)
}

func decodeJPEG(b64 string) ([]byte, error) {
	data, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, fmt.Errorf("thumbnail base64 decode failed: %w", err)
	}

	if len(data) < 3 {
		return nil, fmt.Errorf("thumbnail too small to be JPEG")
	}

	// JPEG magic: FF D8 FF
	if data[0] != 0xFF || data[1] != 0xD8 || data[2] != 0xFF {
		return nil, fmt.Errorf("thumbnail is not a valid JPEG (bad magic bytes)")
	}

	return data, nil
}

// maxIdentityLen bounds plate text and face names (flattenIdentities is varchar 255).
const maxIdentityLen = 64

// validateIdentity checks the optional plate text and face name: valid UTF-8, at most
// 64 characters, no control characters.
func validateIdentity(values ...string) error {
	for _, v := range values {
		if v == "" {
			continue
		}
		if !utf8.ValidString(v) {
			return fmt.Errorf("identity is not valid UTF-8")
		}
		if utf8.RuneCountInString(v) > maxIdentityLen {
			return fmt.Errorf("identity longer than %d characters", maxIdentityLen)
		}
		for _, r := range v {
			if unicode.IsControl(r) {
				return fmt.Errorf("identity contains control characters")
			}
		}
	}
	return nil
}
