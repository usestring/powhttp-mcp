package tools

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// AddTool registers a tool with the server and validates that the output type's
// zero value passes the SDK's inferred JSON schema. This catches nil-map bugs
// at startup rather than at runtime.
//
// Panics if the zero value of Out fails schema validation.
func AddTool[In, Out any](srv *sdkmcp.Server, t *sdkmcp.Tool, h sdkmcp.ToolHandlerFor[In, Out]) {
	CheckOutputSchema[Out](t.Name)
	fixBooleanSchemas[Out](t)
	sdkmcp.AddTool(srv, t, h)
}

// CheckOutputSchema validates that the zero value of T passes the JSON schema
// the MCP SDK would infer from it. Call this at init/registration time to catch
// nil-map-as-null issues before they surface at runtime.
//
// Go's json.Marshal serializes nil maps as null, but the SDK infers
// "type": "object" from the Go type, so null fails schema validation. Adding
// omitzero to map fields or initializing them to empty maps fixes this. Nil
// slices pass: the inferred schema lets every array accept null.
//
// Also detects json.RawMessage fields, which serialize as transparent JSON but
// are inferred as []byte (array of integers) by the schema generator.
//
// Panics if validation fails. No-ops for the untyped "any" output or if schema
// inference itself fails (the SDK will report those separately).
func CheckOutputSchema[T any](toolName string) {
	rt := reflect.TypeFor[T]()
	if rt == reflect.TypeFor[any]() {
		return
	}
	// Follow pointer like the SDK does.
	elem := rt
	if elem.Kind() == reflect.Pointer {
		elem = elem.Elem()
	}

	// Check for json.RawMessage fields that would cause schema/runtime mismatch.
	if paths := findRawMessageFields(elem, nil, make(map[reflect.Type]bool)); len(paths) > 0 {
		panic(fmt.Sprintf(
			"AddTool %q: output type %s contains json.RawMessage at %s\n"+
				"  json.RawMessage serializes as transparent JSON but schema generator infers []byte (array of ints)\n"+
				"  Fix: change the field type to any (or []any), then convert with types.ToAny:\n"+
				"    v, err := types.ToAny(typedValue)\n"+
				"    output.Field = v",
			toolName, elem, strings.Join(paths, ", "),
		))
	}

	schema, err := jsonschema.ForType(elem, &jsonschema.ForOptions{})
	if err != nil {
		return // schema inference failed; SDK will report this in AddTool
	}
	resolved, err := schema.Resolve(&jsonschema.ResolveOptions{})
	if err != nil {
		return // resolution failed; SDK will report this in AddTool
	}

	zero := reflect.Zero(elem).Interface()
	data, err := json.Marshal(zero)
	if err != nil {
		return
	}

	var v map[string]any
	if err := json.Unmarshal(data, &v); err != nil {
		return
	}

	if err := resolved.Validate(&v); err != nil {
		fields := findNilDefaultFields(elem, nil, make(map[reflect.Type]bool))
		var fix string
		if len(fields) > 0 {
			fix = "  Nil-defaulting fields:\n"
			for _, f := range fields {
				fix += fmt.Sprintf("    %s (%s) — add `%s` to json tag\n", f.path, f.goType, f.fix)
			}
		} else {
			fix = "  Fix: add `omitzero` to nil-defaulting fields, or use pointers\n"
		}
		panic(fmt.Sprintf(
			"AddTool %q: zero value of output type %s fails schema validation:\n%s",
			toolName, elem, fix,
		))
	}

	// Check struct types inside slice/map/pointer elements. These are invisible
	// to the zero-value validation above because the container is nil (omitted).
	// Validates each element type's zero value against its own schema.
	checkElementTypes(toolName, elem, make(map[reflect.Type]bool))
}

// checkElementTypes finds struct types reachable through slice, map, and pointer
// fields and validates their zero values against their inferred schemas. These
// types are invisible to the top-level zero-value check because the container
// is nil (omitted via omitempty/omitzero) at zero value.
func checkElementTypes(toolName string, t reflect.Type, visited map[reflect.Type]bool) {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct || visited[t] {
		return
	}
	visited[t] = true

	for i := range t.NumField() {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		tag := f.Tag.Get("json")
		if tag == "-" {
			continue
		}

		ft := f.Type
		for ft.Kind() == reflect.Pointer {
			ft = ft.Elem()
		}

		switch ft.Kind() {
		case reflect.Slice, reflect.Array:
			checkElementInner(toolName, f.Name, ft.Elem(), visited)
		case reflect.Map:
			checkElementInner(toolName, f.Name, ft.Elem(), visited)
		case reflect.Struct:
			checkElementTypes(toolName, ft, visited)
		}
	}
}

