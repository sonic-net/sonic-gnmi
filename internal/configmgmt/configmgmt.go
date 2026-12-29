// Package configmgmt holds the request rules for the SonicService ConfigSave
// and ConfigReload RPCs. The host-side work is done by an injected Backend.
package configmgmt

import (
	"encoding/json"
	"errors"
)

// DefaultConfigDBPath is the startup configuration file ConfigSave writes.
const DefaultConfigDBPath = "/etc/sonic/config_db.json"

// ErrInvalidConfig is returned when an inline reload payload is not a
// non-empty JSON object.
var ErrInvalidConfig = errors.New("config_json must be a non-empty JSON object")

// Backend performs config save and reload on the host.
type Backend interface {
	Save(path string) error
	Reload(configJSON string) error
}

// DecodeArgs decodes a JSON request argument into req. An empty argument
// leaves req unchanged.
func DecodeArgs(args string, req interface{}) error {
	if args == "" {
		return nil
	}
	return json.Unmarshal([]byte(args), req)
}

// ValidateReloadConfig accepts an empty value, which reloads from the startup
// file, or a non-empty JSON object. Everything else, including
// whitespace-only input, returns ErrInvalidConfig.
func ValidateReloadConfig(configJSON string) error {
	if configJSON == "" {
		return nil
	}
	var probe map[string]interface{}
	if err := json.Unmarshal([]byte(configJSON), &probe); err != nil || len(probe) == 0 {
		return ErrInvalidConfig
	}
	return nil
}

// Save persists the running configuration to DefaultConfigDBPath.
func Save(b Backend) error {
	return b.Save(DefaultConfigDBPath)
}

// Reload validates configJSON and, if it is valid, asks the backend to reload
// it. The backend is not called for an invalid payload.
func Reload(b Backend, configJSON string) error {
	if err := ValidateReloadConfig(configJSON); err != nil {
		return err
	}
	return b.Reload(configJSON)
}
