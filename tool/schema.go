package tool

import (
	"encoding"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
)

// schema is the part of JSON Schema that Go structs need.
type schema struct {
	Type        string `json:"type"`
	Description string `json:"description,omitempty"`

	Properties map[string]*schema `json:"properties,omitempty"` // objects
	Required   []string           `json:"required,omitempty"`
	// Additional is false for structs and a schema for the values of maps.
	Additional any `json:"additionalProperties,omitempty"`

	Items *schema `json:"items,omitempty"` // arrays
}

var (
	jsonUnmarshaler = reflect.TypeFor[json.Unmarshaler]()
	textUnmarshaler = reflect.TypeFor[encoding.TextUnmarshaler]()
)

// schemaFor describes t. parents holds the structs around it.
func schemaFor(t reflect.Type, parents ...reflect.Type) (*schema, error) {
	if t.Kind() == reflect.Pointer {
		return schemaFor(t.Elem(), parents...)
	}
	if p := reflect.PointerTo(t); p.Implements(jsonUnmarshaler) || p.Implements(textUnmarshaler) {
		return nil, fmt.Errorf("%v decodes itself, so its schema is not known", t)
	}
	switch t.Kind() {
	case reflect.String:
		return &schema{Type: "string"}, nil
	case reflect.Bool:
		return &schema{Type: "boolean"}, nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return &schema{Type: "integer"}, nil
	case reflect.Float32, reflect.Float64:
		return &schema{Type: "number"}, nil
	case reflect.Slice:
		if t.Elem().Kind() == reflect.Uint8 {
			return nil, fmt.Errorf("%v is not supported, use a string", t)
		}
		items, err := schemaFor(t.Elem(), parents...)
		if err != nil {
			return nil, err
		}
		return &schema{Type: "array", Items: items}, nil
	case reflect.Map:
		if t.Key().Kind() != reflect.String {
			return nil, fmt.Errorf("%v needs string keys", t)
		}
		values, err := schemaFor(t.Elem(), parents...)
		if err != nil {
			return nil, err
		}
		return &schema{Type: "object", Additional: values}, nil
	case reflect.Struct:
		return structSchema(t, parents)
	default:
		return nil, fmt.Errorf("%v is not supported", t)
	}
}

func structSchema(t reflect.Type, parents []reflect.Type) (*schema, error) {
	if slices.Contains(parents, t) {
		return nil, fmt.Errorf("%v contains itself", t)
	}
	parents = append(slices.Clip(parents), t)
	s := &schema{Type: "object", Properties: map[string]*schema{}, Additional: false}
	for i := range t.NumField() {
		f := t.Field(i)
		tag := f.Tag.Get("json")
		if tag == "-" || (!f.IsExported() && !f.Anonymous) {
			continue
		}
		if f.Anonymous {
			return nil, fmt.Errorf("%v embeds %v, which is not supported", t, f.Type)
		}
		name, options, _ := strings.Cut(tag, ",")
		if name == "" {
			name = f.Name
		}
		if s.Properties[name] != nil {
			return nil, fmt.Errorf("%v has two fields named %q", t, name)
		}
		optional := false
		for option := range strings.SplitSeq(options, ",") {
			switch option {
			case "omitempty", "omitzero":
				optional = true
			case "string":
				return nil, fmt.Errorf("%v.%s: the json option \"string\" is not supported", t, f.Name)
			}
		}
		field, err := schemaFor(f.Type, parents...)
		if err != nil {
			return nil, fmt.Errorf("%v.%s: %w", t, f.Name, err)
		}
		field.Description = f.Tag.Get("desc")
		s.Properties[name] = field
		if !optional {
			s.Required = append(s.Required, name)
		}
	}
	return s, nil
}

// check finds what encoding/json would let through: fields that are missing,
// null, unknown or spelled with other capitals. It leaves mismatched types to
// encoding/json. v is a decoded JSON value and path is where it was found.
func (s *schema) check(v any, path string) error {
	switch v := v.(type) {
	case nil:
		return fmt.Errorf("%s must not be null", path)
	case []any:
		if s.Items == nil {
			return nil
		}
		for i, item := range v {
			if err := s.Items.check(item, fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
	case map[string]any:
		return s.checkObject(v, path)
	}
	return nil
}

func (s *schema) checkObject(v map[string]any, path string) error {
	if s.Type != "object" {
		return nil
	}
	at := func(name string) string {
		if path == "" {
			return name
		}
		return path + "." + name
	}
	for _, name := range s.Required {
		if _, ok := v[name]; !ok {
			return fmt.Errorf("%s is required", at(name))
		}
	}
	names := make([]string, 0, len(v))
	for name := range v {
		names = append(names, name)
	}
	slices.Sort(names) // the message must not depend on map order
	for _, name := range names {
		field := s.Properties[name]
		if values, ok := s.Additional.(*schema); ok {
			field = values
		}
		if field == nil {
			return fmt.Errorf("%s is not a known field", at(name))
		}
		// As in encoding/json, null leaves an optional field at its zero value.
		if v[name] == nil && s.Properties[name] != nil && !slices.Contains(s.Required, name) {
			continue
		}
		if err := field.check(v[name], at(name)); err != nil {
			return err
		}
	}
	return nil
}