// checkElementInner validates a struct element type's zero value and recurses.
func checkElementInner(toolName, fieldName string, elemType reflect.Type, visited map[reflect.Type]bool) {
	for elemType.Kind() == reflect.Pointer {
		elemType = elemType.Elem()
	}
	if elemType.Kind() != reflect.Struct {
		return
	}

	schema, err := jsonschema.ForType(elemType, &jsonschema.ForOptions{})
	if err != nil {
		return
	}
	resolved, err := schema.Resolve(&jsonschema.ResolveOptions{})
	if err != nil {
		return
	}

	zero := reflect.Zero(elemType).Interface()
	data, err := json.Marshal(zero)
	if err != nil {
		return
	}

	var v map[string]any
	if err := json.Unmarshal(data, &v); err != nil {
		return
	}

	if err := resolved.Validate(&v); err != nil {
		fields := findNilDefaultFields(elemType, nil, make(map[reflect.Type]bool))
		var fix string
		if len(fields) > 0 {
			fix = "  Nil-defaulting fields in " + elemType.String() + ":\n"
			for _, f := range fields {
				fix += fmt.Sprintf("    %s (%s) — add `%s` to json tag\n", f.path, f.goType, f.fix)
			}
		} else {
			fix = fmt.Sprintf("  Fix: check %s for nil-defaulting fields\n", elemType)
		}
		panic(fmt.Sprintf(
			"AddTool %q: zero value of element type %s (via field %s) fails schema validation:\n%s",
			toolName, elemType, fieldName, fix,
		))
	}

	checkElementTypes(toolName, elemType, visited)
}

// nilDefaultField describes a struct field that serializes as null in its zero value.
type nilDefaultField struct {
	path   string // dotted Go field path, e.g. "Task.Items"
	goType string // Go type, e.g. "[]string" or "*FeedTask"
	fix    string // suggested tag fix
}

// findNilDefaultFields walks a struct type and returns fields whose zero value
// serializes as null (nil maps, nil pointers to structs) and that lack
// omitzero/omitempty tags. These fields will fail schema validation because the
// schema expects an object but gets null. Slices are skipped: the inferred
// schema lets every array accept null.
func findNilDefaultFields(t reflect.Type, path []string, visited map[reflect.Type]bool) []nilDefaultField {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct {
		return nil
	}
	if visited[t] {
		return nil
	}
	visited[t] = true
	defer delete(visited, t)

	var found []nilDefaultField
	for i := range t.NumField() {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}

		// Check if field is omitted when zero/empty.
		tag := f.Tag.Get("json")
		if tag == "-" {
			continue
		}
		omits := strings.Contains(tag, "omitzero") || strings.Contains(tag, "omitempty")

		fieldPath := append(path, f.Name)
		ft := f.Type

		switch {
		case ft.Kind() == reflect.Map:
			// nil map → null; schema expects object.
			// omitzero omits when the value is the zero value (nil for maps).
			if !omits {
				found = append(found, nilDefaultField{
					path:   strings.Join(fieldPath, "."),
					goType: ft.String(),
					fix:    "omitzero",
				})
			}
		case ft.Kind() == reflect.Pointer:
			// nil pointer → null; schema expects the pointed-to type.
			// omitempty omits when the pointer is nil.
			if !omits {
				found = append(found, nilDefaultField{
					path:   strings.Join(fieldPath, "."),
					goType: ft.String(),
					fix:    "omitempty",
				})
			}
		}

		// Recurse into struct fields (direct or behind pointer).
		inner := ft
		for inner.Kind() == reflect.Pointer {
			inner = inner.Elem()
		}
		if inner.Kind() == reflect.Struct {
			found = append(found, findNilDefaultFields(inner, fieldPath, visited)...)
		}
	}
	return found
}

