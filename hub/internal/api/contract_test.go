package api

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// Intent: the hub API is one OpenAPI 3.1 file that generated clients rely on (SCR-34).
// The file is the contract: every operation it lists must exist, and every
// property it requires must be present in the real response.

type spec struct {
	Paths map[string]map[string]struct {
		Security  *[]any `yaml:"security"`
		Responses map[string]struct {
			Content map[string]struct {
				Schema map[string]any `yaml:"schema"`
			} `yaml:"content"`
		} `yaml:"responses"`
	} `yaml:"paths"`
	Components struct {
		Schemas map[string]map[string]any `yaml:"schemas"`
	} `yaml:"components"`
}

func loadSpec(t *testing.T) spec {
	b, err := os.ReadFile("../../../api/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var s spec
	if err := yaml.Unmarshal(b, &s); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestEveryDocumentedOperationIsServed(t *testing.T) {
	h := start(t)
	s := loadSpec(t)
	if len(s.Paths) < 8 {
		t.Fatalf("spec lists only %d paths", len(s.Paths))
	}
	for path, ops := range s.Paths {
		for method := range ops {
			p := strings.NewReplacer("{id}", "x").Replace(path)
			if strings.Contains(p, "/search") {
				p += "?q=a"
			}
			code, _ := h.do(strings.ToUpper(method), p, "", "")
			// An undocumented route would answer 404 or 405 from the mux with no JSON body.
			if code == http.StatusNotFound || code == http.StatusMethodNotAllowed {
				t.Errorf("%s %s is in openapi.yaml but the hub answers %d", method, path, code)
			}
		}
	}
}

func requiredOf(s spec, ref string) []string {
	name := ref[strings.LastIndex(ref, "/")+1:]
	var out []string
	for _, r := range s.Components.Schemas[name]["required"].([]any) {
		out = append(out, r.(string))
	}
	return out
}

func TestResponsesCarryEveryRequiredField(t *testing.T) {
	h := start(t)
	s := loadSpec(t)
	tok := h.pairDevice()
	h.do("POST", "/v1/sync", tok, "")
	_, b := h.do("GET", "/v1/conversations", tok, "")
	var list struct{ Conversations []map[string]any }
	json.Unmarshal(b, &list)
	_, b = h.do("GET", "/v1/conversations/"+list.Conversations[0]["id"].(string)+"/messages", tok, "")
	var msgs struct{ Messages []map[string]any }
	json.Unmarshal(b, &msgs)
	_, b = h.do("GET", "/v1/search?q=quokka", tok, "")
	var sr struct{ Results []map[string]any }
	json.Unmarshal(b, &sr)

	check := func(what, schema string, obj map[string]any) {
		if obj == nil {
			t.Errorf("%s: no object in the response", what)
			return
		}
		for _, f := range requiredOf(s, "#/components/schemas/"+schema) {
			if _, ok := obj[f]; !ok {
				t.Errorf("%s lacks required field %q", what, f)
			}
		}
	}
	check("conversation", "Conversation", list.Conversations[0])
	check("message", "Message", msgs.Messages[0])
	if len(sr.Results) == 0 {
		t.Fatal("no search result")
	}
	check("search conversation", "Conversation", sr.Results[0]["conversation"].(map[string]any))
	if _, ok := sr.Results[0]["snippet"]; !ok {
		t.Error("search result lacks snippet")
	}
}
