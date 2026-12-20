//go:build !pure

package hostsvc

import (
	"errors"
	"testing"

	ssc "github.com/sonic-net/sonic-gnmi/sonic_service_client"
)

// recordingClient records calls and returns a configurable error.
type recordingClient struct {
	ssc.FakeClient
	calls  []string
	err    error
	closed int
}

func (r *recordingClient) Close() error { r.closed++; return nil }
func (r *recordingClient) ConfigSave(f string) error {
	r.calls = append(r.calls, "ConfigSave:"+f)
	return r.err
}
func (r *recordingClient) StopService(s string) error {
	r.calls = append(r.calls, "StopService:"+s)
	return r.err
}
func (r *recordingClient) RestartService(s string) error {
	r.calls = append(r.calls, "RestartService:"+s)
	return r.err
}
func (r *recordingClient) ActivateImage(i string) error {
	r.calls = append(r.calls, "ActivateImage:"+i)
	return r.err
}
func (r *recordingClient) InstallOS(q string) (string, error) {
	r.calls = append(r.calls, "InstallOS:"+q)
	return "install-resp", r.err
}
func (r *recordingClient) FactoryReset(q string) (string, error) {
	r.calls = append(r.calls, "FactoryReset:"+q)
	return "reset-resp", r.err
}
func (r *recordingClient) HealthzAck(q string) (string, error) {
	r.calls = append(r.calls, "HealthzAck:"+q)
	return "ack-resp", r.err
}
func (r *recordingClient) HealthzCheck(q string) (string, error) {
	r.calls = append(r.calls, "HealthzCheck:"+q)
	return "check-resp", r.err
}
func (r *recordingClient) HealthzCollect(q string) (string, error) {
	r.calls = append(r.calls, "HealthzCollect:"+q)
	return "collect-resp", r.err
}

func newTestDBus(c ssc.Service, err error) *DBus {
	return &DBus{newClient: func() (ssc.Service, error) { return c, err }}
}

func TestDBusDelegatesAndCloses(t *testing.T) {
	rc := &recordingClient{}
	d := newTestDBus(rc, nil)

	if err := d.ConfigSave("/etc/sonic/config_db.json"); err != nil {
		t.Fatal(err)
	}
	if err := d.StopService("snmp"); err != nil {
		t.Fatal(err)
	}
	if err := d.RestartService("snmp"); err != nil {
		t.Fatal(err)
	}
	if err := d.ActivateImage("img"); err != nil {
		t.Fatal(err)
	}
	strCalls := []struct {
		name string
		fn   func(string) (string, error)
		want string
	}{
		{"InstallOS", d.InstallOS, "install-resp"},
		{"FactoryReset", d.FactoryReset, "reset-resp"},
		{"HealthzAck", d.HealthzAck, "ack-resp"},
		{"HealthzCheck", d.HealthzCheck, "check-resp"},
		{"HealthzCollect", d.HealthzCollect, "collect-resp"},
	}
	for _, c := range strCalls {
		got, err := c.fn("req")
		if err != nil || got != c.want {
			t.Errorf("%s = %q, %v; want %q, nil", c.name, got, err, c.want)
		}
	}

	want := []string{
		"ConfigSave:/etc/sonic/config_db.json", "StopService:snmp", "RestartService:snmp",
		"ActivateImage:img", "InstallOS:req", "FactoryReset:req",
		"HealthzAck:req", "HealthzCheck:req", "HealthzCollect:req",
	}
	if len(rc.calls) != len(want) {
		t.Fatalf("calls = %v, want %v", rc.calls, want)
	}
	for i := range want {
		if rc.calls[i] != want[i] {
			t.Errorf("call %d = %q, want %q", i, rc.calls[i], want[i])
		}
	}
	if rc.closed != len(want) {
		t.Errorf("closed %d times, want %d", rc.closed, len(want))
	}
}

func TestDBusReturnsErrorsUnchanged(t *testing.T) {
	createErr := errors.New("Fail Create")
	d := newTestDBus(nil, createErr)
	if err := d.ConfigSave("f"); err != createErr {
		t.Errorf("ConfigSave create error = %v, want %v", err, createErr)
	}
	if _, err := d.InstallOS("r"); err != createErr {
		t.Errorf("InstallOS create error = %v, want %v", err, createErr)
	}

	callErr := errors.New("Fail Send")
	rc := &recordingClient{err: callErr}
	d = newTestDBus(rc, nil)
	if err := d.StopService("s"); err != callErr {
		t.Errorf("StopService error = %v, want %v", err, callErr)
	}
	if _, err := d.HealthzCheck("r"); err != callErr {
		t.Errorf("HealthzCheck error = %v, want %v", err, callErr)
	}
	if rc.closed != 2 {
		t.Errorf("closed %d times, want 2", rc.closed)
	}
}

func TestNewDBusServicesPopulatesAll(t *testing.T) {
	s := NewDBusServices()
	if s.ConfigSaver == nil || s.ServiceController == nil || s.ImageActivator == nil ||
		s.OSInstaller == nil || s.Resetter == nil || s.Healthz == nil {
		t.Errorf("NewDBusServices left a field nil: %+v", s)
	}
}
