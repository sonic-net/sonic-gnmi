// Package openconfig keeps the translib-backed path normalizer out of the
// core policy package so that package tests need no SONiC build.
package openconfig

import (
	"fmt"
	"strings"

	pathutil "github.com/Azure/sonic-mgmt-common/translib/path"
	gnmipb "github.com/openconfig/gnmi/proto/gnmi"
)

// Normalize validates an OpenConfig path and canonicalizes redundant
// module qualifiers, because translib accepts them at every element and all
// spellings must match one policy path.
func Normalize(path *gnmipb.Path) error {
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
	return nil
}
