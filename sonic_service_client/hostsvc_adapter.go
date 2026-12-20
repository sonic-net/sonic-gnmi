package host_service

import (
	"github.com/sonic-net/sonic-gnmi/pkg/hostsvc"
)

// HostDBus implements every host operation by calling the SONiC host service over
// D-Bus. It opens a client for each call and closes it afterwards.
type HostDBus struct {
	newClient func() (Service, error)
}

var (
	_ hostsvc.ConfigSaver       = (*HostDBus)(nil)
	_ hostsvc.ServiceController = (*HostDBus)(nil)
	_ hostsvc.ImageActivator    = (*HostDBus)(nil)
	_ hostsvc.OSInstaller       = (*HostDBus)(nil)
	_ hostsvc.Resetter          = (*HostDBus)(nil)
	_ hostsvc.Healthz           = (*HostDBus)(nil)
)

// NewHostDBus returns a D-Bus backed implementation.
func NewHostDBus() *HostDBus {
	return &HostDBus{newClient: NewDbusClient}
}

// NewHostServices returns hostsvc.Services with every operation backed by D-Bus.
func NewHostServices() hostsvc.Services {
	d := NewHostDBus()
	return hostsvc.Services{
		ConfigSaver:       d,
		ServiceController: d,
		ImageActivator:    d,
		OSInstaller:       d,
		Resetter:          d,
		Healthz:           d,
	}
}

// do runs fn with a fresh client. A client creation error is returned as is.
func (d *HostDBus) do(fn func(Service) error) error {
	sc, err := d.newClient()
	if err != nil {
		return err
	}
	defer sc.Close()
	return fn(sc)
}

// doString is do for calls that also return a string.
func (d *HostDBus) doString(fn func(Service) (string, error)) (string, error) {
	var out string
	err := d.do(func(sc Service) error {
		var err error
		out, err = fn(sc)
		return err
	})
	return out, err
}

func (d *HostDBus) ConfigSave(fileName string) error {
	return d.do(func(sc Service) error { return sc.ConfigSave(fileName) })
}

func (d *HostDBus) StopService(service string) error {
	return d.do(func(sc Service) error { return sc.StopService(service) })
}

func (d *HostDBus) RestartService(service string) error {
	return d.do(func(sc Service) error { return sc.RestartService(service) })
}

func (d *HostDBus) ActivateImage(image string) error {
	return d.do(func(sc Service) error { return sc.ActivateImage(image) })
}

func (d *HostDBus) InstallOS(req string) (string, error) {
	return d.doString(func(sc Service) (string, error) { return sc.InstallOS(req) })
}

func (d *HostDBus) FactoryReset(req string) (string, error) {
	return d.doString(func(sc Service) (string, error) { return sc.FactoryReset(req) })
}

func (d *HostDBus) HealthzAck(req string) (string, error) {
	return d.doString(func(sc Service) (string, error) { return sc.HealthzAck(req) })
}

func (d *HostDBus) HealthzCheck(req string) (string, error) {
	return d.doString(func(sc Service) (string, error) { return sc.HealthzCheck(req) })
}

func (d *HostDBus) HealthzCollect(req string) (string, error) {
	return d.doString(func(sc Service) (string, error) { return sc.HealthzCollect(req) })
}
