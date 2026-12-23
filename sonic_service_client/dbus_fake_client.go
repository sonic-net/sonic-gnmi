package host_service

import (
	"context"
	"errors"
	"fmt"
)

// FakeClient is a mock implementation of the Service interface.
type FakeClient struct {
	CollectResponse     string
	Command             chan []string
	StartCheckResponse  string
	CheckStatusResponse string
	CheckError          error
}

const (
	FakeCheckJobID           = "fake-switch_20260101_000000000000"
	FakeCheckArtifactID      = "/tmp/dump/fake-switch_20260101_000000000000_techsupport.tar.gz"
	FakeCheckNPUArtifactID   = "/tmp/dump/fake-switch_20260101_000000000000_npu_techsupport.tar.gz"
	FakeCheckUdumpArtifactID = "/tmp/dump/fake-switch_20260101_000000000000_udump.tar.gz"

	FakeCheckJob = `{"job": "` + FakeCheckJobID + `", "artifacts": [` +
		`{"kind": "techsupport", "id": "` + FakeCheckArtifactID + `"}, ` +
		`{"kind": "npu_techsupport", "id": "` + FakeCheckNPUArtifactID + `"}, ` +
		`{"kind": "udump", "id": "` + FakeCheckUdumpArtifactID + `"}]}`
)

func (f *FakeClient) Close() error                         { return nil }
func (f *FakeClient) ConfigReload(fileName string) error   { return nil }
func (f *FakeClient) ConfigReplace(fileName string) error  { return nil }
func (f *FakeClient) ConfigSave(fileName string) error     { return nil }
func (f *FakeClient) ApplyPatchYang(fileName string) error { return nil }
func (f *FakeClient) ApplyPatchDb(fileName string) error   { return nil }
func (f *FakeClient) CreateCheckPoint(cpName string) error { return nil }
func (f *FakeClient) DeleteCheckPoint(cpName string) error { return nil }
func (f *FakeClient) StopService(service string) error     { return nil }
func (f *FakeClient) RestartService(service string) error  { return nil }
func (f *FakeClient) ActivateImage(image string) error     { return nil }
func (f *FakeClient) LoadDockerImage(image string) error   { return nil }
func (f *FakeClient) FactoryReset(cmd string) (string, error) {
	if cmd == "" {
		return "", errors.New("Previous reset is ongoing")
	}
	return cmd, nil
}
func (f *FakeClient) InstallOS(req string) (string, error) {
	if req == "" {
		return "", errors.New("invalid OS install request")
	}
	return req, nil
}

var _ Service = &FakeClient{}

// FakeClientWithError simulates failure in specific methods.
type FakeClientWithError struct {
	FakeClient
}

func (f *FakeClient) HealthzCheck(req string) (string, error) {
	if req == "" {
		return "", fmt.Errorf("request cannot be empty")
	}
	return "fake-check-success", nil
}

func (f *FakeClient) HealthzCollect(req string) (string, error) {
	if req == "" {
		return "", fmt.Errorf("request cannot be empty")
	}
	return "/tmp/dump/fake-collect-success", nil
}

func (f *FakeClientWithError) HealthzCollect(req string) (string, error) {
	return "", fmt.Errorf("dbus failure")
}

func (f *FakeClient) HealthzAck(req string) (string, error) {
	if req == "" {
		return "", fmt.Errorf("request cannot be empty")
	}
	return "fake-ack-success", nil
}

func (f *FakeClientWithError) HealthzAck(req string) (string, error) {
	return "", fmt.Errorf("simulated dbus error")
}

func (f *FakeClient) HealthzStartCheck(req string) (string, error) {
	if f.CheckError != nil {
		return "", f.CheckError
	}
	if req == "" {
		return "", fmt.Errorf("request cannot be empty")
	}
	if f.StartCheckResponse != "" {
		return f.StartCheckResponse, nil
	}
	return FakeCheckJob, nil
}

func (f *FakeClient) HealthzCheckStatus(id string) (string, error) {
	if f.CheckError != nil {
		return "", f.CheckError
	}
	if id == "" {
		return "", fmt.Errorf("request cannot be empty")
	}
	if f.CheckStatusResponse != "" {
		return f.CheckStatusResponse, nil
	}
	return "READY", nil
}

func (f *FakeClient) HealthzCheckAck(id string) (string, error) {
	if f.CheckError != nil {
		return "", f.CheckError
	}
	if id == "" {
		return "", fmt.Errorf("request cannot be empty")
	}
	return "", nil
}

func (f *FakeClientWithError) HealthzStartCheck(req string) (string, error) {
	return "", fmt.Errorf("dbus failure")
}

func (f *FakeClientWithError) HealthzCheckStatus(id string) (string, error) {
	return "", fmt.Errorf("dbus failure")
}

func (f *FakeClientWithError) HealthzCheckAck(id string) (string, error) {
	return "", fmt.Errorf("dbus failure")
}

func (f *FakeClient) ConsoleCheckpoint(action CredzCheckpointAction) error {
	f.Command <- []string{"gnsi_console" + string(action), ""}
	return nil
}

func (f *FakeClient) ConsoleSet(cmd string) error {
	f.Command <- []string{"gnsi_console.set", cmd}
	return nil
}

func (f *FakeClient) SSHCheckpoint(action CredzCheckpointAction) error {
	f.Command <- []string{"ssh_mgmt" + string(action), ""}
	return nil
}

func (f *FakeClient) SSHMgmtSet(cmd string) error {
	f.Command <- []string{"ssh_mgmt.set", cmd}
	return nil
}

func (f *FakeClient) GLOMEConfigSet(ctx context.Context, cmd string) error {
	f.Command <- []string{"glome" + string(CredzGlomePushConfig), cmd}
	return nil
}

func (f *FakeClient) GLOMERestoreCheckpoint(ctx context.Context) error {
	f.Command <- []string{"glome" + string(CredzCPRestore), ""}
	return nil
}
