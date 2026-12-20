package showcalc

import (
	"fmt"
	"strconv"
)

// DefaultMissingCounterValue is shown when a counter or rate is unavailable.
const DefaultMissingCounterValue = "N/A"

type InterfaceCountersResponse struct {
	State  string
	RxOk   string
	RxBps  string
	RxUtil string
	RxErr  string
	RxDrp  string
	RxOvr  string
	TxOk   string
	TxBps  string
	TxUtil string
	TxErr  string
	TxDrp  string
	TxOvr  string
}

func CalculateByteRate(rate string) string {
	if rate == DefaultMissingCounterValue {
		return DefaultMissingCounterValue
	}
	rateFloatValue, err := strconv.ParseFloat(rate, 64)
	if err != nil {
		return DefaultMissingCounterValue
	}
	var formatted string
	switch {
	case rateFloatValue > 10*1e6:
		formatted = fmt.Sprintf("%.2f MB", rateFloatValue/1e6)
	case rateFloatValue > 10*1e3:
		formatted = fmt.Sprintf("%.2f KB", rateFloatValue/1e3)
	default:
		formatted = fmt.Sprintf("%.2f B", rateFloatValue)
	}

	return formatted + "/s"
}

// CalculateUtil returns the link utilization percentage for a byte rate and a
// port speed in Mbps.
func CalculateUtil(rate string, portSpeed string) string {
	if rate == DefaultMissingCounterValue || portSpeed == DefaultMissingCounterValue {
		return DefaultMissingCounterValue
	}
	byteRate, err := strconv.ParseFloat(rate, 64)
	if err != nil {
		return DefaultMissingCounterValue
	}
	portRate, err := strconv.ParseFloat(portSpeed, 64)
	if err != nil {
		return DefaultMissingCounterValue
	}
	util := byteRate / (portRate * 1e6 / 8.0) * 100.0
	return fmt.Sprintf("%.2f%%", util)
}

// ComputeState returns "U" (up), "D" (down) or "X" (admin down or unknown).
func ComputeState(iface string, portTable map[string]interface{}) string {
	entry, ok := portTable[iface].(map[string]interface{})
	if !ok {
		return "X"
	}
	adminStatus := fmt.Sprint(entry["admin_status"])
	operStatus := fmt.Sprint(entry["oper_status"])

	switch {
	case adminStatus == "down":
		return "X"
	case adminStatus == "up" && operStatus == "up":
		return "U"
	case adminStatus == "up" && operStatus == "down":
		return "D"
	default:
		return "X"
	}
}

func CalculateDiffSnapshot(oldSnapshot map[string]InterfaceCountersResponse, newSnapshot map[string]InterfaceCountersResponse) map[string]InterfaceCountersResponse {
	diffResponse := make(map[string]InterfaceCountersResponse, len(newSnapshot))

	for iface, newResp := range newSnapshot {
		oldResp, found := oldSnapshot[iface]
		if !found {
			oldResp = InterfaceCountersResponse{
				RxOk:  "0",
				RxErr: "0",
				RxDrp: "0",
				TxOk:  "0",
				TxErr: "0",
				TxDrp: "0",
				TxOvr: "0",
			}
		}
		diffResponse[iface] = InterfaceCountersResponse{
			State:  newResp.State,
			RxOk:   CalculateDiffCounters(oldResp.RxOk, newResp.RxOk, DefaultMissingCounterValue),
			RxBps:  newResp.RxBps,
			RxUtil: newResp.RxUtil,
			RxErr:  CalculateDiffCounters(oldResp.RxErr, newResp.RxErr, DefaultMissingCounterValue),
			RxDrp:  CalculateDiffCounters(oldResp.RxDrp, newResp.RxDrp, DefaultMissingCounterValue),
			RxOvr:  CalculateDiffCounters(oldResp.RxOvr, newResp.RxOvr, DefaultMissingCounterValue),
			TxOk:   CalculateDiffCounters(oldResp.TxOk, newResp.TxOk, DefaultMissingCounterValue),
			TxBps:  newResp.TxBps,
			TxUtil: newResp.TxUtil,
			TxErr:  CalculateDiffCounters(oldResp.TxErr, newResp.TxErr, DefaultMissingCounterValue),
			TxDrp:  CalculateDiffCounters(oldResp.TxDrp, newResp.TxDrp, DefaultMissingCounterValue),
			TxOvr:  CalculateDiffCounters(oldResp.TxOvr, newResp.TxOvr, DefaultMissingCounterValue),
		}
	}
	return diffResponse
}
