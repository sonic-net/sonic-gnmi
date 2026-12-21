// Package gnmiconfig loads the gNMI server configuration file.
package gnmiconfig

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"

	"gopkg.in/yaml.v3"

	"github.com/sonic-net/sonic-gnmi/pkg/ipdenylist"
)

// DefaultPath is the configuration file the server reads at startup.
const DefaultPath = "/etc/sonic/gnmi.yaml"

const supportedVersion = 1

// Config holds the settings read from the configuration file.
type Config struct {
	// WriteDenylist is nil when no CIDRs are configured.
	WriteDenylist *ipdenylist.Policy
	// UnknownKeys lists top-level keys that were ignored, so a file written for
	// a newer server still loads.
	UnknownKeys []string
}

type fileConfig struct {
	Version *int `yaml:"version"`
	// Pointers keep null entries, which yaml.v3 would otherwise drop.
	WriteDenyCIDRs []*string `yaml:"write_deny_cidrs"`
}

var knownKeys = map[string]bool{
	"version":          true,
	"write_deny_cidrs": true,
}

// Load reads and validates the configuration file at path. File read errors
// are returned unwrapped, so callers can detect a missing file with
// errors.Is(err, os.ErrNotExist).
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	config, err := parse(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return config, nil
}

func parse(data []byte) (*Config, error) {
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	var doc yaml.Node
	if err := decoder.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("missing version")
		}
		return nil, err
	}
	var extra yaml.Node
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			return nil, errors.New("multiple YAML documents are not allowed")
		}
		return nil, err
	}
	if len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, errors.New("top level must be a mapping")
	}
	root := doc.Content[0]

	var file fileConfig
	if err := root.Decode(&file); err != nil {
		return nil, err
	}
	if file.Version == nil {
		return nil, errors.New("missing version")
	}
	if *file.Version != supportedVersion {
		return nil, fmt.Errorf("unsupported version %d", *file.Version)
	}
	cidrs := make([]string, 0, len(file.WriteDenyCIDRs))
	for _, cidr := range file.WriteDenyCIDRs {
		if cidr == nil {
			return nil, errors.New("write_deny_cidrs: null entry")
		}
		cidrs = append(cidrs, *cidr)
	}
	denylist, err := ipdenylist.New(cidrs)
	if err != nil {
		return nil, fmt.Errorf("write_deny_cidrs: %w", err)
	}

	config := &Config{WriteDenylist: denylist}
	for i := 0; i+1 < len(root.Content); i += 2 {
		if key := root.Content[i].Value; !knownKeys[key] {
			config.UnknownKeys = append(config.UnknownKeys, key)
		}
	}
	return config, nil
}
