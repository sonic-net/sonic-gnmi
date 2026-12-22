package client

import (
	"testing"

	"github.com/Azure/sonic-mgmt-common/translib"
	"github.com/Workiva/go-datastructures/queue"
	spb "github.com/openconfig/gnmi/proto/gnmi"
)

func TestNotify(t *testing.T) {
	tests := []struct {
		name        string
		v           *translib.SubscribeResponse
		builderMsg  *spb.Notification
		builderErr  error
		hasSuperSub bool
		expectedErr bool
		expectedLen int
	}{
		{
			name: "Standard notification path",
			v:    &translib.SubscribeResponse{},
			builderMsg: &spb.Notification{
				Update: []*spb.Update{{Path: &spb.Path{Target: "test"}}},
			},
			expectedErr: false,
			expectedLen: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// 1. Initialize the Subscriber and Client pointers
			ts := &translSubscriber{}
			ts.client = &TranslClient{}

			// 2. Fix the Queue Assignment
			ts.client.q = queue.NewPriorityQueue(10, false)

			// 3. Mock the msgBuilder function
			ts.msgBuilder = func(resp *translib.SubscribeResponse, s *translSubscriber) (*spb.Notification, error) {
				return tt.builderMsg, tt.builderErr
			}

			// 4. Handle SuperSub if needed
			if tt.hasSuperSub {
				ts.client.superSub = &superSubscription{}
			}

			// Execute
			ts.notify(tt.v)
		})
	}
}
func TestNotifyWithSuperSub(t *testing.T) {
	t.Cleanup(clearSuperSubscriptions)
	msg := &spb.Notification{Update: []*spb.Update{{Path: &spb.Path{Target: "test"}}}}
	newSubscriber := func() *translSubscriber {
		ts := &translSubscriber{client: &TranslClient{q: queue.NewPriorityQueue(10, false)}}
		ts.msgBuilder = func(*translib.SubscribeResponse, *translSubscriber) (*spb.Notification, error) {
			return msg, nil
		}
		ts.client.addClientToSuperSubscription(SAMPLE_SUB)
		return ts
	}

	// A nil value is a shared update fanned out through the SuperSubscription.
	ts := newSubscriber()
	if err := ts.notify(nil); err != nil {
		t.Fatalf("notify failed: %v", err)
	}
	if got := ts.client.superSub.sharedUpdates.Load(); got != 1 {
		t.Errorf("sharedUpdates = %v, want 1", got)
	}
	if ts.client.q.Len() != 1 {
		t.Errorf("queue length = %v, want 1", ts.client.q.Len())
	}

	// A non-nil value is exclusive to this client's queue.
	ts = newSubscriber()
	if err := ts.notify(&translib.SubscribeResponse{}); err != nil {
		t.Fatalf("notify failed: %v", err)
	}
	if got := ts.client.superSub.exclusiveUpdates.Load(); got != 1 {
		t.Errorf("exclusiveUpdates = %v, want 1", got)
	}
}

func TestNotifyNil(t *testing.T) {
	tests := []struct {
		name        string
		v           *translib.SubscribeResponse
		builderMsg  *spb.Notification
		builderErr  error
		hasSuperSub bool
		expectedErr bool
		expectedLen int
	}{
		{
			name: "Standard notification path",
			v:    &translib.SubscribeResponse{},
			builderMsg: &spb.Notification{
				Update: []*spb.Update{{Path: &spb.Path{Target: "test"}}},
			},
			expectedErr: false,
			expectedLen: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// 1. Initialize the Subscriber and Client pointers
			ts := &translSubscriber{}
			ts.client = &TranslClient{}

			// 2. Fix the Queue Assignment
			ts.client.q = queue.NewPriorityQueue(10, false)

			// 3. Mock the msgBuilder function
			ts.msgBuilder = func(resp *translib.SubscribeResponse, s *translSubscriber) (*spb.Notification, error) {
				if resp == nil {
					// Return a valid notification to pass the (len == 0) check
					return &spb.Notification{
						Update: []*spb.Update{{}},
					}, nil
				}
				return nil, nil
			}

			// 4. Handle SuperSub if needed
			if tt.hasSuperSub {
				ts.client.superSub = &superSubscription{}
			}

			// Execute
			ts.notify(tt.v)
		})
	}
}
