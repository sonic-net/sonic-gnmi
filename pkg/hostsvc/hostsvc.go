// Package hostsvc defines the operations gNMI and gNOI handlers need from the
// SONiC host. Handlers depend on these narrow interfaces instead of a concrete
// transport, so an operation can move from the host service to an in-process
// implementation without changing its callers.
package hostsvc

// ConfigSaver persists the running configuration.
type ConfigSaver interface {
	ConfigSave(fileName string) error
}

// ServiceController stops and restarts host services.
type ServiceController interface {
	StopService(service string) error
	RestartService(service string) error
}

// ImageActivator selects the SONiC image used on next boot.
type ImageActivator interface {
	ActivateImage(image string) error
}

// OSInstaller drives the OS install workflow. Request and response are JSON.
type OSInstaller interface {
	InstallOS(req string) (string, error)
}

// Resetter performs a factory reset. Request and response are JSON.
type Resetter interface {
	FactoryReset(req string) (string, error)
}

// Healthz serves the healthz component operations. Requests and responses are JSON.
type Healthz interface {
	HealthzAck(req string) (string, error)
	HealthzCheck(req string) (string, error)
	HealthzCollect(req string) (string, error)
}

// Services groups the host operations available to the server.
type Services struct {
	ConfigSaver       ConfigSaver
	ServiceController ServiceController
	ImageActivator    ImageActivator
	OSInstaller       OSInstaller
	Resetter          Resetter
	Healthz           Healthz
}