// fixBooleanSchemas pre-computes the output schema for the tool and replaces
// boolean JSON Schemas (true) with empty objects ({}). The jsonschema-go library
// correctly marshals empty schemas as true per JSON Schema Draft 2020-12, but the
// MCP protocol validation rejects boolean schemas in outputSchema properties.
//
// By setting t.OutputSchema before the SDK processes it, we bypass the SDK's own
// schema generation (which would re-introduce the boolean form).
func fixBooleanSchemas[T any](t *sdkmcp.Tool) {
	rt := reflect.TypeFor[T]()
	if rt == reflect.TypeFor[any]() {
		return
	}
	elem := rt
	if elem.Kind() == reflect.Pointer {
		elem = elem.Elem()
	}

	schema, err := jsonschema.ForType(elem, &jsonschema.ForOptions{})
	if err != nil {
		return
	}

	data, err := json.Marshal(schema)
	if err != nil {
		return
	}

	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		return
	}

	if replaceBoolSchemas(m) {
		t.OutputSchema = m
	}
}

// replaceBoolSchemas recursively walks a JSON Schema map and replaces boolean
// true values in schema positions with empty objects. Returns true if any
// replacement was made.
//
// In JSON Schema, true and {} are semantically equivalent (both accept any value),
// but the MCP protocol requires schema objects rather than booleans.
func replaceBoolSchemas(m map[string]any) bool {
	changed := false

	// properties: map of property name → sub-schema
	if props, ok := m["properties"].(map[string]any); ok {
		for k, v := range props {
			switch val := v.(type) {
			case bool:
				if val {
					props[k] = map[string]any{}
					changed = true
				}
			case map[string]any:
				if replaceBoolSchemas(val) {
					changed = true
				}
			}
		}
	}

	// Single sub-schema keywords
	for _, kw := range []string{
		"additionalProperties", "items", "additionalItems", "contains",
		"not", "if", "then", "else", "unevaluatedProperties", "unevaluatedItems",
		"propertyNames",
	} {
		switch val := m[kw].(type) {
		case bool:
			if val {
				m[kw] = map[string]any{}
				changed = true
			}
		case map[string]any:
			if replaceBoolSchemas(val) {
				changed = true
			}
		}
	}

	// Array-of-schemas keywords
	for _, kw := range []string{"anyOf", "allOf", "oneOf", "prefixItems"} {
		if arr, ok := m[kw].([]any); ok {
			for i, elem := range arr {
				switch val := elem.(type) {
				case bool:
					if val {
						arr[i] = map[string]any{}
						changed = true
					}
				case map[string]any:
					if replaceBoolSchemas(val) {
						changed = true
					}
				}
			}
		}
	}

	// patternProperties: map of pattern → sub-schema
	if pp, ok := m["patternProperties"].(map[string]any); ok {
		for k, v := range pp {
			switch val := v.(type) {
			case bool:
				if val {
					pp[k] = map[string]any{}
					changed = true
				}
			case map[string]any:
				if replaceBoolSchemas(val) {
					changed = true
				}
			}
		}
	}

	return changed
}

// rawMessageType is the reflect.Type for json.RawMessage.
var rawMessageType = reflect.TypeFor[json.RawMessage]()

// findRawMessageFields recursively walks a struct type and returns field paths
// that use json.RawMessage. This catches schema/runtime mismatches where the
// schema generator infers []byte but json.Marshal produces arbitrary JSON.
func findRawMessageFields(t reflect.Type, path []string, visited map[reflect.Type]bool) []string {
	// Unwrap pointer.
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}

	// Direct match: json.RawMessage itself (e.g. element of []json.RawMessage).
	if t == rawMessageType {
		return []string{strings.Join(path, ".")}
	}

	// Prevent infinite recursion on recursive types.
	if visited[t] {
		return nil
	}
	visited[t] = true
	defer delete(visited, t)

	var found []string

	switch t.Kind() {
	case reflect.Struct:
		for i := range t.NumField() {
			f := t.Field(i)
			if !f.IsExported() {
				continue
			}

			ft := f.Type
			// Unwrap pointer for the type check.
			for ft.Kind() == reflect.Pointer {
				ft = ft.Elem()
			}

			fieldPath := append(path, f.Name)

			if ft == rawMessageType {
				found = append(found, strings.Join(fieldPath, "."))
				continue
			}

			found = append(found, findRawMessageFields(ft, fieldPath, visited)...)
		}

	case reflect.Slice, reflect.Array:
		found = append(found, findRawMessageFields(t.Elem(), append(path, "[]"), visited)...)

	case reflect.Map:
		found = append(found, findRawMessageFields(t.Elem(), append(path, "[value]"), visited)...)
	}

	return found
}
