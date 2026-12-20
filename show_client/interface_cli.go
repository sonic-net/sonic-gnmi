package show_client

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	log "github.com/golang/glog"
	"github.com/sonic-net/sonic-gnmi/internal/showcalc"
	sdc "github.com/sonic-net/sonic-gnmi/sonic_data_client"
)

// SleepFunc is used for sleeping between counter snapshots.
// Replaced in tests to inject test data instead of waiting.
var SleepFunc = time.Sleep

type InterfaceCountersResponse = showcalc.InterfaceCountersResponse

func getInterfaceCounters(options sdc.OptionMap) ([]byte, error) {
	var ifaces []string
	period := 0
	takeDiffSnapshot := false

	if interfaces, ok := options["interfaces"].Strings(); ok {
		ifaces = interfaces
	}

	if periodValue, ok := options["period"].Int(); ok {
		takeDiffSnapshot = true
		period = periodValue
	}

	if period > maxShowCommandPeriod {
		return nil, fmt.Errorf("period value must be <= %v", maxShowCommandPeriod)
	}

	oldSnapshot, err := getInterfaceCountersSnapshot(ifaces)
	if err != nil {
		log.Errorf("Unable to get interfaces counter snapshot due to err: %v", err)
		return nil, err
	}

	if !takeDiffSnapshot {
		return json.Marshal(oldSnapshot)
	}

	SleepFunc(time.Duration(period) * time.Second)

	newSnapshot, err := getInterfaceCountersSnapshot(ifaces)
	if err != nil {
		log.Errorf("Unable to get new interface counters snapshot due to err %v", err)
		return nil, err
	}

	// Compare diff between snapshot
	diffSnapshot := showcalc.CalculateDiffSnapshot(oldSnapshot, newSnapshot)

	return json.Marshal(diffSnapshot)
}

func getInterfaceCountersSnapshot(ifaces []string) (map[string]InterfaceCountersResponse, error) {
	queries := [][]string{
		{"COUNTERS_DB", "COUNTERS", "Ethernet*"},
	}

	aliasCountersOutput, err := GetMapFromQueries(queries)
	if err != nil {
		log.Errorf("Unable to pull data for queries %v, got err %v", queries, err)
		return nil, err
	}

	portCounters := RemapAliasToPortName(aliasCountersOutput)

	queries = [][]string{
		{"COUNTERS_DB", "RATES", "Ethernet*"},
	}

	aliasRatesOutput, err := GetMapFromQueries(queries)
	if err != nil {
		log.Errorf("Unable to pull data for queries %v, got err %v", queries, err)
		return nil, err
	}

	portRates := RemapAliasToPortName(aliasRatesOutput)

	queries = [][]string{
		{"APPL_DB", "PORT_TABLE"},
	}

	portTable, err := GetMapFromQueries(queries)
	if err != nil {
		log.Errorf("Unable to pull data for queries %v, got err %v", queries, err)
		return nil, err
	}

	validatedIfaces := []string{}

	if len(ifaces) == 0 {
		for port, _ := range portCounters {
			validatedIfaces = append(validatedIfaces, port)
		}
	} else { // Validate
		for _, iface := range ifaces {
			_, found := portCounters[iface]
			if found { // Drop none valid interfaces
				validatedIfaces = append(validatedIfaces, iface)
			}
		}
	}

	response := make(map[string]InterfaceCountersResponse, len(ifaces))

	for _, iface := range validatedIfaces {
		state := showcalc.ComputeState(iface, portTable)
		portSpeed := showcalc.GetFieldValueString(portTable, iface, defaultMissingCounterValue, "speed")
		rxBps := showcalc.GetFieldValueString(portRates, iface, defaultMissingCounterValue, "RX_BPS")
		txBps := showcalc.GetFieldValueString(portRates, iface, defaultMissingCounterValue, "TX_BPS")

		response[iface] = InterfaceCountersResponse{
			State:  state,
			RxOk:   showcalc.GetSumFields(portCounters, iface, defaultMissingCounterValue, "SAI_PORT_STAT_IF_IN_UCAST_PKTS", "SAI_PORT_STAT_IF_IN_NON_UCAST_PKTS"),
			RxBps:  showcalc.CalculateByteRate(rxBps),
			RxUtil: showcalc.CalculateUtil(rxBps, portSpeed),
			RxErr:  showcalc.GetFieldValueString(portCounters, iface, defaultMissingCounterValue, "SAI_PORT_STAT_IF_IN_ERRORS"),
			RxDrp:  showcalc.GetFieldValueString(portCounters, iface, defaultMissingCounterValue, "SAI_PORT_STAT_IF_IN_DISCARDS"),
			RxOvr:  showcalc.GetFieldValueString(portCounters, iface, defaultMissingCounterValue, "SAI_PORT_STAT_ETHER_RX_OVERSIZE_PKTS"),
			TxOk:   showcalc.GetSumFields(portCounters, iface, defaultMissingCounterValue, "SAI_PORT_STAT_IF_OUT_UCAST_PKTS", "SAI_PORT_STAT_IF_OUT_NON_UCAST_PKTS"),
			TxBps:  showcalc.CalculateByteRate(txBps),
			TxUtil: showcalc.CalculateUtil(txBps, portSpeed),
			TxErr:  showcalc.GetFieldValueString(portCounters, iface, defaultMissingCounterValue, "SAI_PORT_STAT_IF_OUT_ERRORS"),
			TxDrp:  showcalc.GetFieldValueString(portCounters, iface, defaultMissingCounterValue, "SAI_PORT_STAT_IF_OUT_DISCARDS"),
			TxOvr:  showcalc.GetFieldValueString(portCounters, iface, defaultMissingCounterValue, "SAI_PORT_STAT_ETHER_TX_OVERSIZE_PKTS"),
		}
	}
	return response, nil
}

