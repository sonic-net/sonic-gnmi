package gnmi

import (
	"fmt"
	"reflect"
	"strings"

	"github.com/Azure/sonic-mgmt-common/translib/ocbinds"
	pathutil "github.com/Azure/sonic-mgmt-common/translib/path"
	gnmipb "github.com/openconfig/gnmi/proto/gnmi"
	"github.com/openconfig/ygot/ygot"
	"github.com/openconfig/ygot/ytypes"
	"github.com/sonic-net/sonic-gnmi/internal/configpathz"
)

// normalizeOpenConfigPath validates an OpenConfig path and canonicalizes redundant
// module qualifiers, because translib accepts them at every element and all
// spellings must match one policy path.
func normalizeOpenConfigPath(path *gnmipb.Path) error {
	if path.GetTarget() != "" || (path.GetOrigin() != "" && path.GetOrigin() != "openconfig") {
		return fmt.Errorf("only OpenConfig paths without a target are supported")
	}
	if len(path.GetElem()) == 0 {
		return nil
	}
	for _, elem := range path.GetElem() {
		if strings.Count(elem.GetName(), ":") > 1 {
			return fmt.Errorf("invalid OpenConfig module prefix")
		}
	}
	if err := pathutil.NewPathValidator(&pathutil.AppendModulePrefix{}).Validate(path); err != nil {
		return err
	}
	module := ""
	for _, elem := range path.GetElem() {
		if next, name, ok := strings.Cut(elem.GetName(), ":"); ok {
			if next == module {
				elem.Name = name
			}
			module = next
		}
	}
	return canonicalizeKeys(path)
}

// canonicalizeKeys rewrites each non-wildcard key to the form translib matches
// on. A key with no canonical form here (a union) is an error, not text.
func canonicalizeKeys(path *gnmipb.Path) error {
	st := reflect.TypeOf(ocbinds.Device{})
	for _, elem := range path.GetElem() {
		name := elem.GetName()
		name = name[strings.LastIndex(name, ":")+1:]
		field, ok := fieldByPath(st, name)
		if !ok {
			return fmt.Errorf("unknown path element %q", elem.GetName())
		}
		t := field.Type
		if t.Kind() == reflect.Map {
			t = t.Elem()
		}
		if t.Kind() != reflect.Ptr || t.Elem().Kind() != reflect.Struct {
			continue
		}
		st = t.Elem()
		for key, value := range elem.GetKey() {
			if value == "*" {
				continue
			}
			keyField, ok := fieldByPath(st, key)
			if !ok {
				return fmt.Errorf("unknown key %q of %q", key, elem.GetName())
			}
			kt := keyField.Type
			if kt.Kind() == reflect.Ptr {
				kt = kt.Elem()
			}
			if key == "ip" && kt.Kind() == reflect.String {
				ip, err := configpathz.CanonicalIP(value)
				if err != nil {
					return fmt.Errorf("key %q of %q: %w", key, elem.GetName(), err)
				}
				elem.Key[key] = ip
				continue
			}
			parsed, err := ytypes.StringToType(kt, value)
			if err != nil {
				return fmt.Errorf("key %q of %q: %w", key, elem.GetName(), err)
			}
			if elem.Key[key], err = ygot.KeyValueAsString(parsed.Interface()); err != nil {
				return fmt.Errorf("key %q of %q: %w", key, elem.GetName(), err)
			}
		}
	}
	return nil
}

func fieldByPath(st reflect.Type, name string) (reflect.StructField, bool) {
	for i := 0; i < st.NumField(); i++ {
		f := st.Field(i)
		for _, p := range strings.Split(f.Tag.Get("path"), "|") {
			if p[strings.LastIndex(p, "/")+1:] == name {
				return f, true
			}
		}
	}
	return reflect.StructField{}, false
}
