//go:build !pure

package hostsvc

import (
	ssc "github.com/sonic-net/sonic-gnmi/sonic_service_client"
)

// DBus implements every host operation by calling the SONiC host service over
// D-Bus. It opens a client for each call and closes it afterwards.
type DBus struct {
	newClient func() (ssc.Service, error)
}

var (
	_ ConfigSaver       = (*DBus)(nil)
	_ ServiceController = (*DBus)(nil)
	_ ImageActivator    = (*DBus)(nil)
	_ OSInstaller       = (*DBus)(nil)
	_ Resetter          = (*DBus)(nil)
	_ Healthz           = (*DBus)(nil)
)

// NewDBus returns a D-Bus backed implementation.
func NewDBus() *DBus {
	return &DBus{newClient: ssc.NewDbusClient}
}

// NewDBusServices returns Services with every operation backed by D-Bus.
func NewDBusServices() Services {
	d := NewDBus()
	return Services{
		ConfigSaver:       d,
		ServiceController: d,
		ImageActivator:    d,
		OSInstaller:       d,
		Resetter:          d,
		Healthz:           d,
	}
}

// do runs fn with a fresh client. A client creation error is returned as is.
func (d *DBus) do(fn func(ssc.Service) error) error {
	sc, err := d.newClient()
	if err != nil {
		return err
	}
	defer sc.Close()
	return fn(sc)
}

// doString is do for calls that also return a string.
func (d *DBus) doString(fn func(ssc.Service) (string, error)) (string, error) {
	var out string
	err := d.do(func(sc ssc.Service) error {
		var err error
		out, err = fn(sc)
		return err
	})
	return out, err
}

func (d *DBus) ConfigSave(fileName string) error {
	return d.do(func(sc ssc.Service) error { return sc.ConfigSave(fileName) })
}

func (d *DBus) StopService(service string) error {
	return d.do(func(sc ssc.Service) error { return sc.StopService(service) })
}

func (d *DBus) RestartService(service string) error {
	return d.do(func(sc ssc.Service) error { return sc.RestartService(service) })
}

func (d *DBus) ActivateImage(image string) error {
	return d.do(func(sc ssc.Service) error { return sc.ActivateImage(image) })
}

func (d *DBus) InstallOS(req string) (string, error) {
	return d.doString(func(sc ssc.Service) (string, error) { return sc.InstallOS(req) })
}

func (d *DBus) FactoryReset(req string) (string, error) {
	return d.doString(func(sc ssc.Service) (string, error) { return sc.FactoryReset(req) })
}

func (d *DBus) HealthzAck(req string) (string, error) {
	return d.doString(func(sc ssc.Service) (string, error) { return sc.HealthzAck(req) })
}

func (d *DBus) HealthzCheck(req string) (string, error) {
	return d.doString(func(sc ssc.Service) (string, error) { return sc.HealthzCheck(req) })
}

func (d *DBus) HealthzCollect(req string) (string, error) {
	return d.doString(func(sc ssc.Service) (string, error) { return sc.HealthzCollect(req) })
}
