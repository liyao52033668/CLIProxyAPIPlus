package qoder

import (
	"regexp"
	"strings"
	"testing"
)

var (
	uuidV4ShapeRe    = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-a[0-9a-f]{3}-[0-9a-f]{12}$`)
	desktopHostRe    = regexp.MustCompile(`^DESKTOP-[0-9A-F]{7}$`)
	hex32Re          = regexp.MustCompile(`^[0-9a-f]{32}$`)
	hex18Re          = regexp.MustCompile(`^[0-9a-f]{18}$`)
	base64URL43Re    = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
	legacyMachineRe  = regexp.MustCompile(`^[A-Za-z0-9_-]{22}-[A-Za-z0-9_-]{21}$`)
)

func TestDeriveQoderDeviceID(t *testing.T) {
	t.Parallel()

	id1 := DeriveQoderDeviceID("user-1", "machine")
	id1Repeat := DeriveQoderDeviceID("  user-1  ", "machine")
	id2 := DeriveQoderDeviceID("user-2", "machine")
	idSalt := DeriveQoderDeviceID("user-1", "other")
	idAnon := DeriveQoderDeviceID("", "machine")
	idAnonExplicit := DeriveQoderDeviceID("anonymous", "machine")

	if !uuidV4ShapeRe.MatchString(id1) {
		t.Fatalf("DeriveQoderDeviceID format = %q, want dashed UUIDv4 shape", id1)
	}
	if id1 != id1Repeat {
		t.Fatalf("expected deterministic trimmed derivation: %q vs %q", id1, id1Repeat)
	}
	if id1 == id2 {
		t.Fatalf("distinct accounts collided: %q", id1)
	}
	if id1 == idSalt {
		t.Fatalf("distinct salts collided: %q", id1)
	}
	if idAnon != idAnonExplicit {
		t.Fatalf("empty uid should fall back to anonymous: %q vs %q", idAnon, idAnonExplicit)
	}
}

func TestDeriveQoderMachineTokenAndTypeAndHostname(t *testing.T) {
	t.Parallel()

	tokA := DeriveQoderMachineToken("acct-a")
	tokB := DeriveQoderMachineToken("acct-b")
	if !base64URL43Re.MatchString(tokA) {
		t.Fatalf("DeriveQoderMachineToken = %q (len=%d), want 43 base64url chars", tokA, len(tokA))
	}
	if tokA != DeriveQoderMachineToken("acct-a") || tokA == tokB {
		t.Fatalf("token stability/isolation failed: %q vs %q", tokA, tokB)
	}
	if DeriveQoderMachineToken("") != DeriveQoderMachineToken("anonymous") {
		t.Fatal("empty uid should derive anonymous machine token")
	}

	mtA := DeriveQoderMachineType("acct-a")
	mtB := DeriveQoderMachineType("acct-b")
	if !hex18Re.MatchString(mtA) {
		t.Fatalf("DeriveQoderMachineType = %q, want 18 hex chars", mtA)
	}
	if mtA != DeriveQoderMachineType("acct-a") || mtA == mtB {
		t.Fatalf("machine type stability/isolation failed: %q vs %q", mtA, mtB)
	}

	hostA := DeriveQoderHostname("acct-a")
	hostB := DeriveQoderHostname("acct-b")
	if !desktopHostRe.MatchString(hostA) {
		t.Fatalf("DeriveQoderHostname = %q, want DESKTOP-XXXXXXX", hostA)
	}
	if hostA != DeriveQoderHostname("acct-a") || hostA == hostB {
		t.Fatalf("hostname stability/isolation failed: %q vs %q", hostA, hostB)
	}
	if DeriveQoderHostname("   ") != DeriveQoderHostname("anonymous") {
		t.Fatal("blank uid should derive anonymous hostname")
	}
}

func TestNewQoderRequestIDAndMachineOS(t *testing.T) {
	t.Parallel()

	r1 := NewQoderRequestID()
	r2 := NewQoderRequestID()
	if !hex32Re.MatchString(r1) || !hex32Re.MatchString(r2) {
		t.Fatalf("request IDs invalid: %q, %q", r1, r2)
	}
	if r1 == r2 {
		t.Fatalf("expected unique request IDs, got %q twice", r1)
	}
	if got := QoderMachineOS(); got != "x86_64_linux" {
		t.Fatalf("QoderMachineOS = %q, want x86_64_linux", got)
	}
}

func TestGenerateMachineIDAndLegacyMigrationFormat(t *testing.T) {
	t.Parallel()

	current := GenerateMachineID("cliproxy", "00:00:00:00:00:00", "server", "x86_64")
	legacy := GenerateLegacyMachineID("cliproxy", "00:00:00:00:00:00", "server", "x86_64")
	if !uuidV4ShapeRe.MatchString(current) {
		t.Fatalf("GenerateMachineID = %q, want UUIDv4 shape", current)
	}
	if !legacyMachineRe.MatchString(legacy) {
		t.Fatalf("GenerateLegacyMachineID = %q, want 22-21 base64url shape", legacy)
	}
	if current == legacy {
		t.Fatal("current and legacy machine ID formats must differ")
	}

	patA := GeneratePATMachineID("pat_token_1")
	patAEscaped := GeneratePATMachineID("pat_token_1%20")
	patTrimmed := GeneratePATMachineID("  pat_token_1  ")
	patB := GeneratePATMachineID("pat_token_2")
	if !uuidV4ShapeRe.MatchString(patA) {
		t.Fatalf("GeneratePATMachineID = %q, want UUIDv4 shape", patA)
	}
	if patA != patTrimmed {
		t.Fatalf("expected trimmed PAT equality: %q vs %q", patA, patTrimmed)
	}
	if patA == patB || patA == patAEscaped {
		t.Fatalf("expected distinct PAT machine IDs: %q, %q, %q", patA, patB, patAEscaped)
	}

	b1 := GenerateBrowserMachineID()
	b2 := GenerateBrowserMachineID()
	if !uuidV4ShapeRe.MatchString(b1) || b1 == b2 {
		t.Fatalf("GenerateBrowserMachineID invalid or non-unique: %q vs %q", b1, b2)
	}
}

func TestChatBaseCandidatesOrder(t *testing.T) {
	t.Parallel()

	hosts := ChatBaseCandidates()
	if len(hosts) != 3 {
		t.Fatalf("len(ChatBaseCandidates) = %d, want 3 (%v)", len(hosts), hosts)
	}
	want := []string{"https://api3.qoder.sh", "https://api2.qoder.sh", "https://api1.qoder.sh"}
	for i := range want {
		if strings.TrimSpace(hosts[i]) != want[i] {
			t.Fatalf("hosts[%d] = %q, want %q", i, hosts[i], want[i])
		}
	}
}
