package configmgmt

import (
	"errors"
	"testing"
)

type fakeBackend struct {
	saveCalls   int
	savePath    string
	reloadCalls int
	reloadJSON  string
	err         error
}

func (f *fakeBackend) Save(path string) error {
	f.saveCalls++
	f.savePath = path
	return f.err
}

func (f *fakeBackend) Reload(configJSON string) error {
	f.reloadCalls++
	f.reloadJSON = configJSON
	return f.err
}

func TestSave(t *testing.T) {
	b := &fakeBackend{}
	if err := Save(b); err != nil {
		t.Fatalf("Save() error = %v", err)
	}
	if b.saveCalls != 1 || b.savePath != DefaultConfigDBPath {
		t.Fatalf("backend Save calls = %d, path = %q; want 1, %q", b.saveCalls, b.savePath, DefaultConfigDBPath)
	}
}

func TestSaveBackendError(t *testing.T) {
	want := errors.New("save failed")
	b := &fakeBackend{err: want}
	if err := Save(b); !errors.Is(err, want) {
		t.Fatalf("Save() error = %v, want %v", err, want)
	}
}

func TestReloadPassesValidConfigUnchanged(t *testing.T) {
	for _, cfg := range []string{"", `{"FOO": {}}`, " {\"FOO\": {}}\n"} {
		b := &fakeBackend{}
		if err := Reload(b, cfg); err != nil {
			t.Fatalf("Reload(%q) error = %v", cfg, err)
		}
		if b.reloadCalls != 1 || b.reloadJSON != cfg {
			t.Fatalf("Reload(%q): backend calls = %d, payload = %q; want 1, unchanged", cfg, b.reloadCalls, b.reloadJSON)
		}
	}
}

func TestReloadRejectsInvalidConfigWithoutBackendCall(t *testing.T) {
	for _, cfg := range []string{" \n\t", "{not-json", `[]`, `"x"`, `42`, `null`, `{}`, ` { } `} {
		b := &fakeBackend{}
		if err := Reload(b, cfg); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("Reload(%q) error = %v, want ErrInvalidConfig", cfg, err)
		}
		if b.reloadCalls != 0 {
			t.Fatalf("Reload(%q): backend called %d times, want 0", cfg, b.reloadCalls)
		}
	}
}

func TestReloadBackendError(t *testing.T) {
	want := errors.New("reload failed")
	b := &fakeBackend{err: want}
	if err := Reload(b, ""); !errors.Is(err, want) {
		t.Fatalf("Reload() error = %v, want %v", err, want)
	}
}

func TestDecodeArgs(t *testing.T) {
	type input struct {
		ConfigJSON string `json:"config_json"`
	}
	type request struct {
		Input *input `json:"sonic-config-mgmt:input"`
	}

	req := &request{Input: &input{ConfigJSON: "unchanged"}}
	if err := DecodeArgs("", req); err != nil || req.Input.ConfigJSON != "unchanged" {
		t.Fatalf("DecodeArgs(\"\") = %v, config_json %q; want nil, unchanged", err, req.Input.ConfigJSON)
	}

	req = &request{}
	if err := DecodeArgs(`{"sonic-config-mgmt:input":{"config_json":"{}"}}`, req); err != nil {
		t.Fatalf("DecodeArgs(valid) error = %v", err)
	}
	if req.Input == nil || req.Input.ConfigJSON != "{}" {
		t.Fatalf("DecodeArgs(valid) = %#v, want config_json {}", req.Input)
	}

	for _, args := range []string{"{", "not-json", `{"sonic-config-mgmt:input":`} {
		if err := DecodeArgs(args, &request{}); err == nil {
			t.Fatalf("DecodeArgs(%q) error = nil, want an error", args)
		}
	}
}
