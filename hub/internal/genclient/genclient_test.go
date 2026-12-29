package genclient

import (
	"os"
	"strings"
	"testing"
)

// Intent: Swift and Kotlin clients come from the same OpenAPI file as the hub (SCR-34 hub API).

func TestCommittedClientsMatchTheSpec(t *testing.T) {
	b, err := os.ReadFile("../../../api/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	sp, err := Parse(b)
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{
		"../../../apps/Sources/SwitchboardKit/Generated/Contract.swift":           Swift(sp),
		"../../../clients/kotlin/src/main/kotlin/app/switchboard/api/Contract.kt": Kotlin(sp),
	} {
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != want {
			t.Errorf("%s is stale: run `go run ./cmd/genclient` in hub/", path)
		}
	}
}

func TestGeneratedTypesCoverEverySchemaAndOperation(t *testing.T) {
	b, _ := os.ReadFile("../../../api/openapi.yaml")
	sp, _ := Parse(b)
	if len(sp.Schemas) < 15 || len(sp.Ops) < 13 {
		t.Fatalf("parsed %d schemas and %d operations", len(sp.Schemas), len(sp.Ops))
	}
	sw, kt := Swift(sp), Kotlin(sp)
	for _, s := range sp.Schemas {
		if !strings.Contains(sw, "struct "+s.Name+":") || !strings.Contains(kt, "class "+s.Name+"(") {
			t.Errorf("schema %s missing from a generated client", s.Name)
		}
	}
	for _, o := range sp.Ops {
		if !strings.Contains(sw, "static let "+o.ID+" ") || !strings.Contains(kt, "val "+o.ID+" ") {
			t.Errorf("operation %s missing from a generated client", o.ID)
		}
	}
	for _, want := range []string{`case lastAt = "last_at"`, `public let messageCount: Int`, `public let expiresAt: Date`} {
		if !strings.Contains(sw, want) {
			t.Errorf("swift output lacks %q", want)
		}
	}
	for _, want := range []string{`@SerialName("message_count") val messageCount: Long`, `@SerialName("device_name") val deviceName: String? = null`} {
		if !strings.Contains(kt, want) {
			t.Errorf("kotlin output lacks %q", want)
		}
	}
}
