package interceptors

import (
	"testing"

	"github.com/sonic-net/sonic-gnmi/pkg/interceptors/dpuproxy"
)

func TestNewServerChain(t *testing.T) {
	chain, err := NewServerChain(nil)
	if err != nil {
		t.Fatalf("NewServerChain() failed: %v", err)
	}
	defer func() {
		if closeErr := chain.Close(); closeErr != nil {
			t.Errorf("Failed to close server chain: %v", closeErr)
		}
	}()

	if chain == nil {
		t.Fatal("NewServerChain() returned nil chain")
	}
	if chain.chain == nil {
		t.Error("ServerChain has nil internal chain")
	}
	if len(chain.chain.interceptors) != 2 {
		t.Fatalf("production chain must contain forward auth then proxy: %v", chain.chain.interceptors)
	}
	if _, ok := chain.chain.interceptors[0].(*DPUForwardAuth); !ok {
		t.Fatal("production chain must authorize before routing")
	}
	if _, ok := chain.chain.interceptors[1].(*dpuproxy.DPUProxy); !ok {
		t.Fatal("production chain must route after authorization")
	}
	if chain.logger == nil {
		t.Error("ServerChain has nil completion logger")
	}
	if chain.cleanup == nil {
		t.Error("ServerChain has nil cleanup function")
	}
}

func TestServerChain_GetServerOptions(t *testing.T) {
	chain, err := NewServerChain(nil)
	if err != nil {
		t.Fatalf("NewServerChain() failed: %v", err)
	}
	defer func() {
		if closeErr := chain.Close(); closeErr != nil {
			t.Errorf("Failed to close server chain: %v", closeErr)
		}
	}()

	opts := chain.GetServerOptions()
	if len(opts) == 0 {
		t.Error("GetServerOptions() returned empty options")
	}

	// Completion logging uses the outer slots; proxying uses chained slots.
	expectedOptCount := 4
	if len(opts) != expectedOptCount {
		t.Errorf("Expected %d server options, got %d", expectedOptCount, len(opts))
	}

	// Verify options are valid gRPC server options
	for i, opt := range opts {
		if opt == nil {
			t.Errorf("Server option at index %d is nil", i)
		}
	}
}

func TestServerChain_Close(t *testing.T) {
	chain, err := NewServerChain(nil)
	if err != nil {
		t.Fatalf("NewServerChain() failed: %v", err)
	}

	// Test that Close() can be called successfully
	err = chain.Close()
	if err != nil {
		t.Errorf("Close() failed: %v", err)
	}

	// Test that multiple Close() calls are handled gracefully
	// (Redis client may return "client is closed" error, which is expected)
	_ = chain.Close() // Don't check error for second close
}

func TestServerChain_CloseNilCleanup(t *testing.T) {
	chain := &ServerChain{
		chain:   NewChain(),
		cleanup: nil,
	}

	// Test that Close() handles nil cleanup gracefully
	err := chain.Close()
	if err != nil {
		t.Errorf("Close() with nil cleanup failed: %v", err)
	}
}

func TestServerChain_GetServerOptionsAfterClose(t *testing.T) {
	chain, err := NewServerChain(nil)
	if err != nil {
		t.Fatalf("NewServerChain() failed: %v", err)
	}

	// Close the chain first
	err = chain.Close()
	if err != nil {
		t.Fatalf("Close() failed: %v", err)
	}

	// GetServerOptions should still work after Close
	opts := chain.GetServerOptions()
	if len(opts) == 0 {
		t.Error("GetServerOptions() after Close() returned empty options")
	}
}
