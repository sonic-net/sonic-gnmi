package interceptors

import (
	"context"

	log "github.com/golang/glog"
	"github.com/sonic-net/sonic-gnmi/pkg/interceptors/dpuproxy"
	"google.golang.org/grpc"
)

// ServerChain represents a configured interceptor chain with cleanup capabilities.
type ServerChain struct {
	logger  *rpcCompletionLogger
	chain   *Chain
	cleanup func() error
}

// NewServerChain creates a complete interceptor chain for the gNMI server.
// It includes RPC completion logging, forward authorization, and DPU proxying
// with Redis-based DPU resolution.
// Returns the chain and a cleanup function that must be called during shutdown.
func NewServerChain(authorizeForward func(context.Context, bool) (context.Context, error)) (*ServerChain, error) {
	// Create Redis clients for DPU info resolution from both StateDB and ConfigDB
	stateRedisClient := dpuproxy.NewRedisClient(dpuproxy.DefaultRedisSocket, dpuproxy.StateDB)
	stateRedisAdapter := dpuproxy.NewGoRedisAdapter(stateRedisClient)

	configRedisClient := dpuproxy.NewRedisClient(dpuproxy.DefaultRedisSocket, dpuproxy.ConfigDB)
	configRedisAdapter := dpuproxy.NewGoRedisAdapter(configRedisClient)

	// Create DPU resolver and proxy
	dpuResolver := dpuproxy.NewDPUResolver(stateRedisAdapter, configRedisAdapter)
	dpuProxy := dpuproxy.NewDPUProxy(dpuResolver)
	dpuproxy.SetDefaultProxy(dpuProxy)

	sink := lineSink(func(line string) error {
		log.Infof("%s", line)
		return nil
	})

	chain := NewChain(NewDPUForwardAuth(authorizeForward), dpuProxy)

	// Create cleanup function to close Redis clients
	cleanup := func() error {
		var firstErr error

		// Close state Redis client
		if err := stateRedisClient.Close(); err != nil && firstErr == nil {
			firstErr = err
		}

		// Close config Redis client
		if err := configRedisClient.Close(); err != nil && firstErr == nil {
			firstErr = err
		}

		// TODO: Add DPU proxy connection cleanup when implemented
		// if dpuProxy != nil {
		//     if err := dpuProxy.Close(); err != nil && firstErr == nil {
		//         firstErr = err
		//     }
		// }

		return firstErr
	}

	return &ServerChain{
		logger:  newRPCCompletionLogger(sink),
		chain:   chain,
		cleanup: cleanup,
	}, nil
}

// GetServerOptions returns gRPC server options with all interceptors configured.
// It reserves the single unary/stream interceptor slots for completion logging;
// callers adding interceptors must use grpc.Chain*Interceptor options.
// Effective order: completion logger -> global Authz -> forward auth -> proxy -> handler.
func (sc *ServerChain) GetServerOptions() []grpc.ServerOption {
	return []grpc.ServerOption{
		// gRPC runs single interceptors before all chained interceptors, including
		// the global Authz policy prepended by NewServer.
		grpc.UnaryInterceptor(sc.logger.UnaryInterceptor()),
		grpc.StreamInterceptor(sc.logger.StreamInterceptor()),
		grpc.ChainUnaryInterceptor(sc.chain.UnaryInterceptor()),
		grpc.ChainStreamInterceptor(sc.chain.StreamInterceptor()),
	}
}

// Close cleanly shuts down all managed resources.
// This should be called during server shutdown to prevent resource leaks.
func (sc *ServerChain) Close() error {
	if sc.cleanup != nil {
		return sc.cleanup()
	}
	return nil
}
