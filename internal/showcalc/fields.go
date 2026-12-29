// Package showcalc holds the pure data helpers used by the show_client
// commands. It has no swss-common, database or exec dependencies, so it can be
// built and tested without CGo.
package showcalc

import (
	"fmt"
	"sort"
	"strconv"

	natural "github.com/maruel/natural"
)

const base10 = 10

// RemapAliasToPortName re-keys portData from interface aliases to port names
// using aliasMap. Maps not keyed by alias are returned unchanged.
func RemapAliasToPortName(portData map[string]interface{}, aliasMap map[string]string) map[string]interface{} {
	needRemap := false
	for key := range portData {
		if _, isAlias := aliasMap[key]; isAlias {
			needRemap = true
			break
		}
	}

	if !needRemap { // Not an alias keyed map, no-op
		return portData
	}

	remapped := make(map[string]interface{})
	for alias, val := range portData {
		if portName, ok := aliasMap[alias]; ok {
			remapped[portName] = val
		}
	}
	return remapped
}

func GetFieldValueString(data map[string]interface{}, key string, defaultValue string, field string) string {
	entry, ok := data[key].(map[string]interface{})
	if !ok {
		return defaultValue
	}

	value, ok := entry[field]
	if !ok {
		return defaultValue
	}
	return fmt.Sprint(value)
}

func GetSumFields(data map[string]interface{}, key string, defaultValue string, fields ...string) (sum string) {
	defer func() {
		if r := recover(); r != nil {
			sum = defaultValue
		}
	}()
	var total int64
	for _, field := range fields {
		value := GetFieldValueString(data, key, defaultValue, field)
		if intValue, err := strconv.ParseInt(value, base10, 64); err != nil {
			return defaultValue
		} else {
			total += intValue
		}
	}
	return strconv.FormatInt(total, base10)
}

func CalculateDiffCounters(oldCounter string, newCounter string, defaultValue string) string {
	if oldCounter == defaultValue || newCounter == defaultValue {
		return defaultValue
	}
	oldCounterValue, err := strconv.ParseInt(oldCounter, base10, 64)
	if err != nil {
		return defaultValue
	}
	newCounterValue, err := strconv.ParseInt(newCounter, base10, 64)
	if err != nil {
		return defaultValue
	}
	return strconv.FormatInt(newCounterValue-oldCounterValue, base10)
}

// NatsortInterfaces sorts interfaces in place in natural order and returns it.
func NatsortInterfaces(interfaces []string) []string {
	sort.Sort(natural.StringSlice(interfaces))
	return interfaces
}
