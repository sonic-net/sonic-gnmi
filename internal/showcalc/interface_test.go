package showcalc

import (
	"reflect"
	"testing"
)

func TestCalculateByteRate(t *testing.T) {
	tests := []struct {
		name, in, want string
	}{
		{"zero", "0", "0.00 B/s"},
		{"negative", "-5", "-5.00 B/s"},
		{"B upper bound is inclusive", "10000", "10000.00 B/s"},
		{"KB", "10001", "10.00 KB/s"},
		{"KB upper bound is inclusive", "10000000", "10000.00 KB/s"},
		{"MB", "25000000", "25.00 MB/s"},
		{"missing", "N/A", "N/A"},
		{"unparsable", "abc", "N/A"},
		{"empty", "", "N/A"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := CalculateByteRate(tt.in); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestCalculateUtil(t *testing.T) {
	tests := []struct {
		name, rate, speed, want string
	}{
		{"half of 100M link", "6250000", "100", "50.00%"},
		{"zero rate", "0", "100000", "0.00%"},
		{"zero speed", "1", "0", "+Inf%"},
		{"rate missing", "N/A", "100", "N/A"},
		{"speed missing", "100", "N/A", "N/A"},
		{"rate unparsable", "x", "100", "N/A"},
		{"speed unparsable", "100", "x", "N/A"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := CalculateUtil(tt.rate, tt.speed); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestComputeState(t *testing.T) {
	table := map[string]interface{}{
		"up":         map[string]interface{}{"admin_status": "up", "oper_status": "up"},
		"oper-down":  map[string]interface{}{"admin_status": "up", "oper_status": "down"},
		"admin-down": map[string]interface{}{"admin_status": "down", "oper_status": "up"},
		"unknown":    map[string]interface{}{"admin_status": "up", "oper_status": "testing"},
		"no-fields":  map[string]interface{}{},
		"not-a-map":  "up",
	}
	tests := []struct{ iface, want string }{
		{"up", "U"},
		{"oper-down", "D"},
		{"admin-down", "X"},
		{"unknown", "X"},
		{"no-fields", "X"},
		{"not-a-map", "X"},
		{"missing", "X"},
	}
	for _, tt := range tests {
		t.Run(tt.iface, func(t *testing.T) {
			if got := ComputeState(tt.iface, table); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestCalculateDiffSnapshot(t *testing.T) {
	oldSnap := map[string]InterfaceCountersResponse{
		"Ethernet0": {RxOk: "100", RxErr: "5", RxDrp: "N/A", TxOk: "50", TxErr: "1", TxDrp: "0", TxOvr: "9", RxOvr: "0"},
		"Gone":      {RxOk: "1"},
	}
	newSnap := map[string]InterfaceCountersResponse{
		"Ethernet0": {State: "U", RxOk: "130", RxBps: "1.00 B/s", RxUtil: "0.01%", RxErr: "3", RxDrp: "4", RxOvr: "0",
			TxOk: "80", TxBps: "2.00 B/s", TxUtil: "0.02%", TxErr: "1", TxDrp: "0", TxOvr: "9"},
		"Ethernet4": {State: "D", RxOk: "20", RxErr: "2", RxDrp: "1", RxOvr: "N/A", TxOk: "10", TxErr: "0", TxDrp: "0", TxOvr: "3"},
	}
	want := map[string]InterfaceCountersResponse{
		// Negative delta (counter reset) and N/A input are passed through as computed.
		"Ethernet0": {State: "U", RxOk: "30", RxBps: "1.00 B/s", RxUtil: "0.01%", RxErr: "-2", RxDrp: "N/A", RxOvr: "0",
			TxOk: "30", TxBps: "2.00 B/s", TxUtil: "0.02%", TxErr: "0", TxDrp: "0", TxOvr: "0"},
		// An interface absent from the old snapshot is diffed against zero (RxOvr stays N/A).
		"Ethernet4": {State: "D", RxOk: "20", RxErr: "2", RxDrp: "1", RxOvr: "N/A", TxOk: "10", TxErr: "0", TxDrp: "0", TxOvr: "3"},
	}
	got := CalculateDiffSnapshot(oldSnap, newSnap)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v\nwant %+v", got, want)
	}
	if got := CalculateDiffSnapshot(nil, nil); len(got) != 0 {
		t.Errorf("empty snapshots should give empty diff, got %v", got)
	}
}
