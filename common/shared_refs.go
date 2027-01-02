package common

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/grafana/sobek"
)

var sobekProgramType = reflect.TypeOf(sobek.Program{})

// ResolveSharedRefs expands projects[].authRef and projects[].networkDefaultsRef
// against config.shared into independent deep copies on each project, then clears
// the ref fields so resolution is idempotent and serialized configs stay reloadable.
// It runs before LegacyTranslateFn, SetDefaults, and Validate.
func (c *Config) ResolveSharedRefs() error {
	if c == nil {
		return nil
	}

	for i, p := range c.Projects {
		if p == nil {
			continue
		}
		label := fmt.Sprintf("projects[%d]", i)
		if p.Id != "" {
			label = fmt.Sprintf("project '%s'", p.Id)
		}

		if p.AuthRef != "" {
			if p.Auth != nil {
				return fmt.Errorf("%s: auth and authRef cannot both be set", label)
			}
			if strings.TrimSpace(p.AuthRef) == "" {
				return fmt.Errorf("%s: authRef must not be blank", label)
			}
			var authMap map[string]*AuthConfig
			if c.Shared != nil {
				authMap = c.Shared.Auth
			}
			entry, exists := authMap[p.AuthRef]
			if !exists {
				return fmt.Errorf("%s: authRef '%s' not found in shared.auth (available: %s)", label, p.AuthRef, availableSharedKeys(authMap))
			}
			if entry == nil {
				return fmt.Errorf("%s: shared.auth['%s'] is empty", label, p.AuthRef)
			}
			p.Auth = deepClone(entry)
			p.AuthRef = ""
		}

		if p.NetworkDefaultsRef != "" {
			if p.NetworkDefaults != nil {
				return fmt.Errorf("%s: networkDefaults and networkDefaultsRef cannot both be set", label)
			}
			if strings.TrimSpace(p.NetworkDefaultsRef) == "" {
				return fmt.Errorf("%s: networkDefaultsRef must not be blank", label)
			}
			var ndMap map[string]*NetworkDefaults
			if c.Shared != nil {
				ndMap = c.Shared.NetworkDefaults
			}
			entry, exists := ndMap[p.NetworkDefaultsRef]
			if !exists {
				return fmt.Errorf("%s: networkDefaultsRef '%s' not found in shared.networkDefaults (available: %s)", label, p.NetworkDefaultsRef, availableSharedKeys(ndMap))
			}
			if entry == nil {
				return fmt.Errorf("%s: shared.networkDefaults['%s'] is empty", label, p.NetworkDefaultsRef)
			}
			p.NetworkDefaults = deepClone(entry)
			p.NetworkDefaultsRef = ""
		}
	}

	return nil
}

func availableSharedKeys[T any](m map[string]T) string {
	if len(m) == 0 {
		return "none defined"
	}
	return strings.Join(slices.Sorted(maps.Keys(m)), ", ")
}

// deepClone returns an independent deep copy of src without invoking custom
// MarshalJSON/MarshalYAML methods (which redact secrets) while preserving
// unexported value fields (such as explicit-false tracking flags).
func deepClone[T any](src *T) *T {
	if src == nil {
		return nil
	}
	return deepCloneValue(reflect.ValueOf(src)).Interface().(*T)
}

func deepCloneValue(v reflect.Value) reflect.Value {
	if !v.IsValid() {
		return v
	}
	switch v.Kind() {
	case reflect.Ptr:
		if v.IsNil() {
			return reflect.Zero(v.Type())
		}
		if v.Type().Elem() == sobekProgramType {
			return v
		}
		dst := reflect.New(v.Type().Elem())
		dst.Elem().Set(deepCloneValue(v.Elem()))
		return dst
	case reflect.Slice:
		if v.IsNil() {
			return reflect.Zero(v.Type())
		}
		dst := reflect.MakeSlice(v.Type(), v.Len(), v.Len())
		for i := 0; i < v.Len(); i++ {
			dst.Index(i).Set(deepCloneValue(v.Index(i)))
		}
		return dst
	case reflect.Map:
		if v.IsNil() {
			return reflect.Zero(v.Type())
		}
		dst := reflect.MakeMapWithSize(v.Type(), v.Len())
		iter := v.MapRange()
		for iter.Next() {
			dst.SetMapIndex(deepCloneValue(iter.Key()), deepCloneValue(iter.Value()))
		}
		return dst
	case reflect.Array:
		dst := reflect.New(v.Type()).Elem()
		for i := 0; i < v.Len(); i++ {
			dst.Index(i).Set(deepCloneValue(v.Index(i)))
		}
		return dst
	case reflect.Struct:
		dst := reflect.New(v.Type()).Elem()
		// Shallow copy first to preserve unexported value fields (e.g.
		// ConsensusPolicyConfig.fireAndForgetSet, HedgePolicyConfig.skipOnRetrySet).
		dst.Set(v)
		t := v.Type()
		for i := 0; i < v.NumField(); i++ {
			if !t.Field(i).IsExported() {
				continue
			}
			dst.Field(i).Set(deepCloneValue(v.Field(i)))
		}
		return dst
	case reflect.Interface:
		if v.IsNil() {
			return reflect.Zero(v.Type())
		}
		return deepCloneValue(v.Elem())
	default:
		return v
	}
}