var allPortErrors = [][]string{
	{"oper_error_status", "oper_error_status_time"},
	{"mac_local_fault_count", "mac_local_fault_time"},
	{"mac_remote_fault_count", "mac_remote_fault_time"},
	{"fec_sync_loss_count", "fec_sync_loss_time"},
	{"fec_alignment_loss_count", "fec_alignment_loss_time"},
	{"high_ser_error_count", "high_ser_error_time"},
	{"high_ber_error_count", "high_ber_error_time"},
	{"data_unit_crc_error_count", "data_unit_crc_error_time"},
	{"data_unit_misalignment_error_count", "data_unit_misalignment_error_time"},
	{"signal_local_error_count", "signal_local_error_time"},
	{"crc_rate_count", "crc_rate_time"},
	{"data_unit_size_count", "data_unit_size_time"},
	{"code_group_error_count", "code_group_error_time"},
	{"no_rx_reachability_count", "no_rx_reachability_time"},
}

func getInterfaceErrors(options sdc.OptionMap) ([]byte, error) {
	intf, ok := options["interface"].String()
	if !ok {
		return nil, fmt.Errorf("No interface name passed in as option")
	}

	// Query Port Operational Errors Table from STATE_DB
	queries := [][]string{
		{"STATE_DB", "PORT_OPERR_TABLE", intf},
	}
	portErrorsTbl, _ := GetMapFromQueries(queries)
	portErrorsTbl = RemapAliasToPortName(portErrorsTbl)

	// Format the port errors data
	portErrors := make([]map[string]string, 0, len(allPortErrors)+1)
	// Iterate through all port errors types and create the result
	for _, portError := range allPortErrors {
		count := "0"
		timestamp := "Never"
		if portErrorsTbl != nil {
			if val, ok := portErrorsTbl[portError[0]]; ok {
				count = fmt.Sprintf("%v", val)
			}
			if val, ok := portErrorsTbl[portError[1]]; ok {
				timestamp = fmt.Sprintf("%v", val)
			}
		}

		portErrors = append(portErrors, map[string]string{
			"Port Errors":         strings.Replace(strings.Replace(portError[0], "_", " ", -1), " count", "", -1),
			"Count":               count,
			"Last timestamp(UTC)": timestamp},
		)
	}

	// Convert [][]string to []byte using JSON serialization
	return json.Marshal(portErrors)
}

func getFrontPanelPorts(intf string) ([]string, error) {
	// Get the front panel ports from the SONiC CONFIG_DB
	queries := [][]string{
		{"CONFIG_DB", "PORT"},
	}
	frontPanelPorts, err := GetMapFromQueries(queries)
	if err != nil {
		log.Errorf("Failed to get front panel ports: %v", err)
		return nil, err
	}

	// If intf is specified, return only that interface
	if intf != "" {
		if _, ok := frontPanelPorts[intf]; !ok {
			return nil, fmt.Errorf("interface %s not found in front panel ports", intf)
		}
		return []string{intf}, nil
	}

	// If no specific interface is requested, return all front panel ports
	ports := make([]string, 0, len(frontPanelPorts))
	for key := range frontPanelPorts {
		ports = append(ports, key)
	}
	return ports, nil
}

func getInterfaceFecStatus(options sdc.OptionMap) ([]byte, error) {
	intf, _ := options["interface"].String()

	ports, err := getFrontPanelPorts(intf)
	if err != nil {
		log.Errorf("Failed to get front panel ports: %v", err)
		return nil, err
	}
	ports = showcalc.NatsortInterfaces(ports)

	portFecStatus := make([]map[string]string, 0, len(ports)+1)
	for i := range ports {
		port := ports[i]
		adminFecStatus := ""
		operStatus := ""
		operFecStatus := ""

		// Query port admin FEC status and operation status from APPL_DB
		queries := [][]string{
			{"APPL_DB", AppDBPortTable, port},
		}
		data, err := GetMapFromQueries(queries)
		if err != nil {
			log.Errorf("Failed to get admin FEC status for port %s: %v", port, err)
			return nil, err
		}
		if _, ok := data["fec"]; !ok {
			adminFecStatus = "N/A"
		} else {
			adminFecStatus = fmt.Sprint(data["fec"])
		}
		if _, ok := data["oper_status"]; !ok {
			operStatus = "N/A"
		} else {
			operStatus = fmt.Sprint(data["oper_status"])
		}

		// Query port's oper FEC status from STATE_DB
		queries = [][]string{
			{"STATE_DB", StateDBPortTable, port},
		}
		data, err = GetMapFromQueries(queries)
		if err != nil {
			log.Errorf("Failed to get oper FEC status for port %s: %v", port, err)
			return nil, err
		}
		if _, ok := data["fec"]; !ok {
			operFecStatus = "N/A"
		} else {
			operFecStatus = fmt.Sprint(data["fec"])
		}

		if operStatus != "up" {
			// If port is down or oper FEC status is not available, set it to "N/A"
			operFecStatus = "N/A"
		}
		portFecStatus = append(portFecStatus, map[string]string{"Interface": port, "FEC Oper": operFecStatus, "FEC Admin": adminFecStatus})
	}

	return json.Marshal(portFecStatus)
}
