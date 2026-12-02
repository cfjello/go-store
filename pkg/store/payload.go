package store

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strconv"
	"strings"

	"github.com/cfjello/go-store/pkg/dynReflect"
)

// PayloadObject exposes an object's payload without exposing its private fields.
// Set updates the object in memory; it must not write a store version.
type PayloadObject[T any] interface {
	Get() T
	Set(T) error
}

// PayloadDecodeError reports invalid JSON for a registered payload type.
type PayloadDecodeError struct {
	Key string
	Err error
}

func (e *PayloadDecodeError) Error() string {
	return fmt.Sprintf("decode payload for %q: %v", e.Key, e.Err)
}

func (e *PayloadDecodeError) Unwrap() error { return e.Err }

// GetTyped decodes one version into the caller's payload type.
func GetTyped[T any](s *Store, storeID, key string) (T, error) {
	var value T
	if s == nil {
		return value, fmt.Errorf("store: nil store")
	}
	_, err := s.Get(storeID, key, &value)
	return value, err
}

var errorType = reflect.TypeOf((*error)(nil)).Elem()

func payloadTypeID(t reflect.Type) string {
	if t == nil {
		return ""
	}
	if t.Name() != "" {
		return "named(" + strconv.Quote(t.PkgPath()) + "," + strconv.Quote(t.Name()) + ")"
	}
	switch t.Kind() {
	case reflect.Pointer, reflect.Slice:
		return t.Kind().String() + "(" + payloadTypeID(t.Elem()) + ")"
	case reflect.Array:
		return "array(" + strconv.Itoa(t.Len()) + "," + payloadTypeID(t.Elem()) + ")"
	case reflect.Map:
		return "map(" + payloadTypeID(t.Key()) + "," + payloadTypeID(t.Elem()) + ")"
	case reflect.Chan:
		return "chan(" + t.ChanDir().String() + "," + payloadTypeID(t.Elem()) + ")"
	case reflect.Struct:
		var fields []string
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			fields = append(fields, strconv.Quote(f.PkgPath)+":"+strconv.Quote(f.Name)+":"+strconv.Quote(string(f.Tag))+":"+strconv.FormatBool(f.Anonymous)+":"+payloadTypeID(f.Type))
		}
		return "struct(" + strings.Join(fields, ",") + ")"
	case reflect.Interface:
		var methods []string
		for i := 0; i < t.NumMethod(); i++ {
			m := t.Method(i)
			methods = append(methods, strconv.Quote(m.PkgPath)+":"+strconv.Quote(m.Name)+":"+payloadTypeID(m.Type))
		}
		return "interface(" + strings.Join(methods, ",") + ")"
	case reflect.Func:
		var parts []string
		for i := 0; i < t.NumIn(); i++ {
			parts = append(parts, payloadTypeID(t.In(i)))
		}
		parts = append(parts, "->")
		for i := 0; i < t.NumOut(); i++ {
			parts = append(parts, payloadTypeID(t.Out(i)))
		}
		return "func(" + strconv.FormatBool(t.IsVariadic()) + ":" + strings.Join(parts, ",") + ")"
	default:
		return t.Kind().String()
	}
}

// payloadMethods verifies the generic contract on a dynamically registered object.
func payloadMethods(obj any) (reflect.Value, reflect.Value, reflect.Type, error) {
	if obj == nil {
		return reflect.Value{}, reflect.Value{}, nil, fmt.Errorf("payload object is nil")
	}
	v := reflect.ValueOf(obj)
	if v.Kind() == reflect.Pointer && v.IsNil() {
		return reflect.Value{}, reflect.Value{}, nil, fmt.Errorf("payload object is nil")
	}
	get, set := v.MethodByName("Get"), v.MethodByName("Set")
	if !get.IsValid() || get.Type().NumIn() != 0 || get.Type().NumOut() != 1 {
		return reflect.Value{}, reflect.Value{}, nil, fmt.Errorf("%T must implement Get() T", obj)
	}
	t := get.Type().Out(0)
	if !set.IsValid() || set.Type().NumIn() != 1 || set.Type().In(0) != t ||
		set.Type().NumOut() != 1 || set.Type().Out(0) != errorType {
		return reflect.Value{}, reflect.Value{}, nil, fmt.Errorf("%T must implement Set(%s) error", obj, t)
	}
	return get, set, t, nil
}

func payloadOf(obj any) (any, reflect.Type, error) {
	get, _, t, err := payloadMethods(obj)
	if err != nil {
		return nil, nil, err
	}
	return get.Call(nil)[0].Interface(), t, nil
}

func (s *Store) registeredPayloadType(key string) (reflect.Type, error) {
	obj, ok := s.GetCache(key)
	if !ok {
		return nil, fmt.Errorf("store: object %q must be registered in this process", key)
	}
	_, _, t, err := payloadMethods(obj)
	if err != nil {
		return nil, fmt.Errorf("store: object %q: %w", key, err)
	}
	meta, err := s.GetMeta(key)
	if err != nil {
		return nil, err
	}
	if (meta.TypeID != "" && meta.TypeID != payloadTypeID(t)) ||
		!meta.TypeInfo.Equal(dynReflect.BuildTypeInfoFromType(t)) {
		return nil, fmt.Errorf("store: object %q has a different registered payload type", key)
	}
	return t, nil
}

func valueForPayload(obj any, t reflect.Type) (any, error) {
	if obj == nil {
		switch t.Kind() {
		case reflect.Interface, reflect.Pointer, reflect.Map, reflect.Slice:
			return nil, nil
		default:
			return nil, fmt.Errorf("nil is not assignable to %s", t)
		}
	}
	v := reflect.ValueOf(obj)
	if v.Type().AssignableTo(t) {
		return obj, nil
	}
	payload, gotType, err := payloadOf(obj)
	if err != nil {
		return nil, fmt.Errorf("payload has type %s, want %s", v.Type(), t)
	}
	if gotType != t {
		return nil, fmt.Errorf("payload has type %s, want %s", gotType, t)
	}
	return payload, nil
}

// DecodePayload decodes JSON into the registered Go payload type. Raw keys
// decode into ordinary JSON values; their readers choose the target type.
func (s *Store) DecodePayload(key string, data []byte) (any, error) {
	meta, err := s.GetMeta(key)
	if err != nil {
		return nil, err
	}
	var dest any = new(any)
	if !meta.Raw {
		t, err := s.registeredPayloadType(key)
		if err != nil {
			return nil, err
		}
		dest = reflect.New(t).Interface()
	}
	if err := json.Unmarshal(data, dest); err != nil {
		return nil, &PayloadDecodeError{Key: key, Err: err}
	}
	return reflect.ValueOf(dest).Elem().Interface(), nil
}
