package configpathz

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

type fakeSource struct {
	snapshot *Snapshot
	err      error
	closed   bool
}

func (f *fakeSource) Snapshot(context.Context) (*Snapshot, error) { return f.snapshot, f.err }

func (f *fakeSource) Close() error {
	f.closed = true
	return nil
}

func TestLoadPrincipalRows(t *testing.T) {
	rule := map[string]map[string]string{"r": {"role": "ops", "origin": "sonic-db", "target": "CONFIG_DB", "path": "/", "mode": "READ", "action": "PERMIT"}}
	for name, row := range map[string]map[string]string{
		"extra field":   {"roles@": "ops", "extra": "x"},
		"missing roles": {"other": "x"},
	} {
		src := &fakeSource{snapshot: &Snapshot{Rules: rule, Principals: map[string]map[string]string{"alice": row}}}
		if _, err := Load(context.Background(), src, testMatchers()); err == nil {
			t.Errorf("%s: principal row accepted", name)
		}
	}
	src := &fakeSource{snapshot: &Snapshot{Rules: rule, Principals: map[string]map[string]string{"alice": {"roles@": "ops,dev"}}}}
	if _, err := Load(context.Background(), src, testMatchers()); err != nil {
		t.Errorf("valid snapshot: %v", err)
	}
	src.err = errors.New("down")
	if _, err := Load(context.Background(), src, testMatchers()); err == nil {
		t.Error("source error swallowed")
	}
}

func newMiniSource(t *testing.T) (*miniredis.Miniredis, *RedisSource) {
	t.Helper()
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { client.Close() })
	return mr, NewRedisSource(client, "|")
}

func TestRedisSourceSnapshot(t *testing.T) {
	mr, src := newMiniSource(t)
	ctx := context.Background()

	mr.HSet("GRPC_AUTHZ_PRINCIPAL|alice", "roles@", "ops")
	mr.HSet("GNMI_PATHZ_RULE|r", "role", "ops", "path", "/", "mode", "READ", "action", "DENY")
	snapshot, err := src.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Rules["r"]["action"] != "DENY" || snapshot.Principals["alice"]["roles@"] != "ops" {
		t.Errorf("snapshot = %+v", snapshot)
	}

	mr.Close()
	if _, err := src.Snapshot(ctx); err == nil {
		t.Error("unreachable Redis must be an error")
	}
}

func TestRedisSourceTooManyEntries(t *testing.T) {
	mr, src := newMiniSource(t)
	for i := 0; i < 257; i++ {
		mr.HSet(fmt.Sprintf("GNMI_PATHZ_RULE|r%d", i), "action", "DENY")
	}
	if _, err := src.Snapshot(context.Background()); err == nil {
		t.Fatal("oversized rule table accepted")
	}
}

func TestRedisSourceClose(t *testing.T) {
	_, src := newMiniSource(t)
	if err := src.Close(); err != nil {
		t.Fatal(err)
	}
	if err := src.client.Ping(context.Background()).Err(); !errors.Is(err, redis.ErrClosed) {
		t.Fatalf("client still open: %v", err)
	}
}
