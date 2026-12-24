package gnmi

import (
	"context"
	"testing"

	reset_pb "github.com/openconfig/gnoi/factory_reset"
)

func TestFactoryResetStartUnsupported(t *testing.T) {
	tests := []struct {
		name       string
		req        *reset_pb.StartRequest
		wantDetail string
	}{
		{"Default", &reset_pb.StartRequest{}, factoryResetUnsupportedDetail},
		{"FactoryOS", &reset_pb.StartRequest{FactoryOs: true}, factoryResetUnsupportedDetail},
		{"FactoryOSRetainCerts", &reset_pb.StartRequest{FactoryOs: true, RetainCerts: true}, factoryResetUnsupportedDetail},
		{"ZeroFillWithoutFactoryOS", &reset_pb.StartRequest{ZeroFill: true}, factoryResetUnsupportedDetail},
		{"FactoryOSZeroFill", &reset_pb.StartRequest{FactoryOs: true, ZeroFill: true}, zeroFillUnsupportedDetail},
	}
	srv := &Server{config: &Config{}}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := srv.Start(context.Background(), tc.req)
			if err != nil {
				t.Fatalf("Unexpected error %v", err)
			}
			resetErr := resp.GetResetError()
			if resetErr == nil {
				t.Fatalf("Expected ResetError but got %#v", resp.GetResponse())
			}
			if resetErr.GetDetail() != tc.wantDetail {
				t.Fatalf("detail = %q, want %q", resetErr.GetDetail(), tc.wantDetail)
			}
		})
	}
}
