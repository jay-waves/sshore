// Package workerargs encodes ordered worker command-line arguments from structs.
package workerargs

import (
	"fmt"
	"reflect"
	"strings"
)

// Encode appends fields tagged with arg to a worker argv. Fields are emitted in
// declaration order. Strings emit a flag and value, booleans emit a switch when
// true, and []string fields tagged with "REPEAT" emit one flag/value pair per
// item. A []string field tagged with "APPEND" emits a separator and tail. A
// string tagged with "NOT NULL" must not be empty.
func Encode(value any) ([]string, error) {
	t := reflect.TypeOf(value)
	v := reflect.ValueOf(value)
	if t == nil {
		return nil, fmt.Errorf("worker args must be a struct")
	}
	for t.Kind() == reflect.Pointer {
		if v.IsNil() {
			return nil, fmt.Errorf("worker args must not be nil")
		}
		t, v = t.Elem(), v.Elem()
	}
	if t.Kind() != reflect.Struct {
		return nil, fmt.Errorf("worker args must be a struct, got %s", t.Kind())
	}

	var args []string
	for i := range t.NumField() {
		field := t.Field(i)
		tag := field.Tag.Get("arg")
		if tag == "" || tag == "-" {
			continue
		}
		parts := strings.Split(tag, ",")
		name := parts[0]
		if name == "" {
			return nil, fmt.Errorf("%s: empty arg tag", field.Name)
		}
		required, repeat, appendTail := false, false, false
		for _, option := range parts[1:] {
			switch strings.TrimSpace(option) {
			case "NOT NULL":
				required = true
			case "REPEAT":
				repeat = true
			case "APPEND":
				appendTail = true
			default:
				return nil, fmt.Errorf("%s: unknown arg tag option %q", field.Name, option)
			}
		}
		value := v.Field(i)
		switch value.Kind() {
		case reflect.String:
			if repeat || appendTail {
				return nil, fmt.Errorf("%s: list tag option is not valid for string", field.Name)
			}
			if required && value.Len() == 0 {
				return nil, fmt.Errorf("%s is required", field.Name)
			}
			if value.Len() != 0 {
				args = append(args, name, value.String())
			}
		case reflect.Bool:
			if required || repeat || appendTail {
				return nil, fmt.Errorf("%s: tag option is not valid for bool", field.Name)
			}
			if value.Bool() {
				args = append(args, name)
			}
		case reflect.Slice:
			if value.Type().Elem().Kind() != reflect.String || repeat == appendTail || required {
				return nil, fmt.Errorf("%s: slices require exactly one of REPEAT or APPEND", field.Name)
			}
			if value.Len() != 0 {
				if appendTail {
					args = append(args, name)
				}
				for j := range value.Len() {
					if repeat {
						args = append(args, name)
					}
					args = append(args, value.Index(j).String())
				}
			}
		default:
			return nil, fmt.Errorf("%s: unsupported arg field type %s", field.Name, value.Kind())
		}
	}
	return args, nil
}

// MustEncode is for fixed worker schemas whose values are guaranteed by the
// caller. It panics when the declaration or values violate that contract.
func MustEncode(value any) []string {
	args, err := Encode(value)
	if err != nil {
		panic(err)
	}
	return args
}
