// Package genclient turns api/openapi.yaml into the Swift and Kotlin contract
// types and operation tables, so clients never hand-copy routes or field names.
package genclient

import (
	"fmt"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

type Prop struct {
	Name     string
	Type     string // string, integer, boolean, date-time, array, ref
	Ref      string // for ref, or the array's element ref
	ItemType string // array element type when not a ref
	Required bool
}

type Schema struct {
	Name  string
	Props []Prop
}

type Operation struct {
	ID, Method, Path, Auth string
	Success                int
}

type Spec struct {
	Schemas []Schema
	Ops     []Operation
}

func mapGet(n *yaml.Node, key string) *yaml.Node {
	if n == nil {
		return nil
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == key {
			return n.Content[i+1]
		}
	}
	return nil
}

func Parse(b []byte) (*Spec, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(b, &doc); err != nil {
		return nil, err
	}
	root := doc.Content[0]
	sp := &Spec{}
	schemas := mapGet(mapGet(root, "components"), "schemas")
	if schemas == nil {
		return nil, fmt.Errorf("spec has no components.schemas")
	}
	for i := 0; i+1 < len(schemas.Content); i += 2 {
		s := Schema{Name: schemas.Content[i].Value}
		node := schemas.Content[i+1]
		req := map[string]bool{}
		if r := mapGet(node, "required"); r != nil {
			for _, c := range r.Content {
				req[c.Value] = true
			}
		}
		props := mapGet(node, "properties")
		for j := 0; props != nil && j+1 < len(props.Content); j += 2 {
			p := Prop{Name: props.Content[j].Value, Required: req[props.Content[j].Value]}
			pn := props.Content[j+1]
			if r := mapGet(pn, "$ref"); r != nil {
				p.Type, p.Ref = "ref", r.Value[strings.LastIndex(r.Value, "/")+1:]
			} else {
				t := mapGet(pn, "type").Value
				switch {
				case t == "string" && mapGet(pn, "format") != nil && mapGet(pn, "format").Value == "date-time":
					p.Type = "date-time"
				case t == "array":
					p.Type = "array"
					items := mapGet(pn, "items")
					if r := mapGet(items, "$ref"); r != nil {
						p.Ref = r.Value[strings.LastIndex(r.Value, "/")+1:]
					} else {
						p.ItemType = mapGet(items, "type").Value
					}
				default:
					p.Type = t
				}
			}
			s.Props = append(s.Props, p)
		}
		sp.Schemas = append(sp.Schemas, s)
	}
	paths := mapGet(root, "paths")
	for i := 0; i+1 < len(paths.Content); i += 2 {
		path := paths.Content[i].Value
		ops := paths.Content[i+1]
		for j := 0; j+1 < len(ops.Content); j += 2 {
			o := Operation{Path: path, Method: strings.ToUpper(ops.Content[j].Value), Auth: "device"}
			n := ops.Content[j+1]
			id := mapGet(n, "operationId")
			if id == nil {
				return nil, fmt.Errorf("%s %s has no operationId", o.Method, path)
			}
			o.ID = id.Value
			if sec := mapGet(n, "security"); sec != nil {
				switch {
				case len(sec.Content) == 0:
					o.Auth = "none"
				case mapGet(sec.Content[0], "adminToken") != nil:
					o.Auth = "admin"
				}
			}
			resp := mapGet(n, "responses")
			for k := 0; resp != nil && k+1 < len(resp.Content); k += 2 {
				if c := resp.Content[k].Value; strings.HasPrefix(c, "2") {
					fmt.Sscanf(c, "%d", &o.Success)
				}
			}
			sp.Ops = append(sp.Ops, o)
		}
	}
	return sp, nil
}

func camel(s string) string {
	parts := strings.Split(s, "_")
	for i := 1; i < len(parts); i++ {
		parts[i] = strings.ToUpper(parts[i][:1]) + parts[i][1:]
	}
	return strings.Join(parts, "")
}

var swiftReserved = map[string]bool{"from": false}

func swiftType(p Prop) string {
	var t string
	switch p.Type {
	case "string":
		t = "String"
	case "integer":
		t = "Int"
	case "boolean":
		t = "Bool"
	case "date-time":
		t = "Date"
	case "ref":
		t = p.Ref
	case "array":
		el := p.Ref
		if el == "" {
			el = map[string]string{"string": "String", "integer": "Int"}[p.ItemType]
		}
		t = "[" + el + "]"
	}
	if !p.Required {
		t += "?"
	}
	return t
}

const header = "// Generated from api/openapi.yaml by cmd/genclient. Do not edit.\n"

func Swift(sp *Spec) string {
	var b strings.Builder
	b.WriteString(header + "import Foundation\n\n")
	for _, s := range sp.Schemas {
		fmt.Fprintf(&b, "public struct %s: Codable, Equatable, Sendable {\n", s.Name)
		var keys []string
		diff := false
		for _, p := range s.Props {
			fmt.Fprintf(&b, "    public let %s: %s\n", camel(p.Name), swiftType(p))
			keys = append(keys, fmt.Sprintf("        case %s = \"%s\"", camel(p.Name), p.Name))
			diff = diff || camel(p.Name) != p.Name
		}
		var args, assigns []string
		for _, p := range s.Props {
			def := ""
			if !p.Required {
				def = " = nil"
			}
			args = append(args, fmt.Sprintf("%s: %s%s", camel(p.Name), swiftType(p), def))
			assigns = append(assigns, fmt.Sprintf("        self.%s = %s", camel(p.Name), camel(p.Name)))
		}
		fmt.Fprintf(&b, "\n    public init(%s) {\n%s\n    }\n", strings.Join(args, ", "), strings.Join(assigns, "\n"))
		if diff {
			b.WriteString("\n    enum CodingKeys: String, CodingKey {\n" + strings.Join(keys, "\n") + "\n    }\n")
		}
		b.WriteString("}\n\n")
	}
	b.WriteString("public enum Auth: String, Sendable { case none, device, admin }\n\n")
	b.WriteString("public struct HubOperation: Sendable {\n    public let id: String, method: String, path: String, auth: Auth, success: Int\n")
	for _, o := range sp.Ops {
		fmt.Fprintf(&b, "    public static let %s = HubOperation(id: %q, method: %q, path: %q, auth: .%s, success: %d)\n", o.ID, o.ID, o.Method, o.Path, o.Auth, o.Success)
	}
	b.WriteString("}\n")
	return b.String()
}

func ktType(p Prop) string {
	var t string
	switch p.Type {
	case "string", "date-time":
		t = "String"
	case "integer":
		t = "Long"
	case "boolean":
		t = "Boolean"
	case "ref":
		t = p.Ref
	case "array":
		el := p.Ref
		if el == "" {
			el = map[string]string{"string": "String", "integer": "Long"}[p.ItemType]
		}
		t = "List<" + el + ">"
	}
	if !p.Required {
		t += "? = null"
	}
	return t
}

func Kotlin(sp *Spec) string {
	var b strings.Builder
	b.WriteString(header + "package app.switchboard.api\n\nimport kotlinx.serialization.SerialName\nimport kotlinx.serialization.Serializable\n\n")
	for _, s := range sp.Schemas {
		fmt.Fprintf(&b, "@Serializable\ndata class %s(\n", s.Name)
		for _, p := range s.Props {
			fmt.Fprintf(&b, "    @SerialName(\"%s\") val %s: %s,\n", p.Name, camel(p.Name), ktType(p))
		}
		b.WriteString(")\n\n")
	}
	b.WriteString("enum class Auth { NONE, DEVICE, ADMIN }\n\ndata class Operation(val id: String, val method: String, val path: String, val auth: Auth, val success: Int)\n\nobject Operations {\n")
	for _, o := range sp.Ops {
		fmt.Fprintf(&b, "    val %s = Operation(%q, %q, %q, Auth.%s, %d)\n", o.ID, o.ID, o.Method, o.Path, strings.ToUpper(o.Auth), o.Success)
	}
	b.WriteString("\n    val all = listOf(")
	for i, o := range sp.Ops {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(o.ID)
	}
	b.WriteString(")\n}\n")
	return b.String()
}

// Names returns the sorted schema names, for coverage checks.
func (s *Spec) Names() []string {
	var n []string
	for _, x := range s.Schemas {
		n = append(n, x.Name)
	}
	sort.Strings(n)
	return n
}
