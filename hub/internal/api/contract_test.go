package api

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/switchboard-app/switchboard/hub/internal/mailsim"
)

// Intent: the hub API is one OpenAPI 3.1 file that generated Swift and Kotlin clients rely on (SCR-34).
// Every operation is called with the credentials the file declares for it and its real
// response is checked against the file's schema: status, required fields, types and no undeclared fields.

type doc = map[string]any

func loadSpec(t *testing.T) doc {
	b, err := os.ReadFile("../../../api/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var d doc
	if err := yaml.Unmarshal(b, &d); err != nil {
		t.Fatal(err)
	}
	return d
}

func get(d any, path ...string) any {
	for _, p := range path {
		m, ok := d.(doc)
		if !ok {
			return nil
		}
		d = m[p]
	}
	return d
}

// validate checks v against schema s and returns the first mismatch.
func validate(spec doc, s any, v any, at string) error {
	sm, _ := s.(doc)
	if ref, ok := sm["$ref"].(string); ok {
		return validate(spec, get(spec, "components", "schemas", ref[strings.LastIndex(ref, "/")+1:]), v, at)
	}
	switch sm["type"] {
	case "string":
		str, ok := v.(string)
		if !ok {
			return fmt.Errorf("%s: want string, got %T", at, v)
		}
		if sm["format"] == "date-time" {
			if _, err := time.Parse(time.RFC3339Nano, str); err != nil {
				return fmt.Errorf("%s: %q is not a date-time", at, str)
			}
		}
	case "integer":
		f, ok := v.(float64)
		if !ok || f != float64(int64(f)) {
			return fmt.Errorf("%s: want integer, got %v", at, v)
		}
	case "boolean":
		if _, ok := v.(bool); !ok {
			return fmt.Errorf("%s: want boolean, got %T", at, v)
		}
	case "array":
		arr, ok := v.([]any)
		if !ok {
			return fmt.Errorf("%s: want array, got %T", at, v)
		}
		for i, x := range arr {
			if err := validate(spec, sm["items"], x, at+"["+strconv.Itoa(i)+"]"); err != nil {
				return err
			}
		}
	case "object":
		obj, ok := v.(map[string]any)
		if !ok {
			return fmt.Errorf("%s: want object, got %T", at, v)
		}
		props, _ := sm["properties"].(doc)
		req, _ := sm["required"].([]any)
		for _, r := range req {
			if _, ok := obj[r.(string)]; !ok {
				return fmt.Errorf("%s: required field %q is missing", at, r)
			}
		}
		for k, x := range obj {
			ps, declared := props[k]
			if !declared {
				return fmt.Errorf("%s: field %q is not in the contract", at, k)
			}
			if err := validate(spec, ps, x, at+"."+k); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("%s: schema has no type", at)
	}
	return nil
}

func TestEveryOperationAnswersAsTheContractSays(t *testing.T) {
	spec := loadSpec(t)
	e := start(t)
	device := e.syncedDevice()
	_, b := e.do("GET", "/v1/conversations", device, "")
	var cl struct{ Conversations []struct{ ID string } }
	json.Unmarshal(b, &cl)
	other, _ := mailsim.Start()
	defer other.Close()
	_, b = e.do("GET", "/v1/devices", admin, "")
	var dl struct{ Devices []struct{ ID int64 } }
	json.Unmarshal(b, &dl)
	spare := e.pairDevice() // a second device, so removing one leaves the first working
	_, b = e.do("GET", "/v1/devices", admin, "")
	json.Unmarshal(b, &dl)
	spareID := strconv.FormatInt(dl.Devices[len(dl.Devices)-1].ID, 10)
	third := e.pairDevice() // ends its own access in revokeCurrentDevice
	_, b = e.do("POST", "/v1/pairing-codes", admin, "")
	var pc struct{ Code string }
	json.Unmarshal(b, &pc)
	newAcct := `{"name":"second","addr":"` + other.Addr + `","security":"none","user":"` + mailsim.User + `","password":"` + mailsim.Password + `"}`
	var accountID string

	// operationId -> request that must succeed
	type call struct{ method, path, body string }
	calls := map[string]func() call{
		"healthz":             func() call { return call{"GET", "/healthz", ""} },
		"createPairingCode":   func() call { return call{"POST", "/v1/pairing-codes", ""} },
		"pair":                func() call { return call{"POST", "/v1/pair", `{"code":"` + pc.Code + `","device_name":"contract"}`} },
		"listDevices":         func() call { return call{"GET", "/v1/devices", ""} },
		"listAccounts":        func() call { return call{"GET", "/v1/accounts", ""} },
		"addAccount":          func() call { return call{"POST", "/v1/accounts", newAcct} },
		"listConversations":   func() call { return call{"GET", "/v1/conversations?limit=10&offset=0", ""} },
		"listMessages":        func() call { return call{"GET", "/v1/conversations/" + cl.Conversations[0].ID + "/messages", ""} },
		"search":              func() call { return call{"GET", "/v1/search?q=quokka&limit=5", ""} },
		"sync":                func() call { return call{"POST", "/v1/sync", ""} },
		"removeAccount":       func() call { return call{"DELETE", "/v1/accounts/" + accountID, ""} },
		"revokeDevice":        func() call { return call{"DELETE", "/v1/devices/" + spareID, ""} },
		"revokeCurrentDevice": func() call { return call{"DELETE", "/v1/devices/current", ""} },
	}
	_ = spare
	// Order matters only where one call needs another's result or ends a credential.
	order := []string{"healthz", "createPairingCode", "pair", "listDevices", "listAccounts", "addAccount", "listConversations",
		"listMessages", "search", "sync", "removeAccount", "revokeDevice", "revokeCurrentDevice"}

	paths, _ := spec["paths"].(doc)
	declared := map[string]bool{}
	type op struct {
		id, method, path, auth string
		success                int
		resp                   any
	}
	ops := map[string]op{}
	for path, item := range paths {
		for method, o := range item.(doc) {
			od := o.(doc)
			id := od["operationId"].(string)
			declared[id] = true
			auth := "device"
			if sec, ok := od["security"].([]any); ok {
				if len(sec) == 0 {
					auth = "none"
				} else if _, ok := sec[0].(doc)["adminToken"]; ok {
					auth = "admin"
				}
			}
			var success int
			var schema any
			for code, r := range od["responses"].(doc) {
				if strings.HasPrefix(code, "2") {
					success, _ = strconv.Atoi(code)
					schema = get(r, "content", "application/json", "schema")
				}
			}
			ops[id] = op{id, strings.ToUpper(method), path, auth, success, schema}
			if od["responses"].(doc)["401"] == nil && auth != "none" {
				t.Errorf("%s: protected operation must declare 401", id)
			}
		}
	}
	var missing []string
	for id := range declared {
		if calls[id] == nil {
			missing = append(missing, id)
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Fatalf("operations in openapi.yaml with no contract call: %v", missing)
	}
	for id := range calls {
		if !declared[id] {
			t.Errorf("contract call %s is not in openapi.yaml", id)
		}
	}
	if len(order) != len(calls) {
		t.Fatal("order and calls differ")
	}

	for _, id := range order {
		o := ops[id]
		c := calls[id]()
		if c.method != o.method || !strings.HasPrefix(strings.ReplaceAll(c.path, "?", "/?"), strings.Split(strings.ReplaceAll(o.path, "{id}", "X"), "X")[0]) {
			t.Errorf("%s: call %s %s does not match spec %s %s", id, c.method, c.path, o.method, o.path)
		}
		token := map[string]string{"none": "", "admin": admin, "device": device}[o.auth]
		if id == "removeAccount" {
			_, b := e.do("GET", "/v1/accounts", device, "")
			var al struct{ Accounts []struct{ ID, Name string } }
			json.Unmarshal(b, &al)
			for _, a := range al.Accounts {
				if a.Name == "second" {
					accountID = a.ID
				}
			}
			c = calls[id]()
		}
		if o.auth != "none" {
			if code, _ := e.do(c.method, c.path, "", c.body); code != 401 {
				t.Errorf("%s: without credentials = %d, want 401", id, code)
			}
		}
		if id == "revokeCurrentDevice" {
			token = third // end a spare device's own access; the main device keeps working
		}
		code, body := e.do(c.method, c.path, token, c.body)
		if code != o.success {
			t.Errorf("%s: %s %s = %d, want %d: %s", id, c.method, c.path, code, o.success, body)
			continue
		}
		var v any
		if err := json.Unmarshal(body, &v); err != nil {
			t.Errorf("%s: response is not JSON: %v", id, err)
			continue
		}
		if err := validate(spec, o.resp, v, id); err != nil {
			t.Errorf("%v\nbody: %s", err, body)
		}
	}
}

func TestValidatorCatchesDrift(t *testing.T) {
	spec := loadSpec(t)
	conv := get(spec, "components", "schemas", "Conversation")
	good := map[string]any{"id": "x", "account": "a", "account_id": "i", "subject": "s", "participants": []any{"p"}, "last_from": "f",
		"last_at": "2026-12-01T00:00:00Z", "message_count": float64(1), "snippet": ""}
	if err := validate(spec, conv, good, "c"); err != nil {
		t.Fatalf("valid conversation rejected: %v", err)
	}
	for name, mutate := range map[string]func(m map[string]any){
		"missing required": func(m map[string]any) { delete(m, "subject") },
		"wrong type":       func(m map[string]any) { m["message_count"] = "1" },
		"extra field":      func(m map[string]any) { m["unlisted"] = true },
		"bad date":         func(m map[string]any) { m["last_at"] = "yesterday" },
		"bad array item":   func(m map[string]any) { m["participants"] = []any{1.5} },
	} {
		m := map[string]any{}
		for k, v := range good {
			m[k] = v
		}
		mutate(m)
		if validate(spec, conv, m, "c") == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}
