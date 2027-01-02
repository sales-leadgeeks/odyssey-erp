package api

import (
	"reflect"
	"strings"
	"time"
)

// described are the paths of all kinds and the schemas of their answers, from the kinds themselves.
func described() (paths, schemas map[string]any) {
	paths, schemas = map[string]any{}, map[string]any{}
	parameter := func(name, in, kind, text string) map[string]any {
		return map[string]any{"name": name, "in": in, "required": in == "path", "schema": map[string]string{"type": kind}, "description": text}
	}
	answer := func(text string, properties map[string]any) map[string]any {
		return map[string]any{"200": map[string]any{"description": text, "content": map[string]any{"application/json": map[string]any{"schema": map[string]any{"type": "object", "properties": properties}}}}}
	}
	for _, k := range kinds {
		ref := schemaOf(reflect.TypeOf(k.row), schemas)
		needs := "Needs the scope " + k.Scope + ", and the right " + k.Opens + " of the person who made the key. Its events begin with " + k.Event + ", and have the id."
		paths["/api/v2"+k.Path+"/{id}"] = map[string]any{"get": map[string]any{"summary": k.Name + ": one, with all its parts", "description": needs,
			"parameters": []any{parameter("id", "path", "integer", "")}, "responses": answer("The record; 404 if the company has none with this id", map[string]any{"data": ref})}}
		if k.list == "" {
			continue
		}
		parameters := []any{
			parameter("cursor", "query", "string", "next from the answer before"),
			parameter("changed_since", "query", "string", "RFC 3339, to begin with instead of a cursor"),
			parameter("limit", "query", "integer", "1 to 100, otherwise 100"),
		}
		if len(k.Statuses) > 0 {
			parameters = append(parameters, parameter("status", "query", "string", "One or more, with commas: "+strings.Join(k.Statuses, ", ")))
		}
		paths["/api/v2"+k.Path] = map[string]any{"get": map[string]any{"summary": k.Name + ": a list without lines, in the order in which they have changed", "description": needs,
			"parameters": parameters, "responses": answer("Keep next and go on from there, now if there is more, or later", map[string]any{
				"data": map[string]any{"type": "array", "items": ref}, "next": map[string]string{"type": "string"}, "more": map[string]string{"type": "boolean"},
				"complete_until": map[string]string{"type": "string", "format": "date-time", "description": "If there is no more, all changes before this time have been told. Long before now, something is being written that holds the rest back"}})}}
	}
	return paths, schemas
}

// schemaOf describes a type of an answer. Structs are named in schemas.
func schemaOf(t reflect.Type, schemas map[string]any) map[string]any {
	switch {
	case t == reflect.TypeFor[time.Time]():
		return map[string]any{"type": "string", "format": "date-time"}
	case t.Kind() == reflect.Pointer:
		return map[string]any{"anyOf": []any{schemaOf(t.Elem(), schemas), map[string]string{"type": "null"}}}
	case t.Kind() == reflect.Slice:
		return map[string]any{"type": "array", "items": schemaOf(t.Elem(), schemas)}
	case t.Kind() == reflect.Int64:
		return map[string]any{"type": "integer"}
	case t.Kind() == reflect.Bool:
		return map[string]any{"type": "boolean"}
	case t.Kind() == reflect.String:
		return map[string]any{"type": "string"}
	}
	properties := map[string]any{}
	for _, field := range reflect.VisibleFields(t) { // also those of the structs that it embeds
		if field.Anonymous {
			continue
		}
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		property := schemaOf(field.Type, schemas)
		if text := field.Tag.Get("doc"); text != "" {
			property["description"] = text
		}
		properties[name] = property
	}
	schemas[t.Name()] = map[string]any{"type": "object", "properties": properties}
	return map[string]any{"$ref": "#/components/schemas/" + t.Name()}
}
