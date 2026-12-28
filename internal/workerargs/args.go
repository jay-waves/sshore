// Package workerargs encodes ordered worker command-line arguments from structs.
package workerargs

import (
	"fmt"
	"reflect"
	"strings"
)

// Encode emits tagged fields in declaration order across consecutive structs.
func Encode(groups ...any) ([]string, error) {
	return Append(nil, groups...)
}

// Append adds worker options after an existing argv prefix. Empty strings and
// false switches are omitted. String slices repeat their flag, except that
// "--" introduces a literal command tail.
func Append(args []string, groups ...any) ([]string, error) {
	for _, group := range groups {
		var err error
		args, err = appendGroup(args, group)
		if err != nil {
			return nil, err
		}
	}
	return args, nil
}

func appendGroup(args []string, group any) ([]string, error) {
	v := reflect.ValueOf(group)
	for v.Kind() == reflect.Pointer {
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct {
		return nil, fmt.Errorf("worker args must be a struct, got %T", group)
	}
	t := v.Type()
	for i := range t.NumField() {
		field := t.Field(i)
		tag := field.Tag.Get("arg")
		if tag == "" || tag == "-" {
			continue
		}
		name, option, hasOption := strings.Cut(tag, ",")
		value := v.Field(i)
		if name == "" || (hasOption && (option != "required" || value.Kind() != reflect.String)) {
			return nil, fmt.Errorf("%s: invalid arg tag %q", field.Name, tag)
		}
		switch value.Kind() {
		case reflect.String:
			if value.Len() != 0 {
				args = append(args, name, value.String())
			} else if option == "required" {
				return nil, fmt.Errorf("%s is required", field.Name)
			}
		case reflect.Bool:
			if value.Bool() {
				args = append(args, name)
			}
		case reflect.Slice:
			if value.Type().Elem().Kind() != reflect.String {
				return nil, fmt.Errorf("%s: expected string slice", field.Name)
			}
			for j := range value.Len() {
				if j == 0 || name != "--" {
					args = append(args, name)
				}
				args = append(args, value.Index(j).String())
			}
		default:
			return nil, fmt.Errorf("%s: unsupported arg field type %s", field.Name, value.Kind())
		}
	}
	return args, nil
}
