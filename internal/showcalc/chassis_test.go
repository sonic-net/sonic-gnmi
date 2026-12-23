package showcalc

import (
	"reflect"
	"testing"
)

func TestDetermineOperStatus(t *testing.T) {
	tests := []struct {
		name string
		in   map[string]interface{}
		want string
	}{
		{"all up", map[string]interface{}{"dpu_midplane_link_state": "up", "dpu_control_plane_state": "UP", "dpu_data_plane_state": "up"}, "Online"},
		{"midplane down wins", map[string]interface{}{"dpu_midplane_link_state": "DOWN", "dpu_control_plane_state": "up", "dpu_data_plane_state": "up"}, "Offline"},
		{"partial", map[string]interface{}{"dpu_midplane_link_state": "up", "dpu_control_plane_state": "up", "dpu_data_plane_state": "down"}, "Partial Online"},
		{"unknown state value", map[string]interface{}{"dpu_midplane_link_state": "up", "dpu_control_plane_state": "up", "dpu_data_plane_state": "weird"}, "Partial Online"},
		{"non-state and non-string fields ignored", map[string]interface{}{"dpu_midplane_link_time": "x", "dpu_data_plane_state": 1}, "Partial Online"},
		{"empty", map[string]interface{}{}, "Partial Online"},
		{"nil", nil, "Partial Online"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := DetermineOperStatus(tt.in); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestCreateDpuStateRowsFromData(t *testing.T) {
	tests := []struct {
		name string
		in   map[string]interface{}
		want []DpuStateRow
	}{
		{
			"all up drops reason",
			map[string]interface{}{
				"dpu_midplane_link_state": "up", "dpu_midplane_link_time": "t1", "dpu_midplane_link_reason": "ignored",
				"dpu_control_plane_state": "up", "dpu_control_plane_time": "t2",
				"dpu_data_plane_state": "up", "dpu_data_plane_time": "t3",
			},
			[]DpuStateRow{
				{Name: "DPU0", OperStatus: "Online", StateDetail: "dpu_midplane_link_state", StateValue: "up", Time: "t1"},
				{Name: "DPU0", OperStatus: "Online", StateDetail: "dpu_control_plane_state", StateValue: "up", Time: "t2"},
				{Name: "DPU0", OperStatus: "Online", StateDetail: "dpu_data_plane_state", StateValue: "up", Time: "t3"},
			},
		},
		{
			"down keeps reason",
			map[string]interface{}{
				"dpu_midplane_link_state": "down", "dpu_midplane_link_time": "t1", "dpu_midplane_link_reason": "link lost",
			},
			[]DpuStateRow{
				{Name: "DPU0", OperStatus: "Offline", StateDetail: "dpu_midplane_link_state", StateValue: "down", Time: "t1", Reason: "link lost"},
			},
		},
		{"time and reason without state yields no row", map[string]interface{}{"dpu_data_plane_time": "t", "dpu_data_plane_reason": "r"}, nil},
		{"non-string values skipped", map[string]interface{}{"dpu_data_plane_state": 5}, nil},
		{"empty", map[string]interface{}{}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := CreateDpuStateRowsFromData("DPU0", tt.in); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got %+v\nwant %+v", got, tt.want)
			}
		})
	}
}

func TestCreateModuleStatusFromFlatData(t *testing.T) {
	tests := []struct {
		name          string
		state, config map[string]interface{}
		want          ChassisModuleStatus
	}{
		{
			"all fields",
			map[string]interface{}{"desc": "Linecard", "slot": "3", "oper_status": "Online", "serial": "SN1", "extra": "x"},
			map[string]interface{}{"admin_status": "down"},
			ChassisModuleStatus{Name: "LC1", Description: "Linecard", Slot: "3", OperStatus: "Online", AdminStatus: "down", Serial: "SN1"},
		},
		{"defaults when empty", map[string]interface{}{}, map[string]interface{}{}, ChassisModuleStatus{Name: "LC1", Slot: "N/A", AdminStatus: "up"}},
		{"nil maps", nil, nil, ChassisModuleStatus{Name: "LC1", Slot: "N/A", AdminStatus: "up"}},
		{
			"non-string values ignored",
			map[string]interface{}{"slot": 3, "serial": "SN1"},
			map[string]interface{}{"admin_status": true},
			ChassisModuleStatus{Name: "LC1", Slot: "N/A", AdminStatus: "up", Serial: "SN1"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := CreateModuleStatusFromFlatData("LC1", tt.state, tt.config); got != tt.want {
				t.Errorf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}
