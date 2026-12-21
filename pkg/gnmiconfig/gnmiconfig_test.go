package gnmiconfig

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func writeFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "gnmi.yaml")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoad(t *testing.T) {
	config, err := Load(writeFile(t, `
version: 1
write_deny_cidrs:
  - 192.0.2.0/24
  - 2001:db8::/32
future_setting: true
future_section:
  enabled: true
`))
	if err != nil {
		t.Fatal(err)
	}
	for ip, want := range map[string]bool{"192.0.2.1": true, "2001:db8::1": true, "198.51.100.1": false} {
		if got := config.WriteDenylist.Denies(&net.TCPAddr{IP: net.ParseIP(ip)}); got != want {
			t.Errorf("Denies(%s) = %t, want %t", ip, got, want)
		}
	}
	if want := []string{"future_setting", "future_section"}; !reflect.DeepEqual(config.UnknownKeys, want) {
		t.Errorf("UnknownKeys = %v, want %v", config.UnknownKeys, want)
	}
}

func TestLoadWithoutCIDRs(t *testing.T) {
	for _, content := range []string{"version: 1\n", "version: 1\nwrite_deny_cidrs: []\n", "version: 1\nwrite_deny_cidrs:\n"} {
		config, err := Load(writeFile(t, content))
		if err != nil {
			t.Fatalf("Load(%q): %v", content, err)
		}
		if config.WriteDenylist != nil || len(config.UnknownKeys) != 0 {
			t.Errorf("Load(%q) = %+v, want empty config", content, config)
		}
	}
}

func TestLoadErrors(t *testing.T) {
	for _, tt := range []struct {
		name    string
		content string
		wantErr string
	}{
		{"empty file", "", "missing version"},
		{"comments only", "# nothing\n", "missing version"},
		{"missing version", "write_deny_cidrs: [192.0.2.0/24]\n", "missing version"},
		{"unsupported version", "version: 2\n", "unsupported version 2"},
		{"non-integer version", "version: one\n", "cannot unmarshal"},
		{"invalid CIDR", "version: 1\nwrite_deny_cidrs: [192.0.2.0/33]\n", "write_deny_cidrs"},
		{"null CIDR", "version: 1\nwrite_deny_cidrs: [192.0.2.0/24, ~]\n", "write_deny_cidrs: null entry"},
		{"empty list item", "version: 1\nwrite_deny_cidrs:\n  -\n", "write_deny_cidrs: null entry"},
		{"CIDRs as string", "version: 1\nwrite_deny_cidrs: 192.0.2.0/24,2001:db8::/32\n", "cannot unmarshal"},
		{"duplicate key", "version: 1\nversion: 1\n", "already defined"},
		{"top-level list", "- version: 1\n", "top level must be a mapping"},
		{"malformed YAML", "version: [1\n", "did not find expected"},
		{"multiple documents", "version: 1\n---\nversion: 1\n", "multiple YAML documents"},
		{"malformed second document", "version: 1\n---\nversion: [1\n", "did not find expected"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := writeFile(t, tt.content)
			config, err := Load(path)
			if err == nil || config != nil {
				t.Fatalf("Load = %+v, %v; want error", config, err)
			}
			if !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("error %q does not mention %q and %q", err, path, tt.wantErr)
			}
		})
	}
}

func TestLoadMissingFile(t *testing.T) {
	_, err := Load(filepath.Join(t.TempDir(), "missing.yaml"))
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Load error = %v, want os.ErrNotExist", err)
	}
}
