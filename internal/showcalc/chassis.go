package showcalc

import "strings"

const (
	operStatusOnline        = "Online"
	operStatusOffline       = "Offline"
	operStatusPartialOnline = "Partial Online"

	defaultAdminStatus = "up"
	defaultSlot        = "N/A"
)

type DpuStateRow struct {
	Name        string `json:"name"`
	OperStatus  string `json:"oper_status"`
	StateDetail string `json:"state_detail"`
	StateValue  string `json:"state_value"`
	Time        string `json:"time"`
	Reason      string `json:"reason"`
}

type ChassisModuleStatus struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Slot        string `json:"physical_slot"`
	OperStatus  string `json:"oper_status"`
	AdminStatus string `json:"admin_status"`
	Serial      string `json:"serial"`
}

// DetermineOperStatus derives a DPU operational status from its *_state fields.
func DetermineOperStatus(stateInfo map[string]interface{}) string {
	midplaneDown := false
	upCount := 0

	for key, value := range stateInfo {
		if strValue, ok := value.(string); ok && strings.HasSuffix(key, "_state") {
			if strings.ToLower(strValue) == "up" {
				upCount++
			}
			if strings.Contains(key, "midplane") && strings.ToLower(strValue) == "down" {
				midplaneDown = true
			}
		}
	}

	if midplaneDown {
		return operStatusOffline
	} else if upCount == 3 {
		return operStatusOnline
	} else {
		return operStatusPartialOnline
	}
}

// CreateDpuStateRowsFromData builds midplane, control and data rows from flat state data.
func CreateDpuStateRowsFromData(moduleName string, stateInfo map[string]interface{}) []DpuStateRow {
	var rows []DpuStateRow
	operStatus := DetermineOperStatus(stateInfo)

	stateTypes := []string{"midplane", "control", "data"}

	for _, stateType := range stateTypes {
		row := DpuStateRow{
			Name:       moduleName,
			OperStatus: operStatus,
		}

		for key, value := range stateInfo {
			strValue, ok := value.(string)
			if !ok {
				continue
			}

			if !strings.Contains(key, stateType) {
				continue
			}

			switch {
			case strings.HasSuffix(key, "_state"):
				row.StateDetail = key
				row.StateValue = strValue
				if strings.ToLower(strValue) == "up" {
					row.Reason = ""
				}

			case strings.HasSuffix(key, "_time"):
				row.Time = strValue

			case strings.HasSuffix(key, "_reason"):
				if strings.ToLower(row.StateValue) != "up" {
					row.Reason = strValue
				}
			}
		}

		// Only add row if we have state information
		if row.StateDetail != "" {
			rows = append(rows, row)
		}
	}

	return rows
}

// CreateModuleStatusFromFlatData merges chassis module state and config data.
func CreateModuleStatusFromFlatData(moduleName string, stateData, configData map[string]interface{}) ChassisModuleStatus {
	module := ChassisModuleStatus{
		Name:        moduleName,
		AdminStatus: defaultAdminStatus,
		Slot:        defaultSlot,
	}

	stateFieldMap := map[string]*string{
		"desc":        &module.Description,
		"slot":        &module.Slot,
		"oper_status": &module.OperStatus,
		"serial":      &module.Serial,
	}
	for key, value := range stateData {
		if strValue, ok := value.(string); ok {
			if fieldPtr, exists := stateFieldMap[key]; exists {
				*fieldPtr = strValue
			}
		}
	}

	for key, value := range configData {
		if strValue, ok := value.(string); ok {
			if key == "admin_status" {
				module.AdminStatus = strValue
			}
		}
	}

	return module
}
