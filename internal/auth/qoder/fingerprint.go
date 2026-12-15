package qoder

import (
	"crypto/md5"
	"crypto/rand"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"strings"
)

// DeriveQoderDeviceID derives a stable UUIDv4-shaped identity string from the
// account UID and a salt. The format matches the official client's machineId
// (dashed UUIDv4), while each account still receives an isolated value.
func DeriveQoderDeviceID(uid, salt string) string {
	normalized := strings.TrimSpace(uid)
	if normalized == "" {
		normalized = "anonymous"
	}
	sum := md5.Sum([]byte(salt + ":" + normalized))
	h := hex.EncodeToString(sum[:])
	// Force the UUIDv4 version nibble (index 12) and a fixed variant nibble
	// (index 16) to match the shape of real client machine identifiers.
	h = h[:12] + "4" + h[13:16] + "a" + h[17:]
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// DeriveQoderMachineToken derives a stable base64url-style machine token from
// the account UID (43 characters, matching the official shape).
func DeriveQoderMachineToken(uid string) string {
	normalized := strings.TrimSpace(uid)
	if normalized == "" {
		normalized = "anonymous"
	}
	sum := sha512.Sum512([]byte("machinetoken:" + normalized))
	return strings.TrimRight(base64.URLEncoding.EncodeToString(sum[:]), "=")[:43]
}

// DeriveQoderMachineType derives a stable 18-character machine type from the
// account UID.
func DeriveQoderMachineType(uid string) string {
	derived := DeriveQoderDeviceID(uid, "machinetype")
	derived = strings.ReplaceAll(derived, "-", "")
	if len(derived) > 18 {
		derived = derived[:18]
	}
	return derived
}

// DeriveQoderHostname derives a stable per-account hostname in the shape of a
// Windows DESKTOP-XXXXXXX machine name.
func DeriveQoderHostname(uid string) string {
	normalized := strings.TrimSpace(uid)
	if normalized == "" {
		normalized = "anonymous"
	}
	sum := md5.Sum([]byte("hostname:" + normalized))
	h := strings.ToUpper(hex.EncodeToString(sum[:]))
	return "DESKTOP-" + h[:7]
}

// NewQoderRequestID returns a random 32-hex request ID matching the official
// client's X-Request-ID shape.
func NewQoderRequestID() string {
	var raw [16]byte
	if _, errRead := rand.Read(raw[:]); errRead != nil {
		return strings.ReplaceAll(NewIDFallback(), "-", "")
	}
	return hex.EncodeToString(raw[:])
}

func NewIDFallback() string {
	derived := DeriveQoderDeviceID("request", "fallback")
	return derived
}

// QoderMachineOS returns the machine os header value matching the official
// client shape (x86_64_linux on Linux hosts).
func QoderMachineOS() string {
	return "x86_64_linux"
}
