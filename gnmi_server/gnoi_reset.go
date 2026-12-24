package gnmi

import (
	"context"

	log "github.com/golang/glog"
	"github.com/openconfig/gnoi/factory_reset"
	"github.com/sonic-net/sonic-gnmi/common_utils"
)

const (
	factoryResetUnsupportedDetail = "Method FactoryReset.Start is currently unsupported."
	zeroFillUnsupportedDetail     = "zero_fill operation is currently unsupported."
)

// Start implements the corresponding RPC.
// Factory reset is not supported on SONiC yet, so the request is always
// answered with a ResetError.
func (srv *Server) Start(ctx context.Context, req *factory_reset.StartRequest) (*factory_reset.StartResponse, error) {
	_, err := authenticate(srv.config, ctx, "gnoi", false)
	if err != nil {
		return nil, err
	}
	log.V(1).Info("gNOI: factory_reset.Start")
	common_utils.IncCounter(common_utils.GNOI_FACTORY_RESET)

	detail := factoryResetUnsupportedDetail
	if req.GetFactoryOs() && req.GetZeroFill() {
		detail = zeroFillUnsupportedDetail
	}
	return &factory_reset.StartResponse{
		Response: &factory_reset.StartResponse_ResetError{
			ResetError: &factory_reset.ResetError{Detail: detail},
		},
	}, nil
}
