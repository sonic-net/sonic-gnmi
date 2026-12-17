package gnmi

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"

	log "github.com/golang/glog"
	"github.com/openconfig/gnoi/healthz"
	types "github.com/openconfig/gnoi/types"
	ssc "github.com/sonic-net/sonic-gnmi/sonic_service_client"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// checkComponents maps a component name that Healthz.Check accepts to the key
// the host service uses for that component's collectors. The name is the one
// the platform model publishes. The host rejects a space in a name, so the key
// has none. Collectors for each key are defined in the host service.
var checkComponents = map[string]string{
	"chassis 1": "chassis",
}

const maxCheckArtifacts int = 8

var checkKindPattern = regexp.MustCompile(`^[a-z0-9_]{1,32}$`)

type checkArtifact struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
}

type checkJob struct {
	Job       string          `json:"job"`
	Artifacts []checkArtifact `json:"artifacts"`
}

func parseCheckJob(raw string) (*checkJob, error) {
	var job checkJob
	if err := json.Unmarshal([]byte(raw), &job); err != nil {
		return nil, fmt.Errorf("reply is not valid JSON: %v", err)
	}
	if !checkJobIDPattern.MatchString(job.Job) {
		return nil, fmt.Errorf("invalid job id %q", job.Job)
	}
	if len(job.Artifacts) == 0 || len(job.Artifacts) > maxCheckArtifacts {
		return nil, fmt.Errorf("unexpected number of artifacts: %d", len(job.Artifacts))
	}
	ids := make(map[string]bool, len(job.Artifacts))
	kinds := make(map[string]bool, len(job.Artifacts))
	for _, a := range job.Artifacts {
		if !checkKindPattern.MatchString(a.Kind) {
			return nil, fmt.Errorf("invalid artifact kind %q", a.Kind)
		}
		if !isCheckArtifactID(a.ID) {
			return nil, fmt.Errorf("invalid artifact id %q", a.ID)
		}
		if ids[a.ID] || kinds[a.Kind] {
			return nil, fmt.Errorf("duplicate artifact %q %q", a.Kind, a.ID)
		}
		ids[a.ID] = true
		kinds[a.Kind] = true
	}
	return &job, nil
}

// checkComponentName reads /components/component[name=<name>].
func checkComponentName(p *types.Path) (string, error) {
	if p == nil {
		return "", status.Errorf(codes.InvalidArgument, "Healthz.Check requires a path")
	}
	elems := p.GetElem()
	if len(elems) != 2 ||
		elems[0].GetName() != "components" || len(elems[0].GetKey()) != 0 ||
		elems[1].GetName() != "component" || len(elems[1].GetKey()) != 1 {
		return "", status.Errorf(codes.InvalidArgument,
			"Healthz.Check path must be /components/component[name=<component>]")
	}
	name := elems[1].GetKey()[compKey]
	if name == "" {
		return "", status.Errorf(codes.InvalidArgument,
			"Healthz.Check path must be /components/component[name=<component>]")
	}
	return name, nil
}

// startCheck asks the host to collect the archives and returns the job at once.
func startCheck(component string) (*checkJob, error) {
	b, err := json.Marshal(map[string]string{ddComponentKey: component})
	if err != nil {
		log.Errorf("startCheck(): JSON marshal failed: %v", err)
		return nil, status.Errorf(codes.Internal, "Failed to build host request: %v", err)
	}
	sc, err := ssc.NewDbusClient()
	if err != nil {
		log.Errorf("NewDbusClient error: %v\n", err)
		return nil, status.Errorf(codes.Internal, "Host service error: %v", err)
	}
	defer sc.Close()
	reply, err := sc.HealthzStartCheck(string(b))
	if err != nil {
		log.Errorf("HealthzStartCheck() Dbus failed: %v", err)
		return nil, healthzHostError("Host service error", err)
	}
	job, err := parseCheckJob(reply)
	if err != nil {
		log.Errorf("HealthzStartCheck() returned an unexpected reply %q: %v", reply, err)
		return nil, status.Errorf(codes.Internal, "Host service returned an invalid job: %v", err)
	}
	return job, nil
}

// Check starts a collection and returns its archive ids before the files exist.
// Clients retry Artifact on Unavailable. FailedPrecondition means that archive failed.
// Only "chassis 1" is accepted. A non-empty event_id returns Unimplemented.
func (srv *HealthzServer) Check(ctx context.Context, req *healthz.CheckRequest) (*healthz.CheckResponse, error) {
	log.V(1).Infof("Check RPC request path: %v, event id: %q", req.GetPath(), req.GetEventId())
	ctx, err := healthzAuth(srv.config, ctx, true)
	if err != nil {
		log.Errorf("Healthz.Check authentication failed: %v", err)
		return nil, err
	}
	if req.GetEventId() != "" {
		return nil, status.Errorf(codes.Unimplemented, "Event id based Check calls are not supported")
	}
	component, err := checkComponentName(req.GetPath())
	if err != nil {
		return nil, err
	}
	hostKey, ok := checkComponents[component]
	if !ok {
		log.Warningf("Healthz.Check received unknown component %q", component)
		return nil, status.Errorf(codes.NotFound, "Check is not available for component %q", component)
	}
	job, err := startCheck(hostKey)
	if err != nil {
		return nil, err
	}
	artifacts := make([]*healthz.ArtifactHeader, 0, len(job.Artifacts))
	for _, a := range job.Artifacts {
		artifacts = append(artifacts, &healthz.ArtifactHeader{
			Id: a.ID,
			ArtifactType: &healthz.ArtifactHeader_File{
				File: &healthz.FileArtifactType{
					Name:     filepath.Base(a.ID),
					Path:     a.ID,
					Mimetype: checkMimetype,
				},
			},
		})
	}
	// Status is STATUS_UNSPECIFIED, a known deviation from the proto, which defines it as
	// "the path doesn't support healthz". Check collects data and gives no health verdict,
	// so HEALTHY and UNHEALTHY would both be wrong
	return &healthz.CheckResponse{
		Status: &healthz.ComponentStatus{
			Path:      req.GetPath(),
			Id:        job.Job,
			Status:    healthz.Status_STATUS_UNSPECIFIED,
			Created:   timestamppb.Now(),
			Artifacts: artifacts,
		},
	}, nil
}
