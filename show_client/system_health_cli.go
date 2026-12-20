package show_client

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"

	"github.com/sonic-net/sonic-gnmi/internal/showcalc"
	sdc "github.com/sonic-net/sonic-gnmi/sonic_data_client"
	sdcfg "github.com/sonic-net/sonic-gnmi/sonic_db_config"

	log "github.com/golang/glog"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type DpuStateRow = showcalc.DpuStateRow

func getSystemHealthDpu(options sdc.OptionMap) ([]byte, error) {
	log.V(2).Infof("getSystemHealthDpu: called with options: %v", getOptionsKeys(options))

	// Get module name from options
	moduleName := "all" // default to all modules
	if moduleStr, ok := options["dpu"].String(); ok {
		moduleName = moduleStr
		log.V(2).Infof("getSystemHealthDpu: filtering for module: %s", moduleName)
	}

	// Get data for specified module(s) using direct chassis database connection
	log.V(2).Infof("getSystemHealthDpu: getting data for module: %s", moduleName)
	stateData, err := getChassisDataDirect(moduleName)
	if err != nil {
		return nil, err
	}

	// Process the data
	var allRows []DpuStateRow
	for moduleName, stateInfo := range stateData {
		stateInfoMap, ok := stateInfo.(map[string]interface{})
		if !ok {
			log.V(2).Infof("getSystemHealthDpu: skipping invalid state info for module: %s", moduleName)
			continue
		}

		// Create rows for this module
		rows := showcalc.CreateDpuStateRowsFromData(moduleName, stateInfoMap)
		allRows = append(allRows, rows...)
	}

	// Sort results by DPU name for consistent ordering
	sort.Slice(allRows, func(i, j int) bool {
		return allRows[i].Name < allRows[j].Name
	})

	// If no rows found, return not found error
	if len(allRows) == 0 {
		log.V(2).Infof("getSystemHealthDpu: module %s not found", moduleName)
		return nil, status.Errorf(codes.NotFound, "module %s not found", moduleName)
	}

	// Convert to JSON
	jsonData, err := json.Marshal(allRows)
	if err != nil {
		log.Errorf("getSystemHealthDpu: error marshaling result: %v", err)
		return nil, fmt.Errorf("failed to marshal result: %w", err)
	}

	log.V(2).Infof("getSystemHealthDpu: returning: %s", string(jsonData))
	return jsonData, nil
}

// Get data from chassis database using GetMapFromQueries
func getChassisDataDirect(moduleName string) (map[string]interface{}, error) {
	// Check whether CHASSIS_STATE_DB is present in the runtime database config.
	// On non-chassis platforms, database_config.json strips it at container startup.
	dbList, err := sdcfg.GetDbList(sdcfg.SONIC_DEFAULT_NAMESPACE)
	if err != nil {
		return nil, fmt.Errorf("getChassisDataDirect: failed to get DB list: %w", err)
	}
	if !slices.Contains(dbList, ChassisStateDB) {
		log.V(2).Infof("getChassisDataDirect: %s not present on this platform, skipping", ChassisStateDB)
		return make(map[string]interface{}), nil
	}

	var queries [][]string
	if moduleName != "" && moduleName != "all" {
		queries = [][]string{
			{ChassisStateDB, "DPU_STATE", moduleName},
		}
	} else {
		queries = [][]string{
			{ChassisStateDB, "DPU_STATE"},
		}
	}

	data, err := GetMapFromQueries(queries)
	if err != nil {
		log.Errorf("Unable to get data from queries %v, got err: %v", queries, err)
		return nil, err
	}

	if len(data) == 0 {
		log.V(2).Infof("No DPU_STATE keys found for module: %s", moduleName)
	}

	if moduleName != "" && moduleName != "all" && len(data) > 0 {
		data = map[string]interface{}{
			moduleName: data,
		}
	}

	return data, nil
}
