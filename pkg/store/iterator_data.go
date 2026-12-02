package store

import (
	"encoding"
	"encoding/json"
	"fmt"
	"reflect"
	"sync"
)

var (
	jsonMarshalerType   = reflect.TypeFor[json.Marshaler]()
	jsonUnmarshalerType = reflect.TypeFor[json.Unmarshaler]()
	textMarshalerType   = reflect.TypeFor[encoding.TextMarshaler]()
	textUnmarshalerType = reflect.TypeFor[encoding.TextUnmarshaler]()
	iteratorTypeChecks  sync.Map
)

func validateIteratorDataType(t reflect.Type) error {
	if t == nil {
		return nil
	}
	if cached, ok := iteratorTypeChecks.Load(t); ok {
		return cached.(iteratorTypeResult).err
	}
	err := checkIteratorDataType(t, make(map[reflect.Type]bool))
	iteratorTypeChecks.Store(t, iteratorTypeResult{err: err})
	return err
}

type iteratorTypeResult struct{ err error }

func checkIteratorDataType(t reflect.Type, visited map[reflect.Type]bool) error {
	if visited[t] {
		return nil
	}
	visited[t] = true
	for _, codec := range []reflect.Type{jsonMarshalerType, jsonUnmarshalerType, textMarshalerType, textUnmarshalerType} {
		if t.Implements(codec) || (t.Kind() != reflect.Pointer && reflect.PointerTo(t).Implements(codec)) {
			return fmt.Errorf("store: iterator data type %s uses a custom JSON or text codec", t)
		}
	}
	switch t.Kind() {
	case reflect.Pointer, reflect.Array, reflect.Slice:
		return checkIteratorDataType(t.Elem(), visited)
	case reflect.Map:
		if err := checkIteratorDataType(t.Key(), visited); err != nil {
			return err
		}
		switch t.Key().Kind() {
		case reflect.String, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
			reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		default:
			return fmt.Errorf("store: iterator data type %s has a non-JSON map key", t)
		}
		return checkIteratorDataType(t.Elem(), visited)
	case reflect.Struct:
		for i := 0; i < t.NumField(); i++ {
			field := t.Field(i)
			if field.Tag.Get("json") == "-" {
				continue
			}
			if field.PkgPath != "" {
				ft := field.Type
				if ft.Kind() == reflect.Pointer {
					ft = ft.Elem()
				}
				if !field.Anonymous || ft.Kind() != reflect.Struct {
					continue
				}
			}
			if err := checkIteratorDataType(field.Type, visited); err != nil {
				return fmt.Errorf("field %s.%s: %w", t, field.Name, err)
			}
		}
	case reflect.Interface:
		if t.NumMethod() != 0 {
			return fmt.Errorf("store: iterator data type %s is a non-empty interface", t)
		}
	case reflect.Bool, reflect.String, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64:
	default:
		return fmt.Errorf("store: iterator data type %s is not JSON data", t)
	}
	return nil
}
