package showcalc

import (
	"reflect"
	"testing"
)

func TestRemapAliasToPortName(t *testing.T) {
	aliasMap := map[string]string{"Eth1/1": "Ethernet0", "Eth1/2": "Ethernet8"}
	tests := []struct {
		name string
		in   map[string]interface{}
		want map[string]interface{}
	}{
		{"alias keys remapped", map[string]interface{}{"Eth1/1": 1, "Eth1/2": 2}, map[string]interface{}{"Ethernet0": 1, "Ethernet8": 2}},
		{"unknown alias dropped when mixed", map[string]interface{}{"Eth1/1": 1, "other": 2}, map[string]interface{}{"Ethernet0": 1}},
		{"no alias keys is a no-op", map[string]interface{}{"Ethernet0": 1}, map[string]interface{}{"Ethernet0": 1}},
		{"empty input", map[string]interface{}{}, map[string]interface{}{}},
		{"nil input", nil, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := RemapAliasToPortName(tt.in, aliasMap); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
	if got := RemapAliasToPortName(map[string]interface{}{"Eth1/1": 1}, nil); len(got) != 1 {
		t.Errorf("nil alias map should leave data unchanged, got %v", got)
	}
}

func TestGetFieldValueString(t *testing.T) {
	data := map[string]interface{}{
		"Ethernet0": map[string]interface{}{"speed": 100000, "name": "x"},
		"bad":       "not-a-map",
	}
	tests := []struct {
		name, key, field, want string
	}{
		{"string field", "Ethernet0", "name", "x"},
		{"non-string field is formatted", "Ethernet0", "speed", "100000"},
		{"missing key", "Ethernet4", "speed", "N/A"},
		{"missing field", "Ethernet0", "mtu", "N/A"},
		{"entry not a map", "bad", "speed", "N/A"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := GetFieldValueString(data, tt.key, "N/A", tt.field); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestGetSumFields(t *testing.T) {
	data := map[string]interface{}{
		"p": map[string]interface{}{"a": "5", "b": 7, "neg": "-3", "text": "abc"},
	}
	tests := []struct {
		name, key string
		fields    []string
		want      string
	}{
		{"sum of two", "p", []string{"a", "b"}, "12"},
		{"negative value", "p", []string{"a", "neg"}, "2"},
		{"no fields sums to zero", "p", nil, "0"},
		{"missing field", "p", []string{"a", "missing"}, "N/A"},
		{"non-numeric field", "p", []string{"text"}, "N/A"},
		{"missing key", "q", []string{"a"}, "N/A"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := GetSumFields(data, tt.key, "N/A", tt.fields...); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestCalculateDiffCounters(t *testing.T) {
	tests := []struct {
		name, oldV, newV, want string
	}{
		{"positive delta", "10", "25", "15"},
		{"zero delta", "7", "7", "0"},
		{"negative delta after counter reset", "100", "40", "-60"},
		{"old missing", "N/A", "5", "N/A"},
		{"new missing", "5", "N/A", "N/A"},
		{"old unparsable", "x", "5", "N/A"},
		{"new unparsable", "5", "1.5", "N/A"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := CalculateDiffCounters(tt.oldV, tt.newV, "N/A"); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestNatsortInterfaces(t *testing.T) {
	tests := []struct {
		name     string
		in, want []string
	}{
		{"numeric not lexical", []string{"Ethernet10", "Ethernet2", "Ethernet1"}, []string{"Ethernet1", "Ethernet2", "Ethernet10"}},
		{"mixed prefixes", []string{"PortChannel2", "Ethernet4", "PortChannel10"}, []string{"Ethernet4", "PortChannel2", "PortChannel10"}},
		{"duplicates tie", []string{"Ethernet1", "Ethernet1", "Ethernet0"}, []string{"Ethernet0", "Ethernet1", "Ethernet1"}},
		{"empty", []string{}, []string{}},
		{"nil", nil, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := NatsortInterfaces(tt.in); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}
