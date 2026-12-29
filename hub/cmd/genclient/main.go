// Command genclient regenerates the Swift and Kotlin contract files from api/openapi.yaml.
//
//	go run ./cmd/genclient            (from hub/; writes ../apps and ../clients)
package main

import (
	"log"
	"os"
	"path/filepath"

	"github.com/switchboard-app/switchboard/hub/internal/genclient"
)

func main() {
	b, err := os.ReadFile("../api/openapi.yaml")
	if err != nil {
		log.Fatal(err)
	}
	sp, err := genclient.Parse(b)
	if err != nil {
		log.Fatal(err)
	}
	write := func(path, s string) {
		os.MkdirAll(filepath.Dir(path), 0o755)
		if err := os.WriteFile(path, []byte(s), 0o644); err != nil {
			log.Fatal(err)
		}
	}
	write("../apps/Sources/SwitchboardKit/Generated/Contract.swift", genclient.Swift(sp))
	write("../clients/kotlin/src/main/kotlin/app/switchboard/api/Contract.kt", genclient.Kotlin(sp))
}
