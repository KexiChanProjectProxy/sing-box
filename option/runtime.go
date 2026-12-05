package option

import (
	"context"
	"reflect"
	"slices"
	"strings"

	E "github.com/sagernet/sing/common/exceptions"
	"github.com/sagernet/sing/common/json"
)

// PatchOptions applies patch, a JSON object of top-level option fields, to
// current and decodes the result into a new value of the same type.
//
// A field present in patch replaces its whole value, objects and maps
// included, and a null resets it to its default. Fields absent from patch keep
// their current value. A field that T does not have, or that is listed in
// fixed, is rejected.
func PatchOptions[T any](current T, patch map[string]json.RawMessage, fixed ...string) (T, error) {
	var patched T
	fields := optionFieldNames(reflect.TypeOf(current))
	for name := range patch {
		if slices.Contains(fixed, name) {
			return patched, E.New(name, ": cannot be changed at runtime")
		}
		if !slices.Contains(fields, name) {
			return patched, E.New(name, ": unknown field")
		}
	}
	content, err := json.Marshal(current)
	if err != nil {
		return patched, err
	}
	merged := make(map[string]json.RawMessage)
	err = json.Unmarshal(content, &merged)
	if err != nil {
		return patched, err
	}
	for name, value := range patch {
		if string(value) == "null" {
			delete(merged, name)
			continue
		}
		merged[name] = value
	}
	content, err = json.Marshal(merged)
	if err != nil {
		return patched, err
	}
	// Unknown fields inside an object are rejected too, as configuration
	// parsing rejects them.
	err = json.UnmarshalContextDisallowUnknownFields(context.Background(), content, &patched)
	if err != nil {
		return patched, err
	}
	return patched, nil
}

// optionFieldNames lists the JSON names of a struct's fields, including those
// of embedded structs.
func optionFieldNames(structType reflect.Type) []string {
	for structType.Kind() == reflect.Pointer {
		structType = structType.Elem()
	}
	var names []string
	for i := 0; i < structType.NumField(); i++ {
		field := structType.Field(i)
		tag := field.Tag.Get("json")
		name, _, _ := strings.Cut(tag, ",")
		if field.Anonymous && name == "" {
			names = append(names, optionFieldNames(field.Type)...)
			continue
		}
		if name == "-" || !field.IsExported() {
			continue
		}
		if name == "" {
			name = field.Name
		}
		names = append(names, name)
	}
	return names
}
