package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/ioutil"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/Workiva/go-datastructures/queue"
	"github.com/agiledragon/gomonkey/v2"
	"github.com/alicebob/miniredis/v2"
	"github.com/google/gnxi/utils/xpath"
	gnmipb "github.com/openconfig/gnmi/proto/gnmi"
	"github.com/redis/go-redis/v9"
	spb "github.com/sonic-net/sonic-gnmi/proto"
	sdcfg "github.com/sonic-net/sonic-gnmi/sonic_db_config"
	ssc "github.com/sonic-net/sonic-gnmi/sonic_service_client"
	"github.com/sonic-net/sonic-gnmi/swsscommon"
	"github.com/sonic-net/sonic-gnmi/test_utils"
)

var testFile = func() string {
	root, err := checkPointPath()
	if err != nil {
		panic(err)
	}
	return filepath.Join(root, "ut.cp.json")
}()

func TestMixedDbWorkPath(t *testing.T) {
	t.Run("uses TMPDIR when set", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("TMPDIR", dir)
		if got := mixedDbWorkPath(); got != dir {
			t.Errorf("work directory = %q, want %q", got, dir)
		}
	})
	t.Run("defaults to /tmp when TMPDIR is empty", func(t *testing.T) {
		t.Setenv("TMPDIR", "")
		if got := mixedDbWorkPath(); got != "/tmp" {
			t.Errorf("work directory = %q, want /tmp", got)
		}
	})
}

type readBatchHook struct{ sizes []int }

func (h *readBatchHook) DialHook(next redis.DialHook) redis.DialHook          { return next }
func (h *readBatchHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook { return next }
func (h *readBatchHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		if len(cmds) > 0 && cmds[0].Name() == "hgetall" {
			h.sizes = append(h.sizes, len(cmds))
		}
		return next(ctx, cmds)
	}
}

func TestMixedDbClientGetPipelinedKeys(t *testing.T) {
	mr := miniredis.RunT(t)
	rc := redis.NewClient(&redis.Options{Addr: mr.Addr(), MaxRetries: -1})
	defer rc.Close()
	hook := &readBatchHook{}
	rc.AddHook(hook)
	orig := RedisDbMap
	RedisDbMap = map[string]*redis.Client{"test:CONFIG_DB": rc}
	defer func() { RedisDbMap = orig }()
	patches := gomonkey.ApplyFunc(sdcfg.CheckDbMultiNamespace, func() (bool, error) { return false, nil })
	defer patches.Reset()
	patches.ApplyFunc(GetTableKeySeparatorByDBKey, func(string, swsscommon.SonicDBKey) (string, error) { return "|", nil })
	t.Setenv("SONIC_GNMI_CHECKPOINT_DIR", t.TempDir())
	dbkey := swsscommon.NewSonicDBKey()
	defer swsscommon.DeleteSonicDBKey(dbkey)
	c := &MixedDbClient{mapkey: "test", target: "CONFIG_DB", dbkey: dbkey, encoding: gnmipb.Encoding_JSON_IETF}
	for i := 0; i < 513; i++ {
		key := fmt.Sprint(i)
		mr.HSet("VNET_ROUTE_TUNNEL|"+key, "endpoint", key, "members@", "a,b", "NULL", "NULL")
		c.paths = append(c.paths, &gnmipb.Path{Elem: []*gnmipb.PathElem{{Name: "CONFIG_DB"}, {Name: "localhost"}, {Name: "VNET_ROUTE_TUNNEL"}, {Name: key}}})
	}
	values, err := c.Get(nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(values) != 513 {
		t.Fatalf("values=%d", len(values))
	}
	if !reflect.DeepEqual(hook.sizes, []int{256, 256, 1}) {
		t.Fatalf("pipeline batches=%v", hook.sizes)
	}
	for i, v := range values {
		var got map[string]interface{}
		if err := json.Unmarshal(v.Val.GetJsonIetfVal(), &got); err != nil {
			t.Fatal(err)
		}
		if got["endpoint"] != fmt.Sprint(i) || !reflect.DeepEqual(got["members"], []interface{}{"a", "b"}) {
			t.Fatalf("path %d: %v", i, got)
		}
		if _, ok := got["NULL"]; ok {
			t.Fatal("NULL placeholder leaked")
		}
		if v.Path != c.paths[i] {
			t.Fatal("response path order changed")
		}
	}
	// Prefix-relative duplicate paths preserve multiplicity and field conversion.
	c.prefix = &gnmipb.Path{Elem: []*gnmipb.PathElem{{Name: "CONFIG_DB"}, {Name: "localhost"}}}
	entry := &gnmipb.Path{Elem: []*gnmipb.PathElem{{Name: "VNET_ROUTE_TUNNEL"}, {Name: "0"}}}
	c.paths = []*gnmipb.Path{entry, entry}
	values, err = c.Get(nil)
	if err != nil || len(values) != 2 || !reflect.DeepEqual(values[0].Val, values[1].Val) {
		t.Fatalf("duplicate paths: %v %v", values, err)
	}
	// Errors must not turn into partial or successful replies.
	mr.Del("VNET_ROUTE_TUNNEL|0")
	if values, err = c.Get(nil); err == nil || values != nil {
		t.Fatalf("missing key: %v %v", values, err)
	}
	mr.Set("VNET_ROUTE_TUNNEL|0", "wrong-type")
	if values, err = c.Get(nil); err == nil || values != nil {
		t.Fatalf("wrong type: %v %v", values, err)
	}
	// A checkpoint takes precedence even when Redis contains the wrong type.
	checkpoint := filepath.Join(os.Getenv("SONIC_GNMI_CHECKPOINT_DIR"), "config.cp.json")
	if err := os.WriteFile(checkpoint, []byte(`{"VNET_ROUTE_TUNNEL":{"0":{"endpoint":"checkpoint"}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	hook.sizes = nil
	values, err = c.Get(nil)
	if err != nil || len(values) != 2 || len(hook.sizes) != 0 {
		t.Fatalf("checkpoint not preferred: %v %v batches=%v", values, err, hook.sizes)
	}
	if string(values[0].Val.GetJsonIetfVal()) != `{"endpoint":"checkpoint"}` {
		t.Fatalf("checkpoint value: %s", values[0].Val.GetJsonIetfVal())
	}
}

func TestMixedDbClientGetPipelineEligibility(t *testing.T) {
	patches := gomonkey.ApplyFunc(GetTableKeySeparatorByDBKey, func(string, swsscommon.SonicDBKey) (string, error) { return "|", nil })
	defer patches.Reset()
	path := func(elems ...string) *gnmipb.Path {
		p := &gnmipb.Path{}
		for _, elem := range elems {
			p.Elem = append(p.Elem, &gnmipb.PathElem{Name: elem})
		}
		return p
	}
	entry := path("CONFIG_DB", "localhost", "PORT", "Ethernet0")
	for _, other := range []*gnmipb.Path{
		path("CONFIG_DB", "localhost", "PORT"),
		path("CONFIG_DB", "localhost", "PORT", "Ethernet0", "admin_status"),
		path("CONFIG_DB", "localhost", "PORT", "Ethernet0", "members", "0"),
		{Elem: []*gnmipb.PathElem{{Name: "CONFIG_DB"}, {Name: "localhost"}, {Name: "PORT", Key: map[string]string{"key": "Ethernet0"}}}},
	} {
		c := MixedDbClient{target: "CONFIG_DB", encoding: gnmipb.Encoding_JSON_IETF, paths: []*gnmipb.Path{entry, other}}
		if _, handled, err := c.getConfigKeys(); handled || err != nil {
			t.Fatalf("non-entry query captured: %v %v", other, err)
		}
	}
}

type checkpointService struct {
	ssc.FakeClient
	created string
	deleted string
}

func (s *checkpointService) CreateCheckPoint(path string) error {
	s.created = path
	return nil
}

func (s *checkpointService) DeleteCheckPoint(path string) error {
	s.deleted = path
	return nil
}

func TestCheckPointPath(t *testing.T) {
	t.Setenv("SONIC_GNMI_CHECKPOINT_DIR", "/tmp/checkpoint")
	got, err := checkPointPath()
	if err != nil {
		t.Fatalf("checkPointPath() error = %v", err)
	}
	if got != "/tmp/checkpoint" {
		t.Fatalf("checkPointPath() = %q, want /tmp/checkpoint", got)
	}

	t.Setenv("SONIC_GNMI_CHECKPOINT_DIR", "")
	got, err = checkPointPath()
	if err != nil {
		t.Fatalf("checkPointPath() error = %v", err)
	}
	if got != CHECK_POINT_PATH {
		t.Fatalf("checkPointPath() = %q, want %q", got, CHECK_POINT_PATH)
	}

	t.Setenv("SONIC_GNMI_CHECKPOINT_DIR", "tmp/checkpoint")
	if _, err := checkPointPath(); err == nil {
		t.Fatal("checkPointPath() accepted a relative path")
	}
}

func TestCheckpointPathCallers(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("SONIC_GNMI_CHECKPOINT_DIR", dir)
	checkpoint := []byte(`{"TEST_TABLE":{"key":{"field":"sentinel"}}}`)
	if err := os.WriteFile(filepath.Join(dir, "config.cp.json"), checkpoint, 0644); err != nil {
		t.Fatal(err)
	}

	service := &checkpointService{}
	patches := gomonkey.ApplyFunc(ssc.NewDbusClient, func() (ssc.Service, error) {
		return service, nil
	})
	defer patches.Reset()
	patches.ApplyFunc(sdcfg.CheckDbMultiNamespace, func() (bool, error) {
		return false, nil
	})

	client := &MixedDbClient{}
	if err := client.SetIncrementalConfig(nil, nil, nil); err != nil {
		t.Fatalf("SetIncrementalConfig() error = %v", err)
	}
	wantCheckpoint := filepath.Join(dir, "config")
	if service.created != wantCheckpoint {
		t.Fatalf("CreateCheckPoint() path = %q, want %q", service.created, wantCheckpoint)
	}
	if service.deleted != wantCheckpoint {
		t.Fatalf("DeleteCheckPoint() path = %q, want %q", service.deleted, wantCheckpoint)
	}
	got, err := client.jClient.Get([]string{"TEST_TABLE", "key", "field"})
	if err != nil {
		t.Fatalf("checkpoint read after SetIncrementalConfig() error = %v", err)
	}
	if string(got) != `"sentinel"` {
		t.Fatalf("checkpoint value after SetIncrementalConfig() = %s, want %q", got, "sentinel")
	}

	path := &gnmipb.Path{Elem: []*gnmipb.PathElem{
		{Name: "CONFIG_DB"},
		{Name: "localhost"},
		{Name: "TEST_TABLE"},
		{Name: "key"},
		{Name: "field"},
	}}
	readClient := &MixedDbClient{paths: []*gnmipb.Path{path}}
	values, err := readClient.GetCheckPoint()
	if err != nil {
		t.Fatalf("GetCheckPoint() error = %v", err)
	}
	if len(values) != 1 {
		t.Fatalf("GetCheckPoint() returned %d values, want 1", len(values))
	}
	if got := string(values[0].Val.GetJsonIetfVal()); got != `"sentinel"` {
		t.Fatalf("GetCheckPoint() value = %s, want %q", got, "sentinel")
	}
}

func TestCheckpointPathCallersRejectRelativePath(t *testing.T) {
	t.Setenv("SONIC_GNMI_CHECKPOINT_DIR", "tmp/checkpoint")
	dbusCalled := false
	dbConfigCalled := false
	patches := gomonkey.ApplyFunc(ssc.NewDbusClient, func() (ssc.Service, error) {
		dbusCalled = true
		return nil, errors.New("unexpected D-Bus call")
	})
	defer patches.Reset()
	patches.ApplyFunc(sdcfg.CheckDbMultiNamespace, func() (bool, error) {
		dbConfigCalled = true
		return false, errors.New("unexpected database-config call")
	})

	wantErr := `SONIC_GNMI_CHECKPOINT_DIR must be absolute: "tmp/checkpoint"`
	client := &MixedDbClient{}
	if err := client.SetIncrementalConfig(nil, nil, nil); err == nil || err.Error() != wantErr {
		t.Fatalf("SetIncrementalConfig() error = %v, want %q", err, wantErr)
	}
	if _, err := client.GetCheckPoint(); err == nil || err.Error() != wantErr {
		t.Fatalf("GetCheckPoint() error = %v, want %q", err, wantErr)
	}
	client.target = "CONFIG_DB"
	if _, err := client.Get(nil); err == nil || err.Error() != wantErr {
		t.Fatalf("Get() error = %v, want %q", err, wantErr)
	}
	if dbusCalled || dbConfigCalled {
		t.Fatalf("relative path reached dependencies: D-Bus = %v, database config = %v", dbusCalled, dbConfigCalled)
	}
}

func JsonEqual(a, b []byte) (bool, error) {
	var j1, j2 interface{}
	var err error
	if err = json.Unmarshal(a, &j1); err != nil {
		return false, err
	}
	if err = json.Unmarshal(b, &j2); err != nil {
		return false, err
	}
	return reflect.DeepEqual(j1, j2), nil
}

func TestJsonClientNegative(t *testing.T) {
	os.Remove(testFile)
	_, err := NewJsonClient(testFile, "")
	if err == nil {
		t.Errorf("Should fail without checkpoint")
	}

	text := "{"
	err = ioutil.WriteFile(testFile, []byte(text), 0644)
	if err != nil {
		t.Errorf("Fail to create test file")
	}
	_, err = NewJsonClient(testFile, "")
	if err == nil {
		t.Errorf("Should fail with invalid checkpoint")
	}
}

func TestJsonClientNamespace(t *testing.T) {
	text := "{}"
	err := ioutil.WriteFile(testFile, []byte(text), 0644)
	if err != nil {
		t.Errorf("Fail to create test file")
	}
	_, err = NewJsonClient(testFile, "localhost")
	if err == nil {
		t.Errorf("Should fail with unexpected namespace")
	}

	text = `{"localhost": "localhost"}`
	err = ioutil.WriteFile(testFile, []byte(text), 0644)
	if err != nil {
		t.Errorf("Fail to create test file")
	}
	_, err = NewJsonClient(testFile, "localhost")
	if err == nil {
		t.Errorf("Should fail with invalid namespace")
	}
}

func TestJsonAdd(t *testing.T) {
	text := "{}"
	err := ioutil.WriteFile(testFile, []byte(text), 0644)
	if err != nil {
		t.Errorf("Fail to create test file")
	}
	client, err := NewJsonClient(testFile, "")
	if err != nil {
		t.Errorf("Create client fail: %v", err)
	}
	path_list := [][]string{
		[]string{
			"DASH_QOS",
		},
		[]string{
			"DASH_QOS",
			"qos_02",
		},
		[]string{
			"DASH_QOS",
			"qos_03",
			"bw",
		},
		[]string{
			"DASH_VNET",
			"vnet001",
			"address_spaces",
		},
		[]string{
			"DASH_VNET",
			"vnet002",
			"address_spaces",
			"0",
		},
	}
	value_list := []string{
		`{"qos_01": {"bw": "54321", "cps": "1000", "flows": "300"}}`,
		`{"bw": "10001", "cps": "1001", "flows": "101"}`,
		`"20001"`,
		`["10.250.0.0", "192.168.3.0", "139.66.72.9"]`,
		`"6.6.6.6"`,
	}
	for i := 0; i < len(path_list); i++ {
		path := path_list[i]
		value := value_list[i]
		err = client.Add(path, value)
		if err != nil {
			t.Errorf("Add %v fail: %v", path, err)
		}
		res, err := client.Get(path)
		if err != nil {
			t.Errorf("Get %v fail: %v", path, err)
		}
		ok, err := JsonEqual([]byte(value), res)
		if err != nil {
			t.Errorf("Compare json fail: %v", err)
			return
		}
		if ok != true {
			t.Errorf("%v and %v do not match", value, string(res))
		}
	}
	path := []string{}
	res, err := client.Get(path)
	if err != nil {
		t.Errorf("Get %v fail: %v", path, err)
	}
	t.Logf("Result %s", string(res))
}

func TestJsonAddNegative(t *testing.T) {
	text := "{}"
	err := ioutil.WriteFile(testFile, []byte(text), 0644)
	if err != nil {
		t.Errorf("Fail to create test file")
	}
	client, err := NewJsonClient(testFile, "")
	if err != nil {
		t.Errorf("Create client fail: %v", err)
	}
	path_list := [][]string{
		[]string{
			"DASH_QOS",
		},
		[]string{
			"DASH_QOS",
			"qos_02",
		},
		[]string{
			"DASH_QOS",
			"qos_03",
			"bw",
		},
		[]string{
			"DASH_VNET",
			"vnet001",
			"address_spaces",
		},
		[]string{
			"DASH_VNET",
			"vnet002",
			"address_spaces",
			"0",
		},
		[]string{
			"DASH_VNET",
			"vnet002",
			"address_spaces",
			"abc",
		},
		[]string{
			"DASH_VNET",
			"vnet002",
			"address_spaces",
			"100",
		},
	}
	value_list := []string{
		`{"qos_01": {"bw": "54321", "cps": "1000", "flows": "300"}`,
		`{"bw": "10001", "cps": "1001", "flows": "101"`,
		`20001`,
		`["10.250.0.0", "192.168.3.0", "139.66.72.9"`,
		`"6.6.6.6`,
		`"6.6.6.6"`,
		`"6.6.6.6"`,
	}
	for i := 0; i < len(path_list); i++ {
		path := path_list[i]
		value := value_list[i]
		err = client.Add(path, value)
		if err == nil {
			t.Errorf("Add %v should fail: %v", path, err)
		}
	}
}

func TestJsonReplace(t *testing.T) {
	text := "{}"
	err := ioutil.WriteFile(testFile, []byte(text), 0644)
	if err != nil {
		t.Errorf("Fail to create test file")
	}
	client, err := NewJsonClient(testFile, "")
	if err != nil {
		t.Errorf("Create client fail: %v", err)
	}
	path_list := [][]string{
		[]string{
			"DASH_QOS",
		},
		[]string{
			"DASH_QOS",
			"qos_02",
		},
		[]string{
			"DASH_QOS",
			"qos_03",
			"bw",
		},
		[]string{
			"DASH_VNET",
			"vnet001",
			"address_spaces",
		},
		[]string{
			"DASH_VNET",
			"vnet002",
			"address_spaces",
			"0",
		},
	}
	value_list := []string{
		`{"qos_01": {"bw": "54321", "cps": "1000", "flows": "300"}}`,
		`{"bw": "10001", "cps": "1001", "flows": "101"}`,
		`"20001"`,
		`["10.250.0.0", "192.168.3.0", "139.66.72.9"]`,
		`"6.6.6.6"`,
	}
	replace_value_list := []string{
		`{"qos_01": {"bw": "12345", "cps": "2000", "flows": "500"}}`,
		`{"bw": "20001", "cps": "2002", "flows": "300"}`,
		`"6666"`,
		`["10.250.0.1", "192.168.3.1", "139.66.72.10"]`,
		`"8.8.8.8"`,
	}
	for i := 0; i < len(path_list); i++ {
		path := path_list[i]
		value := value_list[i]
		replace_value := replace_value_list[i]
		err = client.Add(path, value)
		if err != nil {
			t.Errorf("Add %v fail: %v", path, err)
		}
		err = client.Replace(path, replace_value)
		if err != nil {
			t.Errorf("Replace %v fail: %v", path, err)
		}
		res, err := client.Get(path)
		if err != nil {
			t.Errorf("Get %v fail: %v", path, err)
		}
		ok, err := JsonEqual([]byte(replace_value), res)
		if err != nil {
			t.Errorf("Compare json fail: %v", err)
			return
		}
		if ok != true {
			t.Errorf("%v and %v do not match", replace_value, string(res))
		}
	}
	path := []string{}
	res, err := client.Get(path)
	if err != nil {
		t.Errorf("Get %v fail: %v", path, err)
	}
	t.Logf("Result %s", string(res))
}

func TestJsonRemove(t *testing.T) {
	text := "{}"
	err := ioutil.WriteFile(testFile, []byte(text), 0644)
	if err != nil {
		t.Errorf("Fail to create test file")
	}
	client, err := NewJsonClient(testFile, "")
	if err != nil {
		t.Errorf("Create client fail: %v", err)
	}
	path_list := [][]string{
		[]string{
			"DASH_QOS",
		},
		[]string{
			"DASH_QOS",
			"qos_02",
		},
		[]string{
			"DASH_QOS",
			"qos_03",
			"bw",
		},
		[]string{
			"DASH_VNET",
			"vnet001",
			"address_spaces",
		},
		[]string{
			"DASH_VNET",
			"vnet002",
			"address_spaces",
			"0",
		},
	}
	value_list := []string{
		`{"qos_01": {"bw": "54321", "cps": "1000", "flows": "300"}}`,
		`{"bw": "10001", "cps": "1001", "flows": "101"}`,
		`"20001"`,
		`["10.250.0.0", "192.168.3.0", "139.66.72.9"]`,
		`"6.6.6.6"`,
	}
	for i := 0; i < len(path_list); i++ {
		path := path_list[i]
		value := value_list[i]
		err = client.Add(path, value)
		if err != nil {
			t.Errorf("Add %v fail: %v", path, err)
		}
		err = client.Remove(path)
		if err != nil {
			t.Errorf("Remove %v fail: %v", path, err)
		}
		_, err := client.Get(path)
		if err == nil {
			t.Errorf("Get %v should fail: %v", path, err)
		}
	}
}

func TestJsonRemoveNegative(t *testing.T) {
	text := "{}"
	err := ioutil.WriteFile(testFile, []byte(text), 0644)
	if err != nil {
		t.Errorf("Fail to create test file")
	}
	client, err := NewJsonClient(testFile, "")
	if err != nil {
		t.Errorf("Create client fail: %v", err)
	}
	path_list := [][]string{
		[]string{
			"DASH_QOS",
		},
		[]string{
			"DASH_VNET",
			"vnet001",
			"address_spaces",
		},
	}
	value_list := []string{
		`{"qos_01": {"bw": "54321", "cps": "1000", "flows": "300"}}`,
		`["10.250.0.0", "192.168.3.0", "139.66.72.9"]`,
	}
	for i := 0; i < len(path_list); i++ {
		path := path_list[i]
		value := value_list[i]
		err = client.Add(path, value)
		if err != nil {
			t.Errorf("Add %v fail: %v", path, err)
		}
	}

	remove_list := [][]string{
		[]string{
			"DASH_QOS",
			"qos_02",
		},
		[]string{
			"DASH_QOS",
			"qos_03",
			"bw",
		},
		[]string{
			"DASH_VNET",
			"vnet001",
			"address_spaces",
			"abc",
		},
		[]string{
			"DASH_VNET",
			"vnet001",
			"address_spaces",
			"100",
		},
	}
	for i := 0; i < len(remove_list); i++ {
		path := remove_list[i]
		err = client.Remove(path)
		if err == nil {
			t.Errorf("Remove %v should fail: %v", path, err)
		}
	}
}

func TestParseDatabase(t *testing.T) {
	var test_paths []*gnmipb.Path
	var prefix *gnmipb.Path
	var err error

	client := MixedDbClient{
		namespace_cnt: 1,
		container_cnt: 1,
	}
	_, _, err = client.ParseDatabase(prefix, test_paths)
	if err == nil {
		t.Errorf("ParseDatabase should fail for empty path: %v", err)
	}

	test_target := "TEST_DB"
	path, err := xpath.ToGNMIPath("sonic-db:" + test_target + "/localhost" + "/VLAN")
	test_paths = append(test_paths, path)
	target, dbkey1, err := client.ParseDatabase(prefix, test_paths)
	if err != nil {
		t.Errorf("ParseDatabase failed to get target: %v", err)
	}
	defer swsscommon.DeleteSonicDBKey(dbkey1)
	if target != test_target {
		t.Errorf("ParseDatabase return wrong target: %v", target)
	}

	// Smartswitch with multiple asic NPU
	client = MixedDbClient{
		namespace_cnt: 2,
		container_cnt: 2,
	}

	test_target = "TEST_DB"
	path, err = xpath.ToGNMIPath("sonic-db:" + test_target + "/localhost" + "/VLAN")
	test_paths = append(test_paths, path)
	target, dbkey2, err := client.ParseDatabase(prefix, test_paths)
	if err != nil {
		t.Errorf("ParseDatabase failed to get target: %v", err)
	}
	defer swsscommon.DeleteSonicDBKey(dbkey2)
	if target != test_target {
		t.Errorf("ParseDatabase return wrong target: %v", target)
	}

	test_target = "TEST_DB"
	path, err = xpath.ToGNMIPath("sonic-db:" + test_target + "/xyz" + "/VLAN")
	test_paths = append(test_paths, path)
	target, _, err = client.ParseDatabase(prefix, test_paths)
	if err == nil {
		t.Errorf("ParseDatabase should fail for namespace/container")
	}
}

func TestSubscribeInternal(t *testing.T) {
	// Test StreamRun
	{
		pq := queue.NewPriorityQueue(1, false)
		w := sync.WaitGroup{}
		stop := make(chan struct{}, 1)
		client := MixedDbClient{}
		req := gnmipb.SubscriptionList{
			Subscription: nil,
		}
		path, _ := xpath.ToGNMIPath("/abc/dummy")
		client.paths = append(client.paths, path)
		client.dbkey = swsscommon.NewSonicDBKey()
		defer swsscommon.DeleteSonicDBKey(client.dbkey)
		RedisDbMap = nil
		stop <- struct{}{}
		w.Add(1)
		client.StreamRun(pq, stop, &w, &req)
	}

	// Test streamSampleSubscription
	{
		pq := queue.NewPriorityQueue(1, false)
		w := sync.WaitGroup{}
		client := MixedDbClient{}
		sub := gnmipb.Subscription{
			SampleInterval: 1000,
		}
		client.q = pq
		client.w = &w
		client.w.Add(1)
		client.synced.Add(1)
		client.streamSampleSubscription(&sub, false)
	}

	// Test streamSampleSubscription
	{
		pq := queue.NewPriorityQueue(1, false)
		w := sync.WaitGroup{}
		client := MixedDbClient{}
		path, _ := xpath.ToGNMIPath("/abc/dummy")
		sub := gnmipb.Subscription{
			SampleInterval: 1000000000,
			Path:           path,
		}
		RedisDbMap = nil
		client.q = pq
		client.w = &w
		client.w.Add(1)
		client.synced.Add(1)
		client.dbkey = swsscommon.NewSonicDBKey()
		defer swsscommon.DeleteSonicDBKey(client.dbkey)
		client.streamSampleSubscription(&sub, false)
	}

	// Test dbFieldSubscribe
	{
		pq := queue.NewPriorityQueue(1, false)
		w := sync.WaitGroup{}
		client := MixedDbClient{}
		path, _ := xpath.ToGNMIPath("/abc/dummy")
		RedisDbMap = nil
		client.q = pq
		client.w = &w
		client.w.Add(1)
		client.synced.Add(1)
		client.dbkey = swsscommon.NewSonicDBKey()
		defer swsscommon.DeleteSonicDBKey(client.dbkey)
		client.dbFieldSubscribe(path, true, time.Second)
	}

	// Test dbTableKeySubscribe
	{
		pq := queue.NewPriorityQueue(1, false)
		w := sync.WaitGroup{}
		client := MixedDbClient{}
		path, _ := xpath.ToGNMIPath("/abc/dummy")
		RedisDbMap = nil
		client.q = pq
		client.w = &w
		client.w.Add(1)
		client.synced.Add(1)
		client.dbkey = swsscommon.NewSonicDBKey()
		defer swsscommon.DeleteSonicDBKey(client.dbkey)
		client.dbTableKeySubscribe(path, time.Second, true)
	}
}

func mockGetFunc() ([]byte, error) {
	return nil, errors.New("mock error")
}

func TestNonDbClientGetError(t *testing.T) {
	var gnmipbPath *gnmipb.Path = &gnmipb.Path{
		Element: []string{"mockPath"},
	}

	path2Getter := map[*gnmipb.Path]dataGetFunc{
		gnmipbPath: mockGetFunc,
	}

	// Create a NonDbClient with the mocked dataGetFunc
	client := &NonDbClient{
		path2Getter: path2Getter,
	}

	var w *sync.WaitGroup
	_, err := client.Get(w)
	if errors.Is(err, errors.New("mock error")) {
		t.Errorf("Expected error from NonDbClient.Get, got nil")
	}
}

/*
Helper method for receive data from ZmqConsumerStateTable

	consumer: Receive data from consumer
	return:
		true: data received
		false: not receive any data after retry
*/
func ReceiveFromZmq(consumer swsscommon.ZmqConsumerStateTable) bool {
	receivedData := swsscommon.NewKeyOpFieldsValuesQueue()
	defer swsscommon.DeleteKeyOpFieldsValuesQueue(receivedData)
	retry := 0
	for {
		// sender's ZMQ may disconnect, wait and retry for reconnect
		time.Sleep(time.Duration(1000) * time.Millisecond)
		consumer.Pops(receivedData)
		if receivedData.Size() == 0 {
			retry++
			if retry >= 10 {
				return false
			}
		} else {
			return true
		}
	}
}

func TestZmqReconnect(t *testing.T) {
	// create ZMQ server
	db := swsscommon.NewDBConnector(APPL_DB_NAME, SWSS_TIMEOUT, false)
	zmqServer := swsscommon.NewZmqServer("tcp://*:1234")
	var TEST_TABLE string = "DASH_ROUTE"
	consumer := swsscommon.NewZmqConsumerStateTable(db, TEST_TABLE, zmqServer)

	// create ZMQ client side
	zmqAddress := "tcp://127.0.0.1:1234"
	client := MixedDbClient{
		applDB:      swsscommon.NewDBConnector(APPL_DB_NAME, SWSS_TIMEOUT, false),
		tableMap:    map[string]swsscommon.ProducerStateTable{},
		zmqTableMap: map[string]swsscommon.ZmqProducerStateTable{},
		zmqClient:   swsscommon.NewZmqClient(zmqAddress),
	}

	data := map[string]string{}
	var TEST_KEY string = "TestKey"
	client.DbSetTable(TEST_TABLE, TEST_KEY, data)
	if !ReceiveFromZmq(consumer) {
		t.Errorf("Receive data from ZMQ failed")
	}

	// recreate ZMQ server to trigger re-connect
	swsscommon.DeleteZmqConsumerStateTable(consumer)
	swsscommon.DeleteZmqServer(zmqServer)
	zmqServer = swsscommon.NewZmqServer("tcp://*:1234")
	consumer = swsscommon.NewZmqConsumerStateTable(db, TEST_TABLE, zmqServer)

	// send data again, client will reconnect
	client.DbSetTable(TEST_TABLE, TEST_KEY, data)
	if !ReceiveFromZmq(consumer) {
		t.Errorf("Receive data from ZMQ failed")
	}

	client.Close()
	swsscommon.DeleteZmqConsumerStateTable(consumer)
	swsscommon.DeleteZmqClient(client.zmqClient)
	swsscommon.DeleteZmqServer(zmqServer)
	swsscommon.DeleteDBConnector(db)

	for _, client := range zmqClientMap {
		swsscommon.DeleteZmqClient(client)
	}
}

func TestRetryHelper(t *testing.T) {
	// create ZMQ server
	zmqServer := swsscommon.NewZmqServer("tcp://*:2234")

	// create ZMQ client side
	zmqAddress := "tcp://127.0.0.1:2234"
	zmqClient := swsscommon.NewZmqClient(zmqAddress)
	returnError := true
	exeCount := 0
	RetryHelper(
		zmqClient,
		func() (err error) {
			exeCount++
			if returnError {
				returnError = false
				return fmt.Errorf("zmq connection break, endpoint: tcp://127.0.0.1:2234")
			}
			return nil
		})

	if exeCount == 1 {
		t.Errorf("RetryHelper does not retry")
	}

	if exeCount > 2 {
		t.Errorf("RetryHelper retry too much")
	}

	swsscommon.DeleteZmqClient(zmqClient)
	swsscommon.DeleteZmqServer(zmqServer)
}

func TestGetDpuAddress(t *testing.T) {
	// prepare data according to design doc
	// Design doc: https://github.com/sonic-net/SONiC/blob/master/doc/smart-switch/ip-address-assigment/smart-switch-ip-address-assignment.md?plain=1

	if !swsscommon.SonicDBConfigIsInit() {
		swsscommon.SonicDBConfigInitialize()
	}

	var configDb = swsscommon.NewDBConnector("CONFIG_DB", uint(0), true)
	configDb.Flushdb()

	var midPlaneTable = swsscommon.NewTable(configDb, "MID_PLANE_BRIDGE")
	var dpusTable = swsscommon.NewTable(configDb, "DPUS")
	var dhcpPortTable = swsscommon.NewTable(configDb, "DHCP_SERVER_IPV4_PORT")

	// test get DPU address when database not ready
	address, err := getDpuAddress("dpu0")
	if err == nil {
		t.Errorf("get DPU address should failed: %v, but get %s", err, address)
	}

	midPlaneTable.Hset("GLOBAL", "bridge", "bridge-midplane")
	dpusTable.Hset("dpu0", "midplane_interface", "dpu0")

	// test get DPU address when DHCP_SERVER_IPV4_PORT table not ready
	address, err = getDpuAddress("dpu0")
	if err == nil {
		t.Errorf("get DPU address should failed: %v, but get %s", err, address)
	}

	dhcpPortTable.Hset("bridge-midplane|dpu0", "invalidfield", "")

	// test get DPU address when DHCP_SERVER_IPV4_PORT table broken
	address, err = getDpuAddress("dpu0")
	if err == nil {
		t.Errorf("get DPU address should failed: %v, but get %s", err, address)
	}

	dhcpPortTable.Hset("bridge-midplane|dpu0", "ips@", "127.0.0.2,127.0.0.1")

	// test get valid DPU address
	address, err = getDpuAddress("dpu0")
	if err != nil {
		t.Errorf("get DPU address failed: %v", err)
	}

	if address != "127.0.0.2" {
		t.Errorf("get DPU address failed: %v", address)
	}

	// test get invalid DPU address
	address, err = getDpuAddress("dpu_x")
	if err == nil {
		t.Errorf("get invalid DPU address failed")
	}

	if address != "" {
		t.Errorf("get invalid DPU address failed: %v", address)
	}

	// test get ZMQ address
	address, err = getZmqAddress("dpu0", "1234")
	if address != "tcp://127.0.0.2:1234" {
		t.Errorf("get invalid DPU address failed")
	}

	address, err = getZmqAddress("dpu0", "")
	if err == nil {
		t.Errorf("get invalid ZMQ address failed")
	}

	address, err = getZmqAddress("", "1234")
	if err == nil {
		t.Errorf("get invalid ZMQ address failed")
	}

	swsscommon.DeleteTable(midPlaneTable)
	swsscommon.DeleteTable(dpusTable)
	swsscommon.DeleteTable(dhcpPortTable)
	swsscommon.DeleteDBConnector(configDb)
}

func TestGetZmqClient(t *testing.T) {
	if !swsscommon.SonicDBConfigIsInit() {
		swsscommon.SonicDBConfigInitialize()
	}

	var configDb = swsscommon.NewDBConnector("CONFIG_DB", uint(0), true)
	configDb.Flushdb()

	var midPlaneTable = swsscommon.NewTable(configDb, "MID_PLANE_BRIDGE")
	var dpusTable = swsscommon.NewTable(configDb, "DPUS")
	var dhcpPortTable = swsscommon.NewTable(configDb, "DHCP_SERVER_IPV4_PORT")

	midPlaneTable.Hset("GLOBAL", "bridge", "bridge-midplane")
	dpusTable.Hset("dpu0", "midplane_interface", "dpu0")
	dhcpPortTable.Hset("bridge-midplane|dpu0", "ips@", "127.0.0.2,127.0.0.1")

	client, err := getZmqClient("dpu0", "", "")
	if client != nil || err != nil {
		t.Errorf("empty ZMQ port should not get ZMQ client")
	}

	client, err = getZmqClient("dpu0", "1234", "")
	if client == nil {
		t.Errorf("get ZMQ client failed")
	}

	client, err = getZmqClient("", "1234", "")
	if client == nil {
		t.Errorf("get ZMQ client failed")
	}

	err = removeZmqClient(client)
	if err != nil {
		t.Errorf("Remove ZMQ client failed")
	}

	// Remove a removed client should failed
	err = removeZmqClient(client)
	if err == nil {
		t.Errorf("Remove ZMQ client should failed")
	}

	swsscommon.DeleteTable(midPlaneTable)
	swsscommon.DeleteTable(dpusTable)
	swsscommon.DeleteTable(dhcpPortTable)
	swsscommon.DeleteDBConnector(configDb)

	for _, client := range zmqClientMap {
		swsscommon.DeleteZmqClient(client)
	}
}

// saveAndResetTarget2RedisDb saves the current Target2RedisDb map and returns
// a cleanup function that restores it.
func saveAndResetTarget2RedisDb() func() {
	orig := Target2RedisDb
	Target2RedisDb = make(map[string]map[string]*redis.Client)
	return func() { Target2RedisDb = orig }
}

// allRuntimeDbNames returns all DB names from spb.Target_value except OTHERS,
// suitable for mocking sdcfg.GetDbList in initRedisDbClients tests.
func allRuntimeDbNames() []string {
	names := make([]string, 0, len(spb.Target_value))
	for name := range spb.Target_value {
		if name != "OTHERS" {
			names = append(names, name)
		}
	}
	return names
}

func TestInitRedisDbClients(t *testing.T) {
	ns := ""

	t.Run("SkipUnavailableDb", func(t *testing.T) {
		defer saveAndResetTarget2RedisDb()()

		getDbSockCalls := 0
		patches := gomonkey.ApplyFunc(sdcfg.GetDbList, func(_ string) ([]string, error) {
			return allRuntimeDbNames(), nil
		})
		defer patches.Reset()

		patches.ApplyFunc(sdcfg.GetDbAllNamespaces, func() ([]string, error) {
			return []string{ns}, nil
		})

		patches.ApplyFunc(sdcfg.GetDbSock, func(dbName string, _ string) (string, error) {
			getDbSockCalls++
			if dbName == "CHASSIS_STATE_DB" {
				return "", fmt.Errorf("database not available")
			}
			return "/var/run/redis/redis.sock", nil
		})

		initRedisDbClients()

		nsMap, ok := Target2RedisDb[ns]
		if !ok {
			t.Fatal("Expected namespace to exist in Target2RedisDb")
		}
		if _, exists := nsMap["CHASSIS_STATE_DB"]; exists {
			t.Error("CHASSIS_STATE_DB should have been skipped")
		}
		for _, dbName := range []string{"CONFIG_DB", "APPL_DB", "STATE_DB"} {
			if _, exists := nsMap[dbName]; !exists {
				t.Errorf("Expected %s to be initialized", dbName)
			}
		}
		if getDbSockCalls < 2 {
			t.Errorf("Expected GetDbSock to be called multiple times, got %d", getDbSockCalls)
		}
	})

	t.Run("AllDbsAvailable", func(t *testing.T) {
		defer saveAndResetTarget2RedisDb()()

		patches := gomonkey.ApplyFunc(sdcfg.GetDbList, func(_ string) ([]string, error) {
			return allRuntimeDbNames(), nil
		})
		defer patches.Reset()

		patches.ApplyFunc(sdcfg.GetDbAllNamespaces, func() ([]string, error) {
			return []string{ns}, nil
		})

		patches.ApplyFunc(sdcfg.GetDbSock, func(_ string, _ string) (string, error) {
			return "/var/run/redis/redis.sock", nil
		})

		initRedisDbClients()

		nsMap, ok := Target2RedisDb[ns]
		if !ok {
			t.Fatal("Expected namespace to exist in Target2RedisDb")
		}
		for dbName := range spb.Target_value {
			if dbName == "OTHERS" {
				continue
			}
			if _, exists := nsMap[dbName]; !exists {
				t.Errorf("Expected %s to be initialized", dbName)
			}
		}
		if _, exists := nsMap["OTHERS"]; exists {
			t.Error("OTHERS should not be initialized")
		}
	})

	t.Run("GetDbAllNamespacesFails", func(t *testing.T) {
		defer saveAndResetTarget2RedisDb()()

		patches := gomonkey.ApplyFunc(sdcfg.GetDbList, func(_ string) ([]string, error) {
			return allRuntimeDbNames(), nil
		})
		defer patches.Reset()

		patches.ApplyFunc(sdcfg.GetDbAllNamespaces, func() ([]string, error) {
			return nil, fmt.Errorf("namespace retrieval failed")
		})

		initRedisDbClients()

		if len(Target2RedisDb) != 0 {
			t.Errorf("Expected Target2RedisDb to be empty, got %d entries", len(Target2RedisDb))
		}
	})

	t.Run("MultipleDbsFail", func(t *testing.T) {
		defer saveAndResetTarget2RedisDb()()

		failingDbs := map[string]bool{
			"CHASSIS_STATE_DB": true,
			"ASIC_DB":          true,
		}

		patches := gomonkey.ApplyFunc(sdcfg.GetDbList, func(_ string) ([]string, error) {
			return allRuntimeDbNames(), nil
		})
		defer patches.Reset()

		patches.ApplyFunc(sdcfg.GetDbAllNamespaces, func() ([]string, error) {
			return []string{ns}, nil
		})

		patches.ApplyFunc(sdcfg.GetDbSock, func(dbName string, _ string) (string, error) {
			if failingDbs[dbName] {
				return "", fmt.Errorf("DB %s not found", dbName)
			}
			return "/var/run/redis/redis.sock", nil
		})

		initRedisDbClients()

		nsMap, ok := Target2RedisDb[ns]
		if !ok {
			t.Fatal("Expected namespace to exist in Target2RedisDb")
		}
		for dbName := range failingDbs {
			if _, exists := nsMap[dbName]; exists {
				t.Errorf("%s should have been skipped", dbName)
			}
		}
		for _, dbName := range []string{"CONFIG_DB", "APPL_DB", "STATE_DB"} {
			if _, exists := nsMap[dbName]; !exists {
				t.Errorf("Expected %s to be initialized despite other DBs failing", dbName)
			}
		}
	})

	t.Run("GetDbListFails", func(t *testing.T) {
		defer saveAndResetTarget2RedisDb()()

		patches := gomonkey.ApplyFunc(sdcfg.GetDbList, func(_ string) ([]string, error) {
			return nil, fmt.Errorf("DB list retrieval failed")
		})
		defer patches.Reset()

		initRedisDbClients()

		if len(Target2RedisDb) != 0 {
			t.Errorf("Expected Target2RedisDb to be empty when GetDbList fails, got %d entries", len(Target2RedisDb))
		}
	})

	t.Run("GetDbListEmpty", func(t *testing.T) {
		defer saveAndResetTarget2RedisDb()()

		patches := gomonkey.ApplyFunc(sdcfg.GetDbList, func(_ string) ([]string, error) {
			return []string{}, nil
		})
		defer patches.Reset()

		initRedisDbClients()

		if len(Target2RedisDb) != 0 {
			t.Errorf("Expected Target2RedisDb to be empty when DB list is empty, got %d entries", len(Target2RedisDb))
		}
	})

	t.Run("RuntimeDbSetFilters", func(t *testing.T) {
		defer saveAndResetTarget2RedisDb()()

		// Return only a subset of DBs — CHASSIS_STATE_DB is absent from runtime config
		patches := gomonkey.ApplyFunc(sdcfg.GetDbList, func(_ string) ([]string, error) {
			return []string{"CONFIG_DB", "APPL_DB", "STATE_DB"}, nil
		})
		defer patches.Reset()

		patches.ApplyFunc(sdcfg.GetDbAllNamespaces, func() ([]string, error) {
			return []string{ns}, nil
		})

		getDbSockCalls := 0
		patches.ApplyFunc(sdcfg.GetDbSock, func(_ string, _ string) (string, error) {
			getDbSockCalls++
			return "/var/run/redis/redis.sock", nil
		})

		initRedisDbClients()

		nsMap, ok := Target2RedisDb[ns]
		if !ok {
			t.Fatal("Expected namespace to exist in Target2RedisDb")
		}
		// DBs not in the runtime list should be filtered out
		for _, dbName := range []string{"CHASSIS_STATE_DB", "ASIC_DB", "COUNTERS_DB"} {
			if _, exists := nsMap[dbName]; exists {
				t.Errorf("%s should have been filtered by runtimeDbSet", dbName)
			}
		}
		// DBs in the runtime list should be present
		for _, dbName := range []string{"CONFIG_DB", "APPL_DB", "STATE_DB"} {
			if _, exists := nsMap[dbName]; !exists {
				t.Errorf("Expected %s to be initialized", dbName)
			}
		}
		// GetDbSock should only be called for DBs in the runtime set
		if getDbSockCalls != 3 {
			t.Errorf("Expected GetDbSock to be called 3 times, got %d", getDbSockCalls)
		}
	})
}

func TestUseRedisTcpClient(t *testing.T) {
	ns := ""

	t.Run("Disabled", func(t *testing.T) {
		origFlag := UseRedisLocalTcpPort
		UseRedisLocalTcpPort = false
		defer func() { UseRedisLocalTcpPort = origFlag }()

		err := useRedisTcpClient()
		if err != nil {
			t.Fatalf("Expected nil when UseRedisLocalTcpPort is false, got: %v", err)
		}
	})

	t.Run("SkipUnavailableDb", func(t *testing.T) {
		defer saveAndResetTarget2RedisDb()()
		origFlag := UseRedisLocalTcpPort
		UseRedisLocalTcpPort = true
		defer func() { UseRedisLocalTcpPort = origFlag }()

		patches := gomonkey.ApplyFunc(sdcfg.GetDbAllNamespaces, func() ([]string, error) {
			return []string{ns}, nil
		})
		defer patches.Reset()

		patches.ApplyFunc(sdcfg.GetDbTcpAddr, func(dbName string, _ string) (string, error) {
			if dbName == "CHASSIS_STATE_DB" {
				return "", fmt.Errorf("DB CHASSIS_STATE_DB not found")
			}
			return test_utils.TestRedisAddress(), nil
		})

		err := useRedisTcpClient()
		if err != nil {
			t.Fatalf("Expected no error when skipping unavailable DB, got: %v", err)
		}

		nsMap, ok := Target2RedisDb[ns]
		if !ok {
			t.Fatal("Expected namespace to exist in Target2RedisDb")
		}
		if _, exists := nsMap["CHASSIS_STATE_DB"]; exists {
			t.Error("CHASSIS_STATE_DB should have been skipped in TCP mode")
		}
		for _, dbName := range []string{"CONFIG_DB", "APPL_DB", "STATE_DB"} {
			if _, exists := nsMap[dbName]; !exists {
				t.Errorf("Expected %s to be initialized in TCP mode", dbName)
			}
		}
	})

	t.Run("GetDbAllNamespacesFails", func(t *testing.T) {
		defer saveAndResetTarget2RedisDb()()
		origFlag := UseRedisLocalTcpPort
		UseRedisLocalTcpPort = true
		defer func() { UseRedisLocalTcpPort = origFlag }()

		patches := gomonkey.ApplyFunc(sdcfg.GetDbAllNamespaces, func() ([]string, error) {
			return nil, fmt.Errorf("namespace error")
		})
		defer patches.Reset()

		err := useRedisTcpClient()
		if err == nil {
			t.Fatal("Expected error when GetDbAllNamespaces fails")
		}
		if len(Target2RedisDb) != 0 {
			t.Errorf("Expected Target2RedisDb to be empty, got %d entries", len(Target2RedisDb))
		}
	})
}

// setupTestTarget2RedisDb populates Target2RedisDb with real TCP Redis clients
// using the same gomonkey pattern as TestUseRedisTcpClient.
func setupTestTarget2RedisDb(t *testing.T) func() {
	t.Helper()
	restore := saveAndResetTarget2RedisDb()
	origFlag := UseRedisLocalTcpPort
	UseRedisLocalTcpPort = true

	ns := ""
	patches := gomonkey.ApplyFunc(sdcfg.GetDbAllNamespaces, func() ([]string, error) {
		return []string{ns}, nil
	})
	patches.ApplyFunc(sdcfg.GetDbTcpAddr, func(dbName string, _ string) (string, error) {
		return test_utils.TestRedisAddress(), nil
	})

	err := useRedisTcpClient()
	patches.Reset()
	UseRedisLocalTcpPort = origFlag

	if err != nil {
		restore()
		t.Fatalf("useRedisTcpClient failed: %v", err)
	}

	return func() {
		for _, nsMap := range Target2RedisDb {
			for _, rc := range nsMap {
				rc.FlushDB(context.Background())
			}
		}
		restore()
	}
}

func TestParsePath(t *testing.T) {
	t.Run("TwoElements_TableOnly", func(t *testing.T) {
		pathG2S := make(map[*gnmipb.Path][]tablePath)
		prefix := &gnmipb.Path{Target: "STATE_DB"}
		path := &gnmipb.Path{Elem: []*gnmipb.PathElem{{Name: "NEIGH_STATE_TABLE"}}}
		err := parsePath(prefix, path, &pathG2S)
		if err != nil {
			t.Fatalf("parsePath failed: %v", err)
		}
		for _, tblPaths := range pathG2S {
			if tblPaths[0].tableName != "NEIGH_STATE_TABLE" {
				t.Errorf("expected tableName NEIGH_STATE_TABLE, got %v", tblPaths[0].tableName)
			}
			if tblPaths[0].tableKey != "" {
				t.Errorf("expected empty tableKey, got %v", tblPaths[0].tableKey)
			}
		}
	})

	t.Run("ThreeElements_STATE_DB", func(t *testing.T) {
		pathG2S := make(map[*gnmipb.Path][]tablePath)
		prefix := &gnmipb.Path{Target: "STATE_DB"}
		path := &gnmipb.Path{Elem: []*gnmipb.PathElem{{Name: "NEIGH_STATE_TABLE"}, {Name: "10.0.0.57"}}}
		err := parsePath(prefix, path, &pathG2S)
		if err != nil {
			t.Fatalf("parsePath failed: %v", err)
		}
		for _, tblPaths := range pathG2S {
			if tblPaths[0].tableKey != "10.0.0.57" {
				t.Errorf("expected tableKey 10.0.0.57, got %v", tblPaths[0].tableKey)
			}
		}
	})

	t.Run("ThreeElements_APPL_DB_EscapedRoute", func(t *testing.T) {
		pathG2S := make(map[*gnmipb.Path][]tablePath)
		prefix := &gnmipb.Path{Target: "APPL_DB"}
		path := &gnmipb.Path{Elem: []*gnmipb.PathElem{{Name: "ROUTE_TABLE"}, {Name: "0.0.0.0/0"}}}
		err := parsePath(prefix, path, &pathG2S)
		if err != nil {
			t.Fatalf("parsePath failed: %v", err)
		}
		for _, tblPaths := range pathG2S {
			if tblPaths[0].tableKey != "0.0.0.0/0" {
				t.Errorf("expected tableKey 0.0.0.0/0, got %v", tblPaths[0].tableKey)
			}
		}
	})

	t.Run("FourElements_CompositeKey", func(t *testing.T) {
		pathG2S := make(map[*gnmipb.Path][]tablePath)
		prefix := &gnmipb.Path{Target: "STATE_DB"}
		path := &gnmipb.Path{Elem: []*gnmipb.PathElem{{Name: "VLAN_MEMBER_TABLE"}, {Name: "Vlan100"}, {Name: "Ethernet0"}}}
		err := parsePath(prefix, path, &pathG2S)
		if err != nil {
			t.Fatalf("parsePath failed: %v", err)
		}
		for _, tblPaths := range pathG2S {
			if tblPaths[0].tableKey != "Vlan100|Ethernet0" {
				t.Errorf("expected composite key Vlan100|Ethernet0, got %v", tblPaths[0].tableKey)
			}
		}
	})

	t.Run("FiveElements_CompositeKeyAndField", func(t *testing.T) {
		pathG2S := make(map[*gnmipb.Path][]tablePath)
		prefix := &gnmipb.Path{Target: "STATE_DB"}
		path := &gnmipb.Path{Elem: []*gnmipb.PathElem{{Name: "VLAN_MEMBER_TABLE"}, {Name: "Vlan100"}, {Name: "Ethernet0"}, {Name: "tagging_mode"}}}
		err := parsePath(prefix, path, &pathG2S)
		if err != nil {
			t.Fatalf("parsePath failed: %v", err)
		}
		for _, tblPaths := range pathG2S {
			if tblPaths[0].tableKey != "Vlan100|Ethernet0" {
				t.Errorf("expected key Vlan100|Ethernet0, got %v", tblPaths[0].tableKey)
			}
			if tblPaths[0].field != "tagging_mode" {
				t.Errorf("expected field tagging_mode, got %v", tblPaths[0].field)
			}
		}
	})

	t.Run("InvalidPath_TooManyElements", func(t *testing.T) {
		pathG2S := make(map[*gnmipb.Path][]tablePath)
		prefix := &gnmipb.Path{Target: "STATE_DB"}
		path := &gnmipb.Path{Elem: []*gnmipb.PathElem{{Name: "A"}, {Name: "B"}, {Name: "C"}, {Name: "D"}, {Name: "E"}}}
		err := parsePath(prefix, path, &pathG2S)
		if err == nil {
			t.Errorf("expected error for 6-element path")
		}
	})

	t.Run("COUNTERS_DB_VirtualPath_Ethernet68", func(t *testing.T) {
		cleanup := setupTestTarget2RedisDb(t)
		defer cleanup()

		ns := ""
		rclient := Target2RedisDb[ns]["COUNTERS_DB"]
		rclient.HSet(context.Background(), "COUNTERS_PORT_NAME_MAP", "Ethernet68", "oid:0x1000000000039")

		configDb := Target2RedisDb[ns]["CONFIG_DB"]
		configDb.HSet(context.Background(), "PORT|Ethernet68", "alias", "Ethernet68", "index", "68")
		defer configDb.Del(context.Background(), "PORT|Ethernet68")

		os.Setenv("UNIT_TEST", "1")
		ClearMappings()
		os.Unsetenv("UNIT_TEST")

		pathG2S := make(map[*gnmipb.Path][]tablePath)
		prefix := &gnmipb.Path{Target: "COUNTERS_DB"}
		path := &gnmipb.Path{Elem: []*gnmipb.PathElem{{Name: "COUNTERS"}, {Name: "Ethernet68"}}}
		err := parsePath(prefix, path, &pathG2S)
		if err != nil {
			t.Fatalf("parsePath failed: %v", err)
		}
		for _, tblPaths := range pathG2S {
			if !tblPaths[0].isVirtualPath {
				t.Errorf("expected isVirtualPath=true for COUNTERS/Ethernet68")
			}
			if tblPaths[0].tableKey != "oid:0x1000000000039" {
				t.Errorf("expected tableKey oid:0x1000000000039, got %v", tblPaths[0].tableKey)
			}
		}
	})

	t.Run("COUNTERS_DB_VirtualPath_EthernetWildcard", func(t *testing.T) {
		cleanup := setupTestTarget2RedisDb(t)
		defer cleanup()

		ns := ""
		rclient := Target2RedisDb[ns]["COUNTERS_DB"]
		rclient.HSet(context.Background(), "COUNTERS_PORT_NAME_MAP", "Ethernet68", "oid:0x1000000000039")
		rclient.HSet(context.Background(), "COUNTERS_PORT_NAME_MAP", "Ethernet1", "oid:0x1000000000003")

		configDb := Target2RedisDb[ns]["CONFIG_DB"]
		configDb.HSet(context.Background(), "PORT|Ethernet68", "alias", "Ethernet68", "index", "68")
		configDb.HSet(context.Background(), "PORT|Ethernet1", "alias", "Ethernet1", "index", "1")
		defer configDb.Del(context.Background(), "PORT|Ethernet68", "PORT|Ethernet1")

		os.Setenv("UNIT_TEST", "1")
		ClearMappings()
		os.Unsetenv("UNIT_TEST")

		pathG2S := make(map[*gnmipb.Path][]tablePath)
		prefix := &gnmipb.Path{Target: "COUNTERS_DB"}
		path := &gnmipb.Path{Elem: []*gnmipb.PathElem{{Name: "COUNTERS"}, {Name: "Ethernet*"}}}
		err := parsePath(prefix, path, &pathG2S)
		if err != nil {
			t.Fatalf("parsePath failed: %v", err)
		}
		for _, tblPaths := range pathG2S {
			if len(tblPaths) < 2 {
				t.Fatalf("expected at least 2 tablePaths for Ethernet*, got %d", len(tblPaths))
			}
			for _, tp := range tblPaths {
				if !tp.isVirtualPath {
					t.Errorf("expected isVirtualPath=true for all wildcard paths")
				}
			}
		}
	})
}

func TestProbePathElements(t *testing.T) {
	cleanup := setupTestTarget2RedisDb(t)
	defer cleanup()
	ns := ""

	t.Run("StateDB_KeyExists_StaysAsKey", func(t *testing.T) {
		rclient := Target2RedisDb[ns]["STATE_DB"]
		rclient.HSet(context.Background(), "NEIGH_STATE_TABLE|10.0.0.57", "state", "Established")
		defer rclient.Del(context.Background(), "NEIGH_STATE_TABLE|10.0.0.57")

		pathG2S := map[*gnmipb.Path][]tablePath{
			{}: {{dbNamespace: ns, dbName: "STATE_DB", tableName: "NEIGH_STATE_TABLE", tableKey: "10.0.0.57", delimitor: "|"}},
		}
		if err := probePathElements(&pathG2S); err != nil {
			t.Fatalf("probePathElements failed: %v", err)
		}
		for _, tblPaths := range pathG2S {
			if tblPaths[0].tableKey != "10.0.0.57" {
				t.Errorf("expected tableKey 10.0.0.57, got %v", tblPaths[0].tableKey)
			}
			if tblPaths[0].field != "" {
				t.Errorf("expected empty field, got %v", tblPaths[0].field)
			}
		}
	})

	t.Run("StateDB_FieldExists_ReclassifiedAsField", func(t *testing.T) {
		rclient := Target2RedisDb[ns]["STATE_DB"]
		rclient.HSet(context.Background(), "SWITCH_CAPABILITY", "test_field", "test_value")
		defer rclient.Del(context.Background(), "SWITCH_CAPABILITY")

		pathG2S := map[*gnmipb.Path][]tablePath{
			{}: {{dbNamespace: ns, dbName: "STATE_DB", tableName: "SWITCH_CAPABILITY", tableKey: "test_field", delimitor: "|"}},
		}
		if err := probePathElements(&pathG2S); err != nil {
			t.Fatalf("probePathElements failed: %v", err)
		}
		for _, tblPaths := range pathG2S {
			if tblPaths[0].field != "test_field" {
				t.Errorf("expected field test_field, got %v", tblPaths[0].field)
			}
			if tblPaths[0].tableKey != "" {
				t.Errorf("expected empty tableKey, got %v", tblPaths[0].tableKey)
			}
		}
	})

	t.Run("StateDB_NeitherExists_DefaultsToKey", func(t *testing.T) {
		pathG2S := map[*gnmipb.Path][]tablePath{
			{}: {{dbNamespace: ns, dbName: "STATE_DB", tableName: "NEIGH_STATE_TABLE", tableKey: "10.0.0.99", delimitor: "|"}},
		}
		if err := probePathElements(&pathG2S); err != nil {
			t.Fatalf("probePathElements failed: %v", err)
		}
		for _, tblPaths := range pathG2S {
			if tblPaths[0].tableKey != "10.0.0.99" {
				t.Errorf("expected tableKey 10.0.0.99, got %v", tblPaths[0].tableKey)
			}
		}
	})

	t.Run("APPL_DB_RouteExists_StaysAsKey", func(t *testing.T) {
		rclient := Target2RedisDb[ns]["APPL_DB"]
		rclient.HSet(context.Background(), "ROUTE_TABLE:0.0.0.0/0", "nexthop", "10.0.0.1")
		defer rclient.Del(context.Background(), "ROUTE_TABLE:0.0.0.0/0")

		pathG2S := map[*gnmipb.Path][]tablePath{
			{}: {{dbNamespace: ns, dbName: "APPL_DB", tableName: "ROUTE_TABLE", tableKey: "0.0.0.0/0", delimitor: ":"}},
		}
		if err := probePathElements(&pathG2S); err != nil {
			t.Fatalf("probePathElements failed: %v", err)
		}
		for _, tblPaths := range pathG2S {
			if tblPaths[0].tableKey != "0.0.0.0/0" {
				t.Errorf("expected tableKey 0.0.0.0/0, got %v", tblPaths[0].tableKey)
			}
		}
	})

	t.Run("APPL_DB_NonExistentRoute_DefaultsToKey", func(t *testing.T) {
		pathG2S := map[*gnmipb.Path][]tablePath{
			{}: {{dbNamespace: ns, dbName: "APPL_DB", tableName: "ROUTE_TABLE", tableKey: "0.0.0.0/0", delimitor: ":"}},
		}
		if err := probePathElements(&pathG2S); err != nil {
			t.Fatalf("probePathElements failed: %v", err)
		}
		for _, tblPaths := range pathG2S {
			if tblPaths[0].tableKey != "0.0.0.0/0" {
				t.Errorf("expected tableKey 0.0.0.0/0, got %v", tblPaths[0].tableKey)
			}
		}
	})

	t.Run("VirtualPath_Skipped", func(t *testing.T) {
		pathG2S := map[*gnmipb.Path][]tablePath{
			{}: {{dbNamespace: ns, dbName: "COUNTERS_DB", tableName: "COUNTERS", tableKey: "oid:0x123", delimitor: ":", isVirtualPath: true}},
		}
		if err := probePathElements(&pathG2S); err != nil {
			t.Fatalf("probePathElements failed: %v", err)
		}
		for _, tblPaths := range pathG2S {
			if tblPaths[0].tableKey != "oid:0x123" {
				t.Errorf("virtual path should not be modified")
			}
		}
	})

	t.Run("CompositeKey_Exists", func(t *testing.T) {
		rclient := Target2RedisDb[ns]["STATE_DB"]
		rclient.HSet(context.Background(), "VLAN_MEMBER_TABLE|Vlan100|Ethernet0", "tagging_mode", "tagged")
		defer rclient.Del(context.Background(), "VLAN_MEMBER_TABLE|Vlan100|Ethernet0")

		pathG2S := map[*gnmipb.Path][]tablePath{
			{}: {{dbNamespace: ns, dbName: "STATE_DB", tableName: "VLAN_MEMBER_TABLE", tableKey: "Vlan100|Ethernet0", delimitor: "|"}},
		}
		if err := probePathElements(&pathG2S); err != nil {
			t.Fatalf("probePathElements failed: %v", err)
		}
		for _, tblPaths := range pathG2S {
			if tblPaths[0].tableKey != "Vlan100|Ethernet0" {
				t.Errorf("expected composite key Vlan100|Ethernet0, got %v", tblPaths[0].tableKey)
			}
			if tblPaths[0].field != "" {
				t.Errorf("expected empty field, got %v", tblPaths[0].field)
			}
		}
	})

	t.Run("CompositeKey_SecondPartIsField", func(t *testing.T) {
		rclient := Target2RedisDb[ns]["STATE_DB"]
		rclient.HSet(context.Background(), "VLAN_MEMBER_TABLE|Vlan100", "tagging_mode", "tagged")
		defer rclient.Del(context.Background(), "VLAN_MEMBER_TABLE|Vlan100")

		pathG2S := map[*gnmipb.Path][]tablePath{
			{}: {{dbNamespace: ns, dbName: "STATE_DB", tableName: "VLAN_MEMBER_TABLE", tableKey: "Vlan100|tagging_mode", delimitor: "|"}},
		}
		if err := probePathElements(&pathG2S); err != nil {
			t.Fatalf("probePathElements failed: %v", err)
		}
		for _, tblPaths := range pathG2S {
			if tblPaths[0].tableKey != "Vlan100" {
				t.Errorf("expected tableKey Vlan100, got %v", tblPaths[0].tableKey)
			}
			if tblPaths[0].field != "tagging_mode" {
				t.Errorf("expected field tagging_mode, got %v", tblPaths[0].field)
			}
		}
	})

	t.Run("MissingRedisClient_ReturnsError", func(t *testing.T) {
		pathG2S := map[*gnmipb.Path][]tablePath{
			{}: {{dbNamespace: "bad_ns", dbName: "NONEXISTENT_DB", tableName: "TABLE", tableKey: "key", delimitor: "|"}},
		}
		err := probePathElements(&pathG2S)
		if err == nil {
			t.Errorf("expected error for missing Redis client")
		}
	})
}

func TestPopulateDbtablePath(t *testing.T) {
	cleanup := setupTestTarget2RedisDb(t)
	defer cleanup()

	ns := ""
	rclient := Target2RedisDb[ns]["STATE_DB"]
	rclient.HSet(context.Background(), "NEIGH_STATE_TABLE|10.0.0.57", "state", "Established")
	defer rclient.Del(context.Background(), "NEIGH_STATE_TABLE|10.0.0.57")

	t.Run("ExistingKey", func(t *testing.T) {
		pathG2S := make(map[*gnmipb.Path][]tablePath)
		prefix := &gnmipb.Path{Target: "STATE_DB"}
		path := &gnmipb.Path{Elem: []*gnmipb.PathElem{{Name: "NEIGH_STATE_TABLE"}, {Name: "10.0.0.57"}}}
		err := resolveSubscribePath(prefix, path, &pathG2S)
		if err != nil {
			t.Fatalf("resolveSubscribePath failed: %v", err)
		}
		for _, tblPaths := range pathG2S {
			if tblPaths[0].tableKey != "10.0.0.57" {
				t.Errorf("expected tableKey 10.0.0.57, got %v", tblPaths[0].tableKey)
			}
		}
	})

	t.Run("NonExistentKey_DefaultsToKey", func(t *testing.T) {
		pathG2S := make(map[*gnmipb.Path][]tablePath)
		prefix := &gnmipb.Path{Target: "STATE_DB"}
		path := &gnmipb.Path{Elem: []*gnmipb.PathElem{{Name: "NEIGH_STATE_TABLE"}, {Name: "10.0.0.99"}}}
		err := resolveSubscribePath(prefix, path, &pathG2S)
		if err != nil {
			t.Fatalf("resolveSubscribePath failed: %v", err)
		}
		for _, tblPaths := range pathG2S {
			if tblPaths[0].tableKey != "10.0.0.99" {
				t.Errorf("expected tableKey 10.0.0.99, got %v", tblPaths[0].tableKey)
			}
		}
	})
}

func TestPopulateAllDbtablePath(t *testing.T) {
	cleanup := setupTestTarget2RedisDb(t)
	defer cleanup()

	ns := ""
	rclient := Target2RedisDb[ns]["STATE_DB"]
	rclient.HSet(context.Background(), "NEIGH_STATE_TABLE|10.0.0.57", "state", "Established")
	defer rclient.Del(context.Background(), "NEIGH_STATE_TABLE|10.0.0.57")

	pathG2S := make(map[*gnmipb.Path][]tablePath)
	prefix := &gnmipb.Path{Target: "STATE_DB"}
	paths := []*gnmipb.Path{
		{Elem: []*gnmipb.PathElem{{Name: "NEIGH_STATE_TABLE"}, {Name: "10.0.0.57"}}},
		{Elem: []*gnmipb.PathElem{{Name: "NEIGH_STATE_TABLE"}, {Name: "10.0.0.99"}}},
	}
	err := populateAllDbtablePath(prefix, paths, &pathG2S)
	if err != nil {
		t.Fatalf("populateAllDbtablePath failed: %v", err)
	}
	if len(pathG2S) != 2 {
		t.Errorf("expected 2 entries, got %d", len(pathG2S))
	}
}

func TestValidatePath(t *testing.T) {
	cleanup := setupTestTarget2RedisDb(t)
	defer cleanup()
	ns := ""
	rclient := Target2RedisDb[ns]["STATE_DB"]
	rclient.HSet(context.Background(), "NEIGH_STATE_TABLE|10.0.0.57", "state", "Established")

	t.Run("KeyExists_NoError", func(t *testing.T) {
		pathG2S := map[*gnmipb.Path][]tablePath{
			{}: {{dbNamespace: ns, dbName: "STATE_DB", tableName: "NEIGH_STATE_TABLE", tableKey: "10.0.0.57", delimitor: "|"}},
		}
		if err := ensureKeysExistInRedis(&pathG2S); err != nil {
			t.Errorf("expected no error, got %v", err)
		}
	})

	t.Run("KeyMissing_ReturnsError", func(t *testing.T) {
		pathG2S := map[*gnmipb.Path][]tablePath{
			{}: {{dbNamespace: ns, dbName: "STATE_DB", tableName: "NEIGH_STATE_TABLE", tableKey: "10.0.0.99", delimitor: "|"}},
		}
		if err := ensureKeysExistInRedis(&pathG2S); err == nil {
			t.Errorf("expected error for missing key")
		}
	})

	t.Run("EmptyTableKey_Skipped", func(t *testing.T) {
		pathG2S := map[*gnmipb.Path][]tablePath{
			{}: {{dbNamespace: ns, dbName: "STATE_DB", tableName: "NEIGH_STATE_TABLE", tableKey: "", delimitor: "|"}},
		}
		if err := ensureKeysExistInRedis(&pathG2S); err != nil {
			t.Errorf("expected no error, got %v", err)
		}
	})

	t.Run("VirtualPath_Skipped", func(t *testing.T) {
		pathG2S := map[*gnmipb.Path][]tablePath{
			{}: {{dbNamespace: ns, dbName: "COUNTERS_DB", tableName: "COUNTERS", tableKey: "oid:0xDEAD", delimitor: ":", isVirtualPath: true}},
		}
		if err := ensureKeysExistInRedis(&pathG2S); err != nil {
			t.Errorf("expected no error for virtual path, got %v", err)
		}
	})

	t.Run("MissingRedisClient_ReturnsError", func(t *testing.T) {
		pathG2S := map[*gnmipb.Path][]tablePath{
			{}: {{dbNamespace: "bad_ns", dbName: "NONEXISTENT_DB", tableName: "TABLE", tableKey: "key", delimitor: "|"}},
		}
		if err := ensureKeysExistInRedis(&pathG2S); err == nil {
			t.Errorf("expected error for missing Redis client")
		}
	})
}

func TestTableData2Msi_SkipsEmptyData(t *testing.T) {
	cleanup := setupTestTarget2RedisDb(t)
	defer cleanup()
	ns := ""

	t.Run("STATE_DB_NonExistentKey_Skipped", func(t *testing.T) {
		msi := make(map[string]interface{})
		tblPath := tablePath{dbNamespace: ns, dbName: "STATE_DB", tableName: "NEIGH_STATE_TABLE", tableKey: "10.0.0.99", delimitor: "|"}
		err := TableData2Msi(&tblPath, false, nil, &msi)
		if err != nil {
			t.Errorf("expected no error, got %v", err)
		}
		if len(msi) != 0 {
			t.Errorf("expected empty msi, got %v", msi)
		}
	})

	t.Run("STATE_DB_ExistingKey_ReturnsData", func(t *testing.T) {
		rclient := Target2RedisDb[ns]["STATE_DB"]
		rclient.HSet(context.Background(), "NEIGH_STATE_TABLE|10.0.0.57", "peerType", "e-BGP", "state", "Established")
		defer rclient.Del(context.Background(), "NEIGH_STATE_TABLE|10.0.0.57")

		msi := make(map[string]interface{})
		tblPath := tablePath{dbNamespace: ns, dbName: "STATE_DB", tableName: "NEIGH_STATE_TABLE", tableKey: "10.0.0.57", delimitor: "|"}
		err := TableData2Msi(&tblPath, false, nil, &msi)
		if err != nil {
			t.Errorf("expected no error, got %v", err)
		}
		if len(msi) == 0 {
			t.Errorf("expected data, got empty msi")
		}
	})

	t.Run("APPL_DB_NonExistentRoute_Skipped", func(t *testing.T) {
		msi := make(map[string]interface{})
		tblPath := tablePath{dbNamespace: ns, dbName: "APPL_DB", tableName: "ROUTE_TABLE", tableKey: "0.0.0.0/0", delimitor: ":"}
		err := TableData2Msi(&tblPath, false, nil, &msi)
		if err != nil {
			t.Errorf("expected no error, got %v", err)
		}
		if len(msi) != 0 {
			t.Errorf("expected empty msi, got %v", msi)
		}
	})

	t.Run("APPL_DB_ExistingRoute_ReturnsData", func(t *testing.T) {
		rclient := Target2RedisDb[ns]["APPL_DB"]
		rclient.HSet(context.Background(), "ROUTE_TABLE:0.0.0.0/0", "nexthop", "10.0.0.1", "ifname", "Ethernet0")
		defer rclient.Del(context.Background(), "ROUTE_TABLE:0.0.0.0/0")

		msi := make(map[string]interface{})
		tblPath := tablePath{dbNamespace: ns, dbName: "APPL_DB", tableName: "ROUTE_TABLE", tableKey: "0.0.0.0/0", delimitor: ":"}
		err := TableData2Msi(&tblPath, false, nil, &msi)
		if err != nil {
			t.Errorf("expected no error, got %v", err)
		}
		if len(msi) == 0 {
			t.Errorf("expected data, got empty msi")
		}
	})

	t.Run("COUNTERS_DB_VirtualPath_ExistingData", func(t *testing.T) {
		rclient := Target2RedisDb[ns]["COUNTERS_DB"]
		rclient.HSet(context.Background(), "COUNTERS:oid:0x1000000000039", "SAI_PORT_STAT_IF_IN_OCTETS", "100", "SAI_PORT_STAT_IF_OUT_OCTETS", "200")
		defer rclient.Del(context.Background(), "COUNTERS:oid:0x1000000000039")

		msi := make(map[string]interface{})
		tblPath := tablePath{dbNamespace: ns, dbName: "COUNTERS_DB", tableName: "COUNTERS", tableKey: "oid:0x1000000000039", delimitor: ":", isVirtualPath: true}
		err := TableData2Msi(&tblPath, false, nil, &msi)
		if err != nil {
			t.Errorf("expected no error, got %v", err)
		}
		if len(msi) == 0 {
			t.Errorf("expected counter data, got empty msi")
		}
	})

	t.Run("COUNTERS_DB_VirtualPath_MissingData_Skipped", func(t *testing.T) {
		msi := make(map[string]interface{})
		tblPath := tablePath{dbNamespace: ns, dbName: "COUNTERS_DB", tableName: "COUNTERS", tableKey: "oid:0xDEADBEEF", delimitor: ":", isVirtualPath: true}
		err := TableData2Msi(&tblPath, false, nil, &msi)
		if err != nil {
			t.Errorf("expected no error, got %v", err)
		}
		if len(msi) != 0 {
			t.Errorf("expected empty msi for missing counter OID, got %v", msi)
		}
	})

	t.Run("COUNTERS_DB_JsonTableKey_ReturnsData", func(t *testing.T) {
		rclient := Target2RedisDb[ns]["COUNTERS_DB"]
		rclient.HSet(context.Background(), "COUNTERS:oid:0x1000000000039", "SAI_PORT_STAT_IF_IN_OCTETS", "100")
		defer rclient.Del(context.Background(), "COUNTERS:oid:0x1000000000039")

		msi := make(map[string]interface{})
		tblPath := tablePath{dbNamespace: ns, dbName: "COUNTERS_DB", tableName: "COUNTERS", tableKey: "oid:0x1000000000039", delimitor: ":", jsonTableKey: "Ethernet68", isVirtualPath: true}
		err := TableData2Msi(&tblPath, false, nil, &msi)
		if err != nil {
			t.Errorf("expected no error, got %v", err)
		}
		if _, ok := msi["Ethernet68"]; !ok {
			t.Errorf("expected Ethernet68 in msi, got %v", msi)
		}
	})
}

func TestTableData2TypedValue_ConfigDBWildcardPreservesTables(t *testing.T) {
	cleanup := setupTestTarget2RedisDb(t)
	defer cleanup()

	rclient := Target2RedisDb[""]["CONFIG_DB"]
	rclient.HSet(context.Background(), "DEVICE_METADATA|localhost", "hostname", "sonic")
	rclient.HSet(context.Background(), "PORT|Ethernet0", "admin_status", "up", "lanes@", "1,2")
	rclient.HSet(context.Background(), "NTP_SERVER|10.0.0.1", "NULL", "NULL")
	rclient.Set(context.Background(), "CONFIG_DB_INITIALIZED", "1", 0)

	tblPath := tablePath{dbNamespace: "", dbName: "CONFIG_DB", tableName: "*", delimitor: "|"}
	path := &gnmipb.Path{Elem: []*gnmipb.PathElem{{Name: "*"}}}
	client := DbClient{
		pathG2S:                map[*gnmipb.Path][]tablePath{path: {tblPath}},
		preserveConfigDBTables: true,
	}
	values, err := client.Get(nil)
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	if len(values) != 1 {
		t.Fatalf("Get() returned %d values, want 1", len(values))
	}
	var got map[string]interface{}
	if err := json.Unmarshal(values[0].GetVal().GetJsonIetfVal(), &got); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}

	want := map[string]interface{}{
		"DEVICE_METADATA": map[string]interface{}{
			"localhost": map[string]interface{}{"hostname": "sonic"},
		},
		"PORT": map[string]interface{}{
			"Ethernet0": map[string]interface{}{
				"admin_status": "up",
				"lanes":        []interface{}{"1", "2"},
			},
		},
		"NTP_SERVER": map[string]interface{}{
			"10.0.0.1": map[string]interface{}{},
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("tableData2TypedValue() = %#v, want %#v", got, want)
	}
}

func TestDbClientGet_ConfigDBWildcardLegacyBehavior(t *testing.T) {
	cleanup := setupTestTarget2RedisDb(t)
	defer cleanup()

	rclient := Target2RedisDb[""]["CONFIG_DB"]
	rclient.HSet(context.Background(), "PORT|Ethernet0", "admin_status", "up")

	path := &gnmipb.Path{Elem: []*gnmipb.PathElem{{Name: "*"}}}
	tblPath := tablePath{dbNamespace: "", dbName: "CONFIG_DB", tableName: "*", delimitor: "|"}
	client := DbClient{pathG2S: map[*gnmipb.Path][]tablePath{path: {tblPath}}}
	values, err := client.Get(nil)
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	if got := string(values[0].GetVal().GetJsonIetfVal()); got != `{"Ethernet0":{"admin_status":"up"}}` {
		t.Fatalf("legacy Get() = %s", got)
	}
}

func TestSubscribeTableData2TypedValue(t *testing.T) {
	cleanup := setupTestTarget2RedisDb(t)
	defer cleanup()
	ns := ""
	rclient := Target2RedisDb[ns]["STATE_DB"]

	t.Run("DataExists_ReturnsTrue", func(t *testing.T) {
		rclient.HSet(context.Background(), "NEIGH_STATE_TABLE|10.0.0.57", "peerType", "e-BGP")
		defer rclient.Del(context.Background(), "NEIGH_STATE_TABLE|10.0.0.57")

		tblPaths := []tablePath{{dbNamespace: ns, dbName: "STATE_DB", tableName: "NEIGH_STATE_TABLE", tableKey: "10.0.0.57", delimitor: "|"}}
		val, err, updateReceived := subscribeTableData2TypedValue(tblPaths, nil)
		if err != nil {
			t.Errorf("expected no error, got %v", err)
		}
		if !updateReceived {
			t.Errorf("expected updateReceived=true")
		}
		if val == nil {
			t.Errorf("expected non-nil value")
		}
	})

	t.Run("NoData_ReturnsFalse", func(t *testing.T) {
		tblPaths := []tablePath{{dbNamespace: ns, dbName: "STATE_DB", tableName: "NEIGH_STATE_TABLE", tableKey: "10.0.0.99", delimitor: "|"}}
		_, err, updateReceived := subscribeTableData2TypedValue(tblPaths, nil)
		if err != nil {
			t.Errorf("expected no error, got %v", err)
		}
		if updateReceived {
			t.Errorf("expected updateReceived=false")
		}
	})

	t.Run("MissingField_ContinuesNotErrors", func(t *testing.T) {
		tblPaths := []tablePath{{dbNamespace: ns, dbName: "STATE_DB", tableName: "NEIGH_STATE_TABLE", tableKey: "10.0.0.99", delimitor: "|", field: "nonexistent"}}
		_, err, updateReceived := subscribeTableData2TypedValue(tblPaths, nil)
		if err != nil {
			t.Errorf("expected no error, got %v", err)
		}
		if updateReceived {
			t.Errorf("expected updateReceived=false")
		}
	})

	t.Run("APPL_DB_NonExistentRoute_ReturnsFalse", func(t *testing.T) {
		tblPaths := []tablePath{{dbNamespace: ns, dbName: "APPL_DB", tableName: "ROUTE_TABLE", tableKey: "0.0.0.0/0", delimitor: ":"}}
		_, err, updateReceived := subscribeTableData2TypedValue(tblPaths, nil)
		if err != nil {
			t.Errorf("expected no error, got %v", err)
		}
		if updateReceived {
			t.Errorf("expected updateReceived=false")
		}
	})

	t.Run("JsonField_VirtualPath_ExistingData", func(t *testing.T) {
		countersClient := Target2RedisDb[ns]["COUNTERS_DB"]
		countersClient.HSet(context.Background(), "COUNTERS:oid:0x1000000000039", "SAI_PORT_STAT_PFC_7_RX_PKTS", "2")
		defer countersClient.Del(context.Background(), "COUNTERS:oid:0x1000000000039")

		tblPaths := []tablePath{{
			dbNamespace:   ns,
			dbName:        "COUNTERS_DB",
			tableName:     "COUNTERS",
			tableKey:      "oid:0x1000000000039",
			delimitor:     ":",
			jsonField:     "SAI_PORT_STAT_PFC_7_RX_PKTS",
			jsonTableKey:  "Ethernet68",
			field:         "SAI_PORT_STAT_PFC_7_RX_PKTS",
			isVirtualPath: true,
		}}
		val, err, updateReceived := subscribeTableData2TypedValue(tblPaths, nil)
		if err != nil {
			t.Errorf("expected no error, got %v", err)
		}
		if !updateReceived {
			t.Errorf("expected updateReceived=true")
		}
		if val == nil {
			t.Errorf("expected non-nil value")
		}
	})

	t.Run("JsonField_VirtualPath_MissingData", func(t *testing.T) {
		tblPaths := []tablePath{{
			dbNamespace:   ns,
			dbName:        "COUNTERS_DB",
			tableName:     "COUNTERS",
			tableKey:      "oid:0xDEADBEEF",
			delimitor:     ":",
			jsonField:     "SAI_PORT_STAT_PFC_7_RX_PKTS",
			jsonTableKey:  "Ethernet99",
			field:         "SAI_PORT_STAT_PFC_7_RX_PKTS",
			isVirtualPath: true,
		}}
		_, err, updateReceived := subscribeTableData2TypedValue(tblPaths, nil)
		if err != nil {
			t.Errorf("expected no error, got %v", err)
		}
		if updateReceived {
			t.Errorf("expected updateReceived=false")
		}
	})
}

func TestPollRunDeleteTracking(t *testing.T) {
	cleanup := setupTestTarget2RedisDb(t)
	defer cleanup()
	ns := ""
	rclient := Target2RedisDb[ns]["STATE_DB"]
	rclient.HSet(context.Background(), "NEIGH_STATE_TABLE|10.0.0.57", "peerType", "e-BGP")

	gnmiPath := &gnmipb.Path{Elem: []*gnmipb.PathElem{{Name: "NEIGH_STATE_TABLE"}, {Name: "10.0.0.57"}}}
	c := DbClient{
		pathG2S: map[*gnmipb.Path][]tablePath{
			gnmiPath: {{dbNamespace: ns, dbName: "STATE_DB", tableName: "NEIGH_STATE_TABLE", tableKey: "10.0.0.57", delimitor: "|"}},
		},
	}

	q := queue.NewPriorityQueue(1, false)
	poll := make(chan struct{}, 1)
	var wg sync.WaitGroup
	wg.Add(1)

	go c.PollRun(q, poll, &wg, nil)

	poll <- struct{}{}
	time.Sleep(100 * time.Millisecond)

	rclient.Del(context.Background(), "NEIGH_STATE_TABLE|10.0.0.57")

	poll <- struct{}{}
	time.Sleep(100 * time.Millisecond)

	close(poll)
	wg.Wait()

	var gotUpdate, gotDelete, gotSync bool
	for !q.Empty() {
		items, _ := q.Get(1)
		val := items[0].(Value)
		if val.GetSyncResponse() {
			gotSync = true
		} else if val.GetDelete() != nil {
			gotDelete = true
		} else if val.GetVal() != nil {
			gotUpdate = true
		}
	}
	if !gotUpdate {
		t.Errorf("expected update notification")
	}
	if !gotDelete {
		t.Errorf("expected delete notification")
	}
	if !gotSync {
		t.Errorf("expected sync responses")
	}
}

func TestValidatePaths(t *testing.T) {
	cleanup := setupTestTarget2RedisDb(t)
	defer cleanup()
	ns := ""
	rclient := Target2RedisDb[ns]["STATE_DB"]
	rclient.HSet(context.Background(), "NEIGH_STATE_TABLE|10.0.0.57", "state", "Established")

	t.Run("ExistingPath_NoError", func(t *testing.T) {
		c := DbClient{
			pathG2S: map[*gnmipb.Path][]tablePath{
				{}: {{dbNamespace: ns, dbName: "STATE_DB", tableName: "NEIGH_STATE_TABLE", tableKey: "10.0.0.57", delimitor: "|"}},
			},
		}
		if err := c.ValidatePaths(); err != nil {
			t.Errorf("expected no error, got %v", err)
		}
	})

	t.Run("MissingPath_ReturnsError", func(t *testing.T) {
		c := DbClient{
			pathG2S: map[*gnmipb.Path][]tablePath{
				{}: {{dbNamespace: ns, dbName: "STATE_DB", tableName: "NEIGH_STATE_TABLE", tableKey: "10.0.0.99", delimitor: "|"}},
			},
		}
		if err := c.ValidatePaths(); err == nil {
			t.Errorf("expected error for missing path")
		}
	})

	t.Run("VirtualPath_Skipped", func(t *testing.T) {
		c := DbClient{
			pathG2S: map[*gnmipb.Path][]tablePath{
				{}: {{dbNamespace: ns, dbName: "COUNTERS_DB", tableName: "COUNTERS", tableKey: "oid:0xDEAD", delimitor: ":", isVirtualPath: true}},
			},
		}
		if err := c.ValidatePaths(); err != nil {
			t.Errorf("expected no error for virtual path, got %v", err)
		}
	})
}

// setupMixedDbRedis sets up RedisDbMap for MixedDbClient tests.
func setupMixedDbRedis(t *testing.T, mapkey string) func() {
	t.Helper()
	cleanup := setupTestTarget2RedisDb(t)
	ns := ""
	origRedisDbMap := RedisDbMap
	RedisDbMap = make(map[string]*redis.Client)
	for dbName, rc := range Target2RedisDb[ns] {
		RedisDbMap[mapkey+":"+dbName] = rc
	}
	return func() {
		RedisDbMap = origRedisDbMap
		cleanup()
	}
}

func TestMixedDbClientTableData2TypedValue(t *testing.T) {
	mapkey := ":"
	cleanup := setupMixedDbRedis(t, mapkey)
	defer cleanup()

	ns := ""
	rclient := Target2RedisDb[ns]["STATE_DB"]

	c := MixedDbClient{mapkey: mapkey, encoding: gnmipb.Encoding_JSON_IETF}

	t.Run("DataExists_ReturnsTrue", func(t *testing.T) {
		rclient.HSet(context.Background(), "NEIGH_STATE_TABLE|10.0.0.57", "peerType", "e-BGP")
		defer rclient.Del(context.Background(), "NEIGH_STATE_TABLE|10.0.0.57")

		tblPaths := []tablePath{{dbNamespace: ns, dbName: "STATE_DB", tableName: "NEIGH_STATE_TABLE", tableKey: "10.0.0.57", delimitor: "|"}}
		val, err, updateReceived := c.tableData2TypedValue(tblPaths, nil)
		if err != nil {
			t.Errorf("expected no error, got %v", err)
		}
		if !updateReceived {
			t.Errorf("expected updateReceived=true")
		}
		if val == nil {
			t.Errorf("expected non-nil value")
		}
	})

	t.Run("NoData_ReturnsFalse", func(t *testing.T) {
		tblPaths := []tablePath{{dbNamespace: ns, dbName: "STATE_DB", tableName: "NEIGH_STATE_TABLE", tableKey: "10.0.0.99", delimitor: "|"}}
		_, err, updateReceived := c.tableData2TypedValue(tblPaths, nil)
		if err != nil {
			t.Errorf("expected no error, got %v", err)
		}
		if updateReceived {
			t.Errorf("expected updateReceived=false")
		}
	})

	t.Run("MissingField_ContinuesNotErrors", func(t *testing.T) {
		tblPaths := []tablePath{{dbNamespace: ns, dbName: "STATE_DB", tableName: "NEIGH_STATE_TABLE", tableKey: "10.0.0.99", delimitor: "|", field: "nonexistent", index: -1}}
		_, err, updateReceived := c.tableData2TypedValue(tblPaths, nil)
		if err != nil {
			t.Errorf("expected no error, got %v", err)
		}
		if updateReceived {
			t.Errorf("expected updateReceived=false")
		}
	})

	t.Run("MissingRedisClient_ReturnsError", func(t *testing.T) {
		tblPaths := []tablePath{{dbNamespace: ns, dbName: "NONEXISTENT_DB", tableName: "TABLE", tableKey: "key", delimitor: "|"}}
		_, err, _ := c.tableData2TypedValue(tblPaths, nil)
		if err == nil {
			t.Errorf("expected error for missing Redis client")
		}
	})

	t.Run("IndexField_MissingData_Continues", func(t *testing.T) {
		tblPaths := []tablePath{{dbNamespace: ns, dbName: "STATE_DB", tableName: "NEIGH_STATE_TABLE", tableKey: "10.0.0.99", delimitor: "|", field: "nonexistent", index: 0}}
		_, err, updateReceived := c.tableData2TypedValue(tblPaths, nil)
		if err != nil {
			t.Errorf("expected no error, got %v", err)
		}
		if updateReceived {
			t.Errorf("expected updateReceived=false")
		}
	})
}

func TestMixedDbClientPollRun(t *testing.T) {
	mapkey := ":"
	cleanup := setupMixedDbRedis(t, mapkey)
	defer cleanup()

	ns := ""
	rclient := Target2RedisDb[ns]["STATE_DB"]
	rclient.HSet(context.Background(), "NEIGH_STATE_TABLE|10.0.0.57", "peerType", "e-BGP")

	gnmiPath := &gnmipb.Path{Elem: []*gnmipb.PathElem{{Name: "NEIGH_STATE_TABLE"}, {Name: "10.0.0.57"}}}
	tblPaths := []tablePath{{dbNamespace: ns, dbName: "STATE_DB", tableName: "NEIGH_STATE_TABLE", tableKey: "10.0.0.57", delimitor: "|"}}

	c := MixedDbClient{
		mapkey:   mapkey,
		encoding: gnmipb.Encoding_JSON_IETF,
		paths:    []*gnmipb.Path{gnmiPath},
	}

	patches := gomonkey.ApplyPrivateMethod(&c, "getDbtablePath", func(_ *MixedDbClient, _ *gnmipb.Path, _ *gnmipb.Path) ([]tablePath, error) {
		return tblPaths, nil
	})
	defer patches.Reset()

	q := queue.NewPriorityQueue(1, false)
	poll := make(chan struct{}, 1)
	var wg sync.WaitGroup
	wg.Add(1)

	go c.PollRun(q, poll, &wg, nil)

	poll <- struct{}{}
	time.Sleep(100 * time.Millisecond)

	rclient.Del(context.Background(), "NEIGH_STATE_TABLE|10.0.0.57")

	poll <- struct{}{}
	time.Sleep(100 * time.Millisecond)

	close(poll)
	wg.Wait()

	var gotUpdate, gotDelete, gotSync bool
	for !q.Empty() {
		items, _ := q.Get(1)
		val := items[0].(Value)
		if val.GetSyncResponse() {
			gotSync = true
		} else if val.GetDelete() != nil {
			gotDelete = true
		} else if val.GetVal() != nil {
			gotUpdate = true
		}
	}
	if !gotUpdate {
		t.Errorf("expected update notification")
	}
	if !gotDelete {
		t.Errorf("expected delete notification")
	}
	if !gotSync {
		t.Errorf("expected sync responses")
	}
}

func TestMixedDbClientGet(t *testing.T) {
	mapkey := ":"
	cleanup := setupMixedDbRedis(t, mapkey)
	defer cleanup()

	ns := ""
	rclient := Target2RedisDb[ns]["STATE_DB"]

	gnmiPath := &gnmipb.Path{Elem: []*gnmipb.PathElem{{Name: "NEIGH_STATE_TABLE"}, {Name: "10.0.0.57"}}}
	tblPaths := []tablePath{{dbNamespace: ns, dbName: "STATE_DB", tableName: "NEIGH_STATE_TABLE", tableKey: "10.0.0.57", delimitor: "|"}}

	c := MixedDbClient{
		mapkey:   mapkey,
		encoding: gnmipb.Encoding_JSON_IETF,
		paths:    []*gnmipb.Path{gnmiPath},
	}

	patches := gomonkey.ApplyPrivateMethod(&c, "getDbtablePath", func(_ *MixedDbClient, _ *gnmipb.Path, _ *gnmipb.Path) ([]tablePath, error) {
		return tblPaths, nil
	})
	defer patches.Reset()

	t.Run("DataExists_ReturnsValues", func(t *testing.T) {
		rclient.HSet(context.Background(), "NEIGH_STATE_TABLE|10.0.0.57", "peerType", "e-BGP")
		defer rclient.Del(context.Background(), "NEIGH_STATE_TABLE|10.0.0.57")

		values, err := c.Get(nil)
		if err != nil {
			t.Errorf("expected no error, got %v", err)
		}
		if len(values) == 0 {
			t.Errorf("expected values, got empty")
		}
	})

	t.Run("NoData_ReturnsError", func(t *testing.T) {
		values, err := c.Get(nil)
		if err == nil {
			t.Errorf("expected NOT_FOUND error for missing specific-key path, got nil")
		}
		if len(values) != 0 {
			t.Errorf("expected no values for missing data, got %d", len(values))
		}
	})
}

func TestMixedDbClientGetBufferPoolWatermarks(t *testing.T) {
	sdcfg.Init()
	mapkey := ":"
	cleanup := setupMixedDbRedis(t, mapkey)
	defer cleanup()
	t.Setenv("UNIT_TEST", "1")

	ns := ""
	rclient := Target2RedisDb[ns]["COUNTERS_DB"]
	oid := "oid:0x5000000000001"
	rclient.HSet(context.Background(), "COUNTERS_BUFFER_POOL_NAME_MAP", "ingress_lossless_pool", oid)
	rclient.HSet(context.Background(), "COUNTERS:"+oid, "SAI_BUFFER_POOL_STAT_WATERMARK_BYTES", "100")
	defer func() {
		rclient.Del(context.Background(), "COUNTERS_BUFFER_POOL_NAME_MAP")
		rclient.Del(context.Background(), "COUNTERS:"+oid)
		countersBufferPoolNameByNamespace = nil
	}()

	prefix := &gnmipb.Path{Elem: []*gnmipb.PathElem{
		{Name: "COUNTERS_DB"}, {Name: "localhost"},
	}}
	gnmiPath := &gnmipb.Path{Elem: []*gnmipb.PathElem{{Name: "BUFFER_POOL_WATERMARKS"}}}
	c := MixedDbClient{
		prefix:   prefix,
		mapkey:   mapkey,
		target:   "COUNTERS_DB",
		encoding: gnmipb.Encoding_JSON_IETF,
		paths:    []*gnmipb.Path{gnmiPath},
	}
	c.dbkey = swsscommon.NewSonicDBKey()
	defer swsscommon.DeleteSonicDBKey(c.dbkey)

	t.Run("GetDbtablePath_V2R", func(t *testing.T) {
		tblPaths, err := c.getDbtablePath(gnmiPath, nil)
		if err != nil {
			t.Fatalf("getDbtablePath: %v", err)
		}
		if len(tblPaths) != 1 {
			t.Fatalf("expected 1 table path, got %d", len(tblPaths))
		}
		tp := tblPaths[0]
		if tp.tableName != "COUNTERS" || tp.tableKey != oid {
			t.Fatalf("unexpected COUNTERS mapping: %+v", tp)
		}
		if tp.jsonTableKey != "ingress_lossless_pool" {
			t.Errorf("jsonTableKey = %q, want ingress_lossless_pool", tp.jsonTableKey)
		}
		if !tp.isVirtualPath {
			t.Error("expected isVirtualPath=true")
		}
	})

	t.Run("Get_PoolNameKeyed", func(t *testing.T) {
		c.paths = []*gnmipb.Path{gnmiPath}
		values, err := c.Get(nil)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if len(values) != 1 {
			t.Fatalf("expected 1 value, got %d", len(values))
		}
		jv := values[0].GetVal().GetJsonIetfVal()
		var msi map[string]interface{}
		if err := json.Unmarshal(jv, &msi); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		pool, ok := msi["ingress_lossless_pool"].(map[string]interface{})
		if !ok {
			t.Fatalf("expected pool-name keyed output, got %v", msi)
		}
		if pool["SAI_BUFFER_POOL_STAT_WATERMARK_BYTES"] != "100" {
			t.Errorf("watermark = %v, want 100", pool["SAI_BUFFER_POOL_STAT_WATERMARK_BYTES"])
		}
	})

	t.Run("Get_SinglePool", func(t *testing.T) {
		singlePath := &gnmipb.Path{Elem: []*gnmipb.PathElem{
			{Name: "BUFFER_POOL_WATERMARKS"},
			{Name: "ingress_lossless_pool"},
		}}
		c.paths = []*gnmipb.Path{singlePath}
		values, err := c.Get(nil)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if len(values) != 1 {
			t.Fatalf("expected 1 value, got %d", len(values))
		}
		jv := values[0].GetVal().GetJsonIetfVal()
		var msi map[string]interface{}
		if err := json.Unmarshal(jv, &msi); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if _, ok := msi["ingress_lossless_pool"]; !ok {
			t.Fatalf("expected ingress_lossless_pool key, got %v", msi)
		}
	})
}

func setupMiniredisCountersDb(t *testing.T) (*miniredis.Miniredis, *redis.Client, func()) {
	t.Helper()
	mr := miniredis.RunT(t)
	ns := ""
	origTarget := Target2RedisDb
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr(), DB: 2})
	Target2RedisDb = map[string]map[string]*redis.Client{
		ns: {"COUNTERS_DB": rdb},
	}
	return mr, rdb, func() {
		Target2RedisDb = origTarget
	}
}

// publishKeyspaceEvent simulates a Redis keyspace notification. miniredis does
// not implement CONFIG SET notify-keyspace-events, so subscribe tests publish
// the __keyspace@<db>__ channel messages directly.
func publishKeyspaceEvent(t *testing.T, rdb *redis.Client, db int, key, payload string) {
	t.Helper()
	channel := fmt.Sprintf("__keyspace@%d__:%s", db, key)
	if err := rdb.Publish(context.Background(), channel, payload).Err(); err != nil {
		t.Fatalf("publish keyspace event on %q: %v", channel, err)
	}
}

func TestListBareTableKeys(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	mr.HSet("BUFFER_POOL_WATERMARKS:oid:0x1", "field", "v")
	mr.HSet("BUFFER_POOL_WATERMARKS", "NULL", "NULL")

	keys, err := listBareTableKeys(rdb, "BUFFER_POOL_WATERMARKS", ":")
	if err != nil {
		t.Fatalf("listBareTableKeys: %v", err)
	}
	sort.Strings(keys)
	want := []string{"BUFFER_POOL_WATERMARKS", "BUFFER_POOL_WATERMARKS:oid:0x1"}
	if !reflect.DeepEqual(keys, want) {
		t.Errorf("listBareTableKeys = %v, want %v", keys, want)
	}
}

func TestListBareTableKeysClosedClient(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	mr.Close()

	_, err := listBareTableKeys(rdb, "BUFFER_POOL_WATERMARKS", ":")
	if err == nil {
		t.Fatal("expected error from closed redis client")
	}
}

func TestTableData2MsiListBareTableKeysError(t *testing.T) {
	cleanup := setupTestTarget2RedisDb(t)
	defer cleanup()
	ns := ""

	patches := gomonkey.ApplyFunc(listBareTableKeys, func(_ *redis.Client, _, _ string) ([]string, error) {
		return nil, errors.New("mock listBareTableKeys error")
	})
	defer patches.Reset()

	tblPath := tablePath{
		dbNamespace: ns,
		dbName:      "COUNTERS_DB",
		tableName:   "BUFFER_POOL_WATERMARKS",
		delimitor:   ":",
	}
	msi := make(map[string]interface{})
	if err := TableData2Msi(&tblPath, false, nil, &msi); err == nil {
		t.Fatal("expected listBareTableKeys error")
	}
}

func TestTableData2MsiJsonFieldAndTableKey(t *testing.T) {
	cleanup := setupTestTarget2RedisDb(t)
	defer cleanup()
	ns := ""
	rclient := Target2RedisDb[ns]["COUNTERS_DB"]
	redisKey := "COUNTERS:oid:0x1000000000040"
	rclient.HSet(context.Background(), redisKey, "SAI_PORT_STAT_IF_IN_ERRORS", "42")
	defer rclient.Del(context.Background(), redisKey)

	tblPath := tablePath{
		dbNamespace:  ns,
		dbName:       "COUNTERS_DB",
		tableName:    "COUNTERS",
		tableKey:     "oid:0x1000000000040",
		delimitor:    ":",
		field:        "SAI_PORT_STAT_IF_IN_ERRORS",
		jsonField:    "SAI_PORT_STAT_IF_IN_ERRORS",
		jsonTableKey: "Ethernet70",
	}
	msi := make(map[string]interface{})
	if err := TableData2Msi(&tblPath, false, nil, &msi); err != nil {
		t.Fatalf("TableData2Msi: %v", err)
	}
	entry, ok := msi["Ethernet70"].(map[string]interface{})
	if !ok {
		t.Fatalf("expected jsonTableKey entry, got %v", msi)
	}
	if entry["SAI_PORT_STAT_IF_IN_ERRORS"] != "42" {
		t.Errorf("field value = %v, want 42", entry["SAI_PORT_STAT_IF_IN_ERRORS"])
	}
}

func TestTableData2MsiBareTablePath(t *testing.T) {
	cleanup := setupTestTarget2RedisDb(t)
	defer cleanup()
	ns := ""
	rclient := Target2RedisDb[ns]["COUNTERS_DB"]
	oid := "oid:0xbeef"
	rclient.HSet(context.Background(), "BUFFER_POOL_WATERMARKS:"+oid, "SAI_BUFFER_POOL_STAT_WATERMARK_BYTES", "100")
	defer rclient.Del(context.Background(), "BUFFER_POOL_WATERMARKS:"+oid)

	tblPath := tablePath{
		dbNamespace: ns,
		dbName:      "COUNTERS_DB",
		tableName:   "BUFFER_POOL_WATERMARKS",
		delimitor:   ":",
	}
	msi := make(map[string]interface{})
	if err := TableData2Msi(&tblPath, false, nil, &msi); err != nil {
		t.Fatalf("TableData2Msi: %v", err)
	}
	entry, ok := msi[oid].(map[string]interface{})
	if !ok {
		t.Fatalf("expected keyed entry %q in msi, got %v", oid, msi)
	}
	if entry["SAI_BUFFER_POOL_STAT_WATERMARK_BYTES"] != "100" {
		t.Errorf("watermark bytes = %v, want 100", entry["SAI_BUFFER_POOL_STAT_WATERMARK_BYTES"])
	}
}

func TestMixedDbClientTableData2MsiBareTablePath(t *testing.T) {
	mapkey := ":"
	cleanup := setupMixedDbRedis(t, mapkey)
	defer cleanup()
	ns := ""
	rclient := Target2RedisDb[ns]["COUNTERS_DB"]
	oid := "oid:0xabcd"
	rclient.HSet(context.Background(), "BUFFER_POOL_WATERMARKS:"+oid, "SAI_BUFFER_POOL_STAT_WATERMARK_BYTES", "200")
	defer rclient.Del(context.Background(), "BUFFER_POOL_WATERMARKS:"+oid)

	c := MixedDbClient{mapkey: mapkey, encoding: gnmipb.Encoding_JSON_IETF}
	tblPath := tablePath{
		dbNamespace: ns,
		dbName:      "COUNTERS_DB",
		tableName:   "BUFFER_POOL_WATERMARKS",
		delimitor:   ":",
	}
	msi := make(map[string]interface{})
	if err := c.tableData2Msi(&tblPath, false, nil, &msi); err != nil {
		t.Fatalf("tableData2Msi: %v", err)
	}
	entry, ok := msi[oid].(map[string]interface{})
	if !ok {
		t.Fatalf("expected keyed entry %q in msi, got %v", oid, msi)
	}
	if entry["SAI_BUFFER_POOL_STAT_WATERMARK_BYTES"] != "200" {
		t.Errorf("watermark bytes = %v, want 200", entry["SAI_BUFFER_POOL_STAT_WATERMARK_BYTES"])
	}
}

func TestMixedDbClientTableData2MsiListBareTableKeysError(t *testing.T) {
	mapkey := ":"
	cleanup := setupMixedDbRedis(t, mapkey)
	defer cleanup()
	ns := ""

	patches := gomonkey.ApplyFunc(listBareTableKeys, func(_ *redis.Client, _, _ string) ([]string, error) {
		return nil, errors.New("mock listBareTableKeys error")
	})
	defer patches.Reset()

	c := MixedDbClient{mapkey: mapkey, encoding: gnmipb.Encoding_JSON_IETF}
	tblPath := tablePath{
		dbNamespace: ns,
		dbName:      "COUNTERS_DB",
		tableName:   "BUFFER_POOL_WATERMARKS",
		delimitor:   ":",
	}
	msi := make(map[string]interface{})
	if err := c.tableData2Msi(&tblPath, false, nil, &msi); err == nil {
		t.Fatal("expected listBareTableKeys error")
	}
}

func TestMixedDbClientTableData2MsiJsonFieldAndTableKey(t *testing.T) {
	mapkey := ":"
	cleanup := setupMixedDbRedis(t, mapkey)
	defer cleanup()
	ns := ""
	rclient := Target2RedisDb[ns]["COUNTERS_DB"]
	redisKey := "COUNTERS:oid:0x1000000000050"
	rclient.HSet(context.Background(), redisKey, "SAI_PORT_STAT_IF_OUT_ERRORS", "99")
	defer rclient.Del(context.Background(), redisKey)

	c := MixedDbClient{mapkey: mapkey, encoding: gnmipb.Encoding_JSON_IETF}
	tblPath := tablePath{
		dbNamespace:  ns,
		dbName:       "COUNTERS_DB",
		tableName:    "COUNTERS",
		tableKey:     "oid:0x1000000000050",
		delimitor:    ":",
		field:        "SAI_PORT_STAT_IF_OUT_ERRORS",
		jsonField:    "SAI_PORT_STAT_IF_OUT_ERRORS",
		jsonTableKey: "Ethernet71",
	}
	msi := make(map[string]interface{})
	if err := c.tableData2Msi(&tblPath, false, nil, &msi); err != nil {
		t.Fatalf("tableData2Msi: %v", err)
	}
	entry, ok := msi["Ethernet71"].(map[string]interface{})
	if !ok {
		t.Fatalf("expected jsonTableKey entry, got %v", msi)
	}
	if entry["SAI_PORT_STAT_IF_OUT_ERRORS"] != "99" {
		t.Errorf("field value = %v, want 99", entry["SAI_PORT_STAT_IF_OUT_ERRORS"])
	}
}

func TestMixedDbClientTableData2MsiMalformedDbkey(t *testing.T) {
	mapkey := ":"
	cleanup := setupMixedDbRedis(t, mapkey)
	defer cleanup()
	ns := ""

	patches := gomonkey.ApplyFunc(listBareTableKeys, func(_ *redis.Client, _, _ string) ([]string, error) {
		return []string{"malformed-no-delimiter"}, nil
	})
	defer patches.Reset()

	c := MixedDbClient{mapkey: mapkey, encoding: gnmipb.Encoding_JSON_IETF}
	tblPath := tablePath{
		dbNamespace: ns,
		dbName:      "COUNTERS_DB",
		tableName:   "BUFFER_POOL_WATERMARKS",
		delimitor:   ":",
	}
	msi := make(map[string]interface{})
	rclient := Target2RedisDb[ns]["COUNTERS_DB"]
	rclient.HSet(context.Background(), "malformed-no-delimiter", "SAI_BUFFER_POOL_STAT_WATERMARK_BYTES", "1")
	defer rclient.Del(context.Background(), "malformed-no-delimiter")

	if err := c.tableData2Msi(&tblPath, false, nil, &msi); err == nil {
		t.Fatal("expected split error for malformed dbkey")
	}
}

func waitForPubsubSubscribe(t *testing.T, pubsub *redis.PubSub, pattern string) {
	t.Helper()
	msgi, err := pubsub.ReceiveTimeout(context.Background(), time.Second)
	if err != nil {
		t.Fatalf("psubscribe receive: %v", err)
	}
	subscr, ok := msgi.(*redis.Subscription)
	if !ok || subscr.Channel != pattern {
		t.Fatalf("unexpected psubscribe ack: %v", msgi)
	}
}

func runDbSingleTableKeySubscribeUpdate(t *testing.T, rsd redisSubData, mutate func(*redis.Client)) map[string]interface{} {
	t.Helper()
	updateCh := make(chan map[string]interface{}, 1)
	c := &DbClient{channel: make(chan struct{})}
	go dbSingleTableKeySubscribe(c, rsd, updateCh)
	time.Sleep(50 * time.Millisecond)
	mutate(Target2RedisDb[rsd.tblPath.dbNamespace][rsd.tblPath.dbName])
	select {
	case msi := <-updateCh:
		close(c.channel)
		return msi
	case <-time.After(3 * time.Second):
		close(c.channel)
		t.Fatal("timed out waiting for keyspace update")
		return nil
	}
}

func TestDbSingleTableKeySubscribeBareTableDelimSkipped(t *testing.T) {
	_, rdb, restore := setupMiniredisCountersDb(t)
	defer restore()

	tblPath := tablePath{
		dbName:    "COUNTERS_DB",
		tableName: "BUFFER_POOL_WATERMARKS",
		delimitor: ":",
	}
	pattern := "__keyspace@2__:BUFFER_POOL_WATERMARKS*"
	prefixLen := len("__keyspace@2__:BUFFER_POOL_WATERMARKS")
	pubsub := rdb.PSubscribe(context.Background(), pattern)
	defer pubsub.Close()
	waitForPubsubSubscribe(t, pubsub, pattern)

	rsd := redisSubData{
		tblPath:      tblPath,
		pubsub:       pubsub,
		prefixLen:    prefixLen,
		delimSkipped: true,
	}
	oid := "oid:0x100"
	redisKey := "BUFFER_POOL_WATERMARKS:" + oid
	msi := runDbSingleTableKeySubscribeUpdate(t, rsd, func(rdb *redis.Client) {
		rdb.HSet(context.Background(), redisKey, "SAI_BUFFER_POOL_STAT_WATERMARK_BYTES", "123")
		publishKeyspaceEvent(t, rdb, 2, redisKey, "hset")
	})
	if _, ok := msi[oid]; !ok {
		t.Fatalf("expected update keyed by %q, got %v", oid, msi)
	}
}

func TestDbSingleTableKeySubscribeBareTableDel(t *testing.T) {
	_, rdb, restore := setupMiniredisCountersDb(t)
	defer restore()

	tblPath := tablePath{
		dbName:    "COUNTERS_DB",
		tableName: "BUFFER_POOL_WATERMARKS",
		delimitor: ":",
	}
	pattern := "__keyspace@2__:BUFFER_POOL_WATERMARKS*"
	prefixLen := len("__keyspace@2__:BUFFER_POOL_WATERMARKS")
	pubsub := rdb.PSubscribe(context.Background(), pattern)
	defer pubsub.Close()
	waitForPubsubSubscribe(t, pubsub, pattern)

	updateCh := make(chan map[string]interface{}, 1)
	c := &DbClient{channel: make(chan struct{})}
	rsd := redisSubData{
		tblPath:      tblPath,
		pubsub:       pubsub,
		prefixLen:    prefixLen,
		delimSkipped: true,
	}
	go dbSingleTableKeySubscribe(c, rsd, updateCh)
	time.Sleep(50 * time.Millisecond)

	oid := "oid:0x101"
	redisKey := "BUFFER_POOL_WATERMARKS:" + oid
	rdb.HSet(context.Background(), redisKey, "SAI_BUFFER_POOL_STAT_WATERMARK_BYTES", "1")
	publishKeyspaceEvent(t, rdb, 2, redisKey, "del")
	select {
	case msi := <-updateCh:
		if _, ok := msi[oid]; !ok {
			t.Fatalf("expected delete update keyed by %q, got %v", oid, msi)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for bare-table delete update")
	}
	close(c.channel)
}

func TestDbSingleTableKeySubscribePortPhyAttrKeepsDelimiter(t *testing.T) {
	_, rdb, restore := setupMiniredisCountersDb(t)
	defer restore()

	tblPath := tablePath{
		dbName:    "COUNTERS_DB",
		tableName: "PORT_PHY_ATTR",
		delimitor: ":",
	}
	pattern := "__keyspace@2__:PORT_PHY_ATTR:*"
	prefixLen := len("__keyspace@2__:PORT_PHY_ATTR:")
	pubsub := rdb.PSubscribe(context.Background(), pattern)
	defer pubsub.Close()
	waitForPubsubSubscribe(t, pubsub, pattern)

	rsd := redisSubData{
		tblPath:      tblPath,
		pubsub:       pubsub,
		prefixLen:    prefixLen,
		delimSkipped: false,
	}
	port := "Ethernet68"
	redisKey := "PORT_PHY_ATTR:" + port
	msi := runDbSingleTableKeySubscribeUpdate(t, rsd, func(rdb *redis.Client) {
		rdb.HSet(context.Background(), redisKey, "phy_rx_signal_detect", "1")
		publishKeyspaceEvent(t, rdb, 2, redisKey, "hset")
	})
	if _, ok := msi[port]; !ok {
		t.Fatalf("expected update keyed by %q, got %v", port, msi)
	}
}

func TestMixedDbSingleTableKeySubscribeBareTableDelimSkipped(t *testing.T) {
	_, rdb, restore := setupMiniredisCountersDb(t)
	defer restore()
	mapkey := ":"
	origRedisDbMap := RedisDbMap
	RedisDbMap = map[string]*redis.Client{mapkey + ":COUNTERS_DB": rdb}
	defer func() { RedisDbMap = origRedisDbMap }()

	tblPath := tablePath{
		dbName:    "COUNTERS_DB",
		tableName: "BUFFER_POOL_WATERMARKS",
		delimitor: ":",
	}
	pattern := "__keyspace@2__:BUFFER_POOL_WATERMARKS*"
	prefixLen := len("__keyspace@2__:BUFFER_POOL_WATERMARKS")
	pubsub := rdb.PSubscribe(context.Background(), pattern)
	defer pubsub.Close()
	waitForPubsubSubscribe(t, pubsub, pattern)

	updateCh := make(chan map[string]interface{}, 1)
	c := &MixedDbClient{mapkey: mapkey, channel: make(chan struct{})}
	rsd := redisSubData{
		tblPath:      tblPath,
		pubsub:       pubsub,
		prefixLen:    prefixLen,
		delimSkipped: true,
	}
	go c.dbSingleTableKeySubscribe(rsd, updateCh)
	time.Sleep(50 * time.Millisecond)

	oid := "oid:0x200"
	redisKey := "BUFFER_POOL_WATERMARKS:" + oid
	rdb.HSet(context.Background(), redisKey, "SAI_BUFFER_POOL_STAT_WATERMARK_BYTES", "456")
	publishKeyspaceEvent(t, rdb, 2, redisKey, "hset")
	select {
	case msi := <-updateCh:
		if _, ok := msi[oid]; !ok {
			t.Fatalf("expected update keyed by %q, got %v", oid, msi)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for mixed-db keyspace update")
	}
	close(c.channel)
}

func TestMixedDbSingleTableKeySubscribeBareTableDel(t *testing.T) {
	_, rdb, restore := setupMiniredisCountersDb(t)
	defer restore()
	mapkey := ":"
	origRedisDbMap := RedisDbMap
	RedisDbMap = map[string]*redis.Client{mapkey + ":COUNTERS_DB": rdb}
	defer func() { RedisDbMap = origRedisDbMap }()

	tblPath := tablePath{
		dbName:    "COUNTERS_DB",
		tableName: "BUFFER_POOL_WATERMARKS",
		delimitor: ":",
	}
	pattern := "__keyspace@2__:BUFFER_POOL_WATERMARKS*"
	prefixLen := len("__keyspace@2__:BUFFER_POOL_WATERMARKS")
	pubsub := rdb.PSubscribe(context.Background(), pattern)
	defer pubsub.Close()
	waitForPubsubSubscribe(t, pubsub, pattern)

	updateCh := make(chan map[string]interface{}, 1)
	c := &MixedDbClient{mapkey: mapkey, channel: make(chan struct{})}
	rsd := redisSubData{
		tblPath:      tblPath,
		pubsub:       pubsub,
		prefixLen:    prefixLen,
		delimSkipped: true,
	}
	go c.dbSingleTableKeySubscribe(rsd, updateCh)
	time.Sleep(50 * time.Millisecond)

	oid := "oid:0x201"
	redisKey := "BUFFER_POOL_WATERMARKS:" + oid
	rdb.HSet(context.Background(), redisKey, "SAI_BUFFER_POOL_STAT_WATERMARK_BYTES", "1")
	publishKeyspaceEvent(t, rdb, 2, redisKey, "del")
	select {
	case msi := <-updateCh:
		if _, ok := msi[oid]; !ok {
			t.Fatalf("expected delete update keyed by %q, got %v", oid, msi)
		}
		if msi["delete"] != "null_value" {
			t.Errorf("expected delete marker, got %v", msi["delete"])
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for mixed-db bare-table delete update")
	}
	close(c.channel)
}

// TestMakeJSONRedisSkipsNull verifies that makeJSON_redis strips the SONiC
// "NULL"/"NULL" placeholder field that Redis hashes carry when they would
// otherwise be empty.
func TestMakeJSONRedisSkipsNull(t *testing.T) {
	key := "PortChannel1|Ethernet4"
	op := "ADD"

	tests := []struct {
		name string
		key  *string
		op   *string
		mfv  map[string]string
		want map[string]interface{}
	}{
		{
			name: "key and op nil, only NULL field",
			key:  nil,
			op:   nil,
			mfv:  map[string]string{"NULL": "NULL"},
			want: map[string]interface{}{},
		},
		{
			name: "key and op nil, NULL mixed with real field",
			key:  nil,
			op:   nil,
			mfv:  map[string]string{"NULL": "NULL", "admin_status": "up"},
			want: map[string]interface{}{"admin_status": "up"},
		},
		{
			name: "key set, only NULL field",
			key:  &key,
			op:   nil,
			mfv:  map[string]string{"NULL": "NULL"},
			want: map[string]interface{}{key: map[string]interface{}{}},
		},
		{
			name: "key and op set, NULL mixed with real field",
			key:  &key,
			op:   &op,
			mfv:  map[string]string{"NULL": "NULL", "admin_status": "up"},
			want: map[string]interface{}{
				key: map[string]interface{}{
					op: map[string]interface{}{"admin_status": "up"},
				},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := map[string]interface{}{}
			if err := makeJSON_redis(&got, tc.key, tc.op, tc.mfv); err != nil {
				t.Fatalf("makeJSON_redis returned error: %v", err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("makeJSON_redis = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestMain(m *testing.M) {
	defer test_utils.MemLeakCheck()
	m.Run()
}

func TestNewMixedDbClientApplDB(t *testing.T) {
	path := &gnmipb.Path{Elem: []*gnmipb.PathElem{{Name: APPL_DB_NAME}, {Name: HOSTNAME}}}
	target := ""
	client, err := NewMixedDbClient([]*gnmipb.Path{path}, nil, "", gnmipb.Encoding_JSON_IETF, "", "", &target)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if client.(*MixedDbClient).applDB == nil || target != APPL_DB_NAME {
		t.Fatal("APPL_DB client did not initialize its native connector")
	}
}

// TestGetTableDashHA verifies that DASH_HA_ tables use Table (not ProducerStateTable
// or ZmqProducerStateTable), even when ZMQ client is available.
// This is required because sonic-dash-ha subscribes to DASH_HA_ tables
// using SubscriberStateTable.
func TestGetTableDashHA(t *testing.T) {
	if !swsscommon.SonicDBConfigIsInit() {
		swsscommon.SonicDBConfigInitialize()
	}

	// Create ZMQ server and client
	zmqServer := swsscommon.NewZmqServer("tcp://*:3234")
	zmqAddress := "tcp://127.0.0.1:3234"
	zmqClient := swsscommon.NewZmqClient(zmqAddress)
	applDB := swsscommon.NewDBConnector(APPL_DB_NAME, SWSS_TIMEOUT, false)

	client := MixedDbClient{
		applDB:        applDB,
		tableMap:      map[string]swsscommon.ProducerStateTable{},
		zmqTableMap:   map[string]swsscommon.ZmqProducerStateTable{},
		plainTableMap: map[string]swsscommon.Table{},
		zmqClient:     zmqClient,
	}

	// Test DASH_ROUTE table - should use ZmqProducerStateTable
	_ = client.GetTable("DASH_ROUTE")
	if _, ok := client.zmqTableMap["DASH_ROUTE"]; !ok {
		t.Errorf("DASH_ROUTE should use ZmqProducerStateTable")
	}
	if _, ok := client.tableMap["DASH_ROUTE"]; ok {
		t.Errorf("DASH_ROUTE should not use ProducerStateTable")
	}

	// Test DASH_HA_SET_CONFIG_TABLE table - should use Table (plainTableMap), not ProducerStateTable or ZMQ
	pt := client.GetTable("DASH_HA_SET_CONFIG_TABLE")
	if pt != nil {
		t.Errorf("DASH_HA_SET_CONFIG_TABLE GetTable should return nil")
	}
	if _, ok := client.plainTableMap["DASH_HA_SET_CONFIG_TABLE"]; !ok {
		t.Errorf("DASH_HA_SET_CONFIG_TABLE should use Table (plainTableMap)")
	}
	if _, ok := client.tableMap["DASH_HA_SET_CONFIG_TABLE"]; ok {
		t.Errorf("DASH_HA_SET_CONFIG_TABLE should not use ProducerStateTable")
	}
	if _, ok := client.zmqTableMap["DASH_HA_SET_CONFIG_TABLE"]; ok {
		t.Errorf("DASH_HA_SET_CONFIG_TABLE should not use ZmqProducerStateTable")
	}

	// Test DASH_HA_SCOPE_CONFIG_TABLE table - should use Table (plainTableMap), not ProducerStateTable or ZMQ
	pt = client.GetTable("DASH_HA_SCOPE_CONFIG_TABLE")
	if pt != nil {
		t.Errorf("DASH_HA_SCOPE_CONFIG_TABLE GetTable should return nil")
	}
	if _, ok := client.plainTableMap["DASH_HA_SCOPE_CONFIG_TABLE"]; !ok {
		t.Errorf("DASH_HA_SCOPE_CONFIG_TABLE should use Table (plainTableMap)")
	}
	if _, ok := client.tableMap["DASH_HA_SCOPE_CONFIG_TABLE"]; ok {
		t.Errorf("DASH_HA_SCOPE_CONFIG_TABLE should not use ProducerStateTable")
	}
	if _, ok := client.zmqTableMap["DASH_HA_SCOPE_CONFIG_TABLE"]; ok {
		t.Errorf("DASH_HA_SCOPE_CONFIG_TABLE should not use ZmqProducerStateTable")
	}

	// Test DbSetTable for DASH_HA_ table - should use Table.Set
	testData := map[string]string{"field1": "value1", "field2": "value2"}
	err := client.DbSetTable("DASH_HA_SET_CONFIG_TABLE", "test_key", testData)
	if err != nil {
		t.Errorf("DbSetTable for DASH_HA_SET_CONFIG_TABLE failed: %v", err)
	}

	// Test DbDelTable for DASH_HA_ table - should use Table.Delete
	err = client.DbDelTable("DASH_HA_SET_CONFIG_TABLE", "test_key")
	if err != nil {
		t.Errorf("DbDelTable for DASH_HA_SET_CONFIG_TABLE failed: %v", err)
	}

	// Cleanup in reverse order of dependencies:
	// 1. Delete ZmqProducerStateTable entries (they reference both applDB and zmqClient)
	for _, zmqTable := range client.zmqTableMap {
		swsscommon.DeleteZmqProducerStateTable(zmqTable)
	}
	client.zmqTableMap = map[string]swsscommon.ZmqProducerStateTable{}

	// 2. Delete Table entries (they reference applDB)
	for _, plainTable := range client.plainTableMap {
		plainTable.Flush()
		swsscommon.DeleteTable(plainTable)
	}
	client.plainTableMap = map[string]swsscommon.Table{}

	// 3. Delete applDB
	swsscommon.DeleteDBConnector(applDB)
	client.applDB = nil

	// 4. Delete ZMQ client and server
	swsscommon.DeleteZmqClient(zmqClient)
	swsscommon.DeleteZmqServer(zmqServer)
}

// drainAllFromZmq pops entries from the consumer until the deadline expires
// or `expected` entries have been seen. It returns the total drained.
func drainAllFromZmq(consumer swsscommon.ZmqConsumerStateTable, expected int) int {
	deadline := time.Now().Add(5 * time.Second)
	total := 0
	for time.Now().Before(deadline) && total < expected {
		q := swsscommon.NewKeyOpFieldsValuesQueue()
		consumer.Pops(q)
		total += int(q.Size())
		swsscommon.DeleteKeyOpFieldsValuesQueue(q)
		if total < expected {
			time.Sleep(50 * time.Millisecond)
		}
	}
	return total
}

func TestZmqBatchedSetEndToEnd(t *testing.T) {
	if !swsscommon.SonicDBConfigIsInit() {
		swsscommon.SonicDBConfigInitialize()
	}

	const zmqAddr = "tcp://127.0.0.1:4234"
	zmqServer := swsscommon.NewZmqServer("tcp://*:4234")
	defer swsscommon.DeleteZmqServer(zmqServer)
	const tableName = "DASH_ROUTE_TABLE"
	db := swsscommon.NewDBConnector(APPL_DB_NAME, SWSS_TIMEOUT, false)
	defer swsscommon.DeleteDBConnector(db)
	consumer := swsscommon.NewZmqConsumerStateTable(db, tableName, zmqServer)
	defer swsscommon.DeleteZmqConsumerStateTable(consumer)

	zmqClient := swsscommon.NewZmqClient(zmqAddr)
	client := MixedDbClient{
		applDB:        swsscommon.NewDBConnector(APPL_DB_NAME, SWSS_TIMEOUT, false),
		tableMap:      map[string]swsscommon.ProducerStateTable{},
		zmqTableMap:   map[string]swsscommon.ZmqProducerStateTable{},
		plainTableMap: map[string]swsscommon.Table{},
		zmqClient:     zmqClient,
	}
	defer client.Close()

	const N = 5
	entries := make([]tableBatchEntry, 0, N)
	for i := 0; i < N; i++ {
		entries = append(entries, tableBatchEntry{
			key:    fmt.Sprintf("k%d", i),
			values: map[string]string{"f": fmt.Sprintf("v%d", i)},
		})
	}

	if err := client.DbBatchSetTable(tableName, entries); err != nil {
		t.Fatalf("DbBatchSetTable returned error: %v", err)
	}

	if total := drainAllFromZmq(consumer, N); total != N {
		t.Errorf("Consumer drained %d entries, want %d", total, N)
	}

	swsscommon.DeleteZmqClient(zmqClient)
}

func TestZmqBatchedDelEndToEnd(t *testing.T) {
	if !swsscommon.SonicDBConfigIsInit() {
		swsscommon.SonicDBConfigInitialize()
	}

	const zmqAddr = "tcp://127.0.0.1:4235"
	zmqServer := swsscommon.NewZmqServer("tcp://*:4235")
	defer swsscommon.DeleteZmqServer(zmqServer)
	const tableName = "DASH_ROUTE_TABLE"
	db := swsscommon.NewDBConnector(APPL_DB_NAME, SWSS_TIMEOUT, false)
	defer swsscommon.DeleteDBConnector(db)
	consumer := swsscommon.NewZmqConsumerStateTable(db, tableName, zmqServer)
	defer swsscommon.DeleteZmqConsumerStateTable(consumer)

	zmqClient := swsscommon.NewZmqClient(zmqAddr)
	client := MixedDbClient{
		applDB:        swsscommon.NewDBConnector(APPL_DB_NAME, SWSS_TIMEOUT, false),
		tableMap:      map[string]swsscommon.ProducerStateTable{},
		zmqTableMap:   map[string]swsscommon.ZmqProducerStateTable{},
		plainTableMap: map[string]swsscommon.Table{},
		zmqClient:     zmqClient,
	}
	defer client.Close()

	keys := []string{"k0", "k1", "k2", "k3"}
	if err := client.DbBatchDelTable(tableName, keys); err != nil {
		t.Fatalf("DbBatchDelTable returned error: %v", err)
	}

	if total := drainAllFromZmq(consumer, len(keys)); total != len(keys) {
		t.Errorf("Consumer drained %d entries, want %d", total, len(keys))
	}

	swsscommon.DeleteZmqClient(zmqClient)
}

func TestDbBatchSetTableFallsBackForPlainTable(t *testing.T) {
	if !swsscommon.SonicDBConfigIsInit() {
		swsscommon.SonicDBConfigInitialize()
	}

	applDB := swsscommon.NewDBConnector(APPL_DB_NAME, SWSS_TIMEOUT, false)
	client := MixedDbClient{
		applDB:        applDB,
		tableMap:      map[string]swsscommon.ProducerStateTable{},
		zmqTableMap:   map[string]swsscommon.ZmqProducerStateTable{},
		plainTableMap: map[string]swsscommon.Table{},
		zmqClient:     nil,
	}

	const tableName = "DASH_HA_SET_CONFIG_TABLE"
	entries := []tableBatchEntry{
		{key: "k0", values: map[string]string{"f": "v0"}},
		{key: "k1", values: map[string]string{"f": "v1"}},
		{key: "k2", values: map[string]string{"f": "v2"}},
	}

	if err := client.DbBatchSetTable(tableName, entries); err != nil {
		t.Fatalf("DbBatchSetTable on plain table failed: %v", err)
	}
	if _, ok := client.zmqTableMap[tableName]; ok {
		t.Errorf("plain table %s should not appear in zmqTableMap", tableName)
	}
	if _, ok := client.plainTableMap[tableName]; !ok {
		t.Errorf("plain table %s should appear in plainTableMap", tableName)
	}

	for _, e := range entries {
		_ = client.DbDelTable(tableName, e.key)
	}
	for _, plainTable := range client.plainTableMap {
		plainTable.Flush()
		swsscommon.DeleteTable(plainTable)
	}
	swsscommon.DeleteDBConnector(applDB)
}

func TestDbBatchSetTableEmptyAndSingle(t *testing.T) {
	if !swsscommon.SonicDBConfigIsInit() {
		swsscommon.SonicDBConfigInitialize()
	}

	applDB := swsscommon.NewDBConnector(APPL_DB_NAME, SWSS_TIMEOUT, false)
	defer swsscommon.DeleteDBConnector(applDB)
	client := MixedDbClient{
		applDB:        applDB,
		tableMap:      map[string]swsscommon.ProducerStateTable{},
		zmqTableMap:   map[string]swsscommon.ZmqProducerStateTable{},
		plainTableMap: map[string]swsscommon.Table{},
		zmqClient:     nil,
	}

	if err := client.DbBatchSetTable("DASH_HA_SET_CONFIG_TABLE", nil); err != nil {
		t.Errorf("DbBatchSetTable with nil entries should be a no-op: %v", err)
	}
	if err := client.DbBatchDelTable("DASH_HA_SET_CONFIG_TABLE", nil); err != nil {
		t.Errorf("DbBatchDelTable with nil keys should be a no-op: %v", err)
	}

	if err := client.DbBatchSetTable("DASH_HA_SET_CONFIG_TABLE", []tableBatchEntry{
		{key: "k0", values: map[string]string{"f": "v0"}},
	}); err != nil {
		t.Errorf("DbBatchSetTable single-entry failed: %v", err)
	}
	if err := client.DbBatchDelTable("DASH_HA_SET_CONFIG_TABLE", []string{"k0"}); err != nil {
		t.Errorf("DbBatchDelTable single-key failed: %v", err)
	}

	for _, plainTable := range client.plainTableMap {
		plainTable.Flush()
		swsscommon.DeleteTable(plainTable)
	}
}

// TestHandleTableDataBatchesMultiKeyJSON proves that the multi-key JSON
// opAdd path in handleTableData routes through DbBatchSetTable (one call)
// instead of DbSetTable (N calls). This is the optimization that the issue
// asks for: a single gNMI Set of N keys becomes one ZMQ round-trip.
func TestHandleTableDataBatchesMultiKeyJSON(t *testing.T) {
	if !swsscommon.SonicDBConfigIsInit() {
		swsscommon.SonicDBConfigInitialize()
	}

	applDB := swsscommon.NewDBConnector(APPL_DB_NAME, SWSS_TIMEOUT, false)
	defer swsscommon.DeleteDBConnector(applDB)

	client := &MixedDbClient{
		applDB:        applDB,
		mapkey:        "test",
		tableMap:      map[string]swsscommon.ProducerStateTable{},
		zmqTableMap:   map[string]swsscommon.ZmqProducerStateTable{},
		plainTableMap: map[string]swsscommon.Table{},
	}

	var batchSetCalls, setCalls int
	var batchSetEntries int
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyMethod(client, "DbBatchSetTable", func(_ *MixedDbClient, _ string, entries []tableBatchEntry) error {
		batchSetCalls++
		batchSetEntries += len(entries)
		return nil
	})
	patches.ApplyMethod(client, "DbSetTable", func(_ *MixedDbClient, _ string, _ string, _ map[string]string) error {
		setCalls++
		return nil
	})

	// Multi-key JSON payload — three keys under one table.
	jsonValue := `{"k0":{"f":"v0"},"k1":{"f":"v1"},"k2":{"f":"v2"}}`
	tblPaths := []tablePath{{
		dbName:    APPL_DB_NAME,
		tableName: "DASH_ROUTE_TABLE",
		delimitor: ":",
		operation: opAdd,
		jsonValue: jsonValue,
	}}

	// handleTableData looks up RedisDbMap[<mapkey>:<dbName>]; use the
	// shared helper so RedisDbMap is initialized/restored deterministically
	// across test ordering (other tests set RedisDbMap = nil).
	redisCleanup := setupMixedDbRedis(t, "test")
	defer redisCleanup()

	if err := client.handleTableData(tblPaths); err != nil {
		t.Fatalf("handleTableData returned error: %v", err)
	}
	if batchSetCalls != 1 {
		t.Errorf("DbBatchSetTable called %d times, want 1", batchSetCalls)
	}
	if batchSetEntries != 3 {
		t.Errorf("DbBatchSetTable received %d entries total, want 3", batchSetEntries)
	}
	if setCalls != 0 {
		t.Errorf("DbSetTable called %d times, want 0 (multi-key JSON must batch)", setCalls)
	}
}

// TestHandleTableDataBatchesOpRemove proves the opRemove path in
// handleTableData routes through DbBatchDelTable when there are multiple
// keys to delete.
func TestHandleTableDataBatchesOpRemove(t *testing.T) {
	if !swsscommon.SonicDBConfigIsInit() {
		swsscommon.SonicDBConfigInitialize()
	}

	applDB := swsscommon.NewDBConnector(APPL_DB_NAME, SWSS_TIMEOUT, false)
	defer swsscommon.DeleteDBConnector(applDB)

	client := &MixedDbClient{
		applDB:        applDB,
		mapkey:        "test",
		tableMap:      map[string]swsscommon.ProducerStateTable{},
		zmqTableMap:   map[string]swsscommon.ZmqProducerStateTable{},
		plainTableMap: map[string]swsscommon.Table{},
	}

	var batchDelCalls, delCalls int
	var batchDelKeys int
	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyMethod(client, "DbBatchDelTable", func(_ *MixedDbClient, _ string, keys []string) error {
		batchDelCalls++
		batchDelKeys += len(keys)
		return nil
	})
	patches.ApplyMethod(client, "DbDelTable", func(_ *MixedDbClient, _ string, _ string) error {
		delCalls++
		return nil
	})

	// Use the shared helper so RedisDbMap is initialized/restored
	// deterministically across test ordering (other tests set
	// RedisDbMap = nil).
	redisCleanup := setupMixedDbRedis(t, "test")
	defer redisCleanup()

	// Seed three keys in Redis so the wildcard Keys() lookup returns
	// multiple dbkeys.
	const tableName = "DASH_BATCH_REMOVE_TABLE"
	const delim = ":"
	rdb := RedisDbMap["test:"+APPL_DB_NAME]
	for _, k := range []string{"k0", "k1", "k2"} {
		rdb.HSet(context.Background(), tableName+delim+k, "f", "v")
	}
	defer func() {
		for _, k := range []string{"k0", "k1", "k2"} {
			rdb.Del(context.Background(), tableName+delim+k)
		}
	}()

	tblPaths := []tablePath{{
		dbName:    APPL_DB_NAME,
		tableName: tableName,
		delimitor: delim,
		operation: opRemove,
	}}

	if err := client.handleTableData(tblPaths); err != nil {
		t.Fatalf("handleTableData returned error: %v", err)
	}
	if batchDelCalls != 1 {
		t.Errorf("DbBatchDelTable called %d times, want 1", batchDelCalls)
	}
	if batchDelKeys != 3 {
		t.Errorf("DbBatchDelTable received %d keys, want 3", batchDelKeys)
	}
	if delCalls != 0 {
		t.Errorf("DbDelTable called %d times, want 0 (multi-key remove must batch)", delCalls)
	}
}
func TestDbClientOnceRun(t *testing.T) {
	cleanup := setupTestTarget2RedisDb(t)
	defer cleanup()
	ns := ""
	rclient := Target2RedisDb[ns]["STATE_DB"]
	rclient.HSet(context.Background(), "NEIGH_STATE_TABLE|10.0.0.57", "peerType", "e-BGP")

	t.Run("Success_ReturnsUpdateAndSync", func(t *testing.T) {
		gnmiPath := &gnmipb.Path{Elem: []*gnmipb.PathElem{{Name: "NEIGH_STATE_TABLE"}, {Name: "10.0.0.57"}}}
		c := DbClient{
			pathG2S: map[*gnmipb.Path][]tablePath{
				gnmiPath: {{dbNamespace: ns, dbName: "STATE_DB", tableName: "NEIGH_STATE_TABLE", tableKey: "10.0.0.57", delimitor: "|"}},
			},
		}

		q := queue.NewPriorityQueue(1, false)
		once := make(chan struct{}, 1)
		var wg sync.WaitGroup
		wg.Add(1)

		go c.OnceRun(q, once, &wg, nil)

		once <- struct{}{}
		wg.Wait()

		var gotUpdate, gotSync bool
		for !q.Empty() {
			items, _ := q.Get(1)
			val := items[0].(Value)
			if val.GetSyncResponse() {
				gotSync = true
			} else if val.GetVal() != nil {
				gotUpdate = true
			}
		}
		if !gotUpdate {
			t.Errorf("expected update notification")
		}
		if !gotSync {
			t.Errorf("expected sync response")
		}
	})

	t.Run("ChannelClosed_ExitsEarly", func(t *testing.T) {
		gnmiPath := &gnmipb.Path{Elem: []*gnmipb.PathElem{{Name: "NEIGH_STATE_TABLE"}, {Name: "10.0.0.57"}}}
		c := DbClient{
			pathG2S: map[*gnmipb.Path][]tablePath{
				gnmiPath: {{dbNamespace: ns, dbName: "STATE_DB", tableName: "NEIGH_STATE_TABLE", tableKey: "10.0.0.57", delimitor: "|"}},
			},
		}

		q := queue.NewPriorityQueue(1, false)
		once := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(1)

		close(once)
		go c.OnceRun(q, once, &wg, nil)
		wg.Wait()

		if !q.Empty() {
			t.Errorf("expected no items in queue when channel is closed")
		}
	})

	t.Run("NoData_ReturnsSyncOnly", func(t *testing.T) {
		gnmiPath := &gnmipb.Path{Elem: []*gnmipb.PathElem{{Name: "NEIGH_STATE_TABLE"}, {Name: "10.0.0.99"}}}
		c := DbClient{
			pathG2S: map[*gnmipb.Path][]tablePath{
				gnmiPath: {{dbNamespace: ns, dbName: "STATE_DB", tableName: "NEIGH_STATE_TABLE", tableKey: "10.0.0.99", delimitor: "|"}},
			},
		}

		q := queue.NewPriorityQueue(1, false)
		once := make(chan struct{}, 1)
		var wg sync.WaitGroup
		wg.Add(1)

		go c.OnceRun(q, once, &wg, nil)

		once <- struct{}{}
		wg.Wait()

		var gotSync bool
		var gotUpdate bool
		for !q.Empty() {
			items, _ := q.Get(1)
			val := items[0].(Value)
			if val.GetSyncResponse() {
				gotSync = true
			} else if val.GetVal() != nil {
				gotUpdate = true
			}
		}
		if gotUpdate {
			t.Errorf("did not expect update for non-existent key")
		}
		if !gotSync {
			t.Errorf("expected sync response even with no data")
		}
	})
}

func TestMixedDbClientOnceRun(t *testing.T) {
	mapkey := ":"
	cleanup := setupMixedDbRedis(t, mapkey)
	defer cleanup()

	ns := ""
	rclient := Target2RedisDb[ns]["STATE_DB"]
	rclient.HSet(context.Background(), "NEIGH_STATE_TABLE|10.0.0.57", "peerType", "e-BGP")

	t.Run("Success_ReturnsUpdateAndSync", func(t *testing.T) {
		gnmiPath := &gnmipb.Path{Elem: []*gnmipb.PathElem{{Name: "NEIGH_STATE_TABLE"}, {Name: "10.0.0.57"}}}
		tblPaths := []tablePath{{dbNamespace: ns, dbName: "STATE_DB", tableName: "NEIGH_STATE_TABLE", tableKey: "10.0.0.57", delimitor: "|"}}

		c := MixedDbClient{
			mapkey:   mapkey,
			encoding: gnmipb.Encoding_JSON_IETF,
			paths:    []*gnmipb.Path{gnmiPath},
		}

		patches := gomonkey.ApplyPrivateMethod(&c, "getDbtablePath", func(_ *MixedDbClient, _ *gnmipb.Path, _ *gnmipb.Path) ([]tablePath, error) {
			return tblPaths, nil
		})
		defer patches.Reset()

		q := queue.NewPriorityQueue(1, false)
		once := make(chan struct{}, 1)
		var wg sync.WaitGroup
		wg.Add(1)

		go c.OnceRun(q, once, &wg, nil)

		once <- struct{}{}
		wg.Wait()

		var gotUpdate, gotSync bool
		for !q.Empty() {
			items, _ := q.Get(1)
			val := items[0].(Value)
			if val.GetSyncResponse() {
				gotSync = true
			} else if val.GetVal() != nil {
				gotUpdate = true
			}
		}
		if !gotUpdate {
			t.Errorf("expected update notification")
		}
		if !gotSync {
			t.Errorf("expected sync response")
		}
	})

	t.Run("ChannelClosed_ExitsEarly", func(t *testing.T) {
		gnmiPath := &gnmipb.Path{Elem: []*gnmipb.PathElem{{Name: "NEIGH_STATE_TABLE"}, {Name: "10.0.0.57"}}}

		c := MixedDbClient{
			mapkey:   mapkey,
			encoding: gnmipb.Encoding_JSON_IETF,
			paths:    []*gnmipb.Path{gnmiPath},
		}

		q := queue.NewPriorityQueue(1, false)
		once := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(1)

		close(once)
		go c.OnceRun(q, once, &wg, nil)
		wg.Wait()

		if !q.Empty() {
			t.Errorf("expected no items in queue when channel is closed")
		}
	})

	t.Run("GetDbtablePath_Error", func(t *testing.T) {
		gnmiPath := &gnmipb.Path{Elem: []*gnmipb.PathElem{{Name: "BAD_TABLE"}}}

		c := MixedDbClient{
			mapkey:   mapkey,
			encoding: gnmipb.Encoding_JSON_IETF,
			paths:    []*gnmipb.Path{gnmiPath},
		}

		patches := gomonkey.ApplyPrivateMethod(&c, "getDbtablePath", func(_ *MixedDbClient, _ *gnmipb.Path, _ *gnmipb.Path) ([]tablePath, error) {
			return nil, fmt.Errorf("simulated getDbtablePath error")
		})
		defer patches.Reset()

		q := queue.NewPriorityQueue(1, false)
		once := make(chan struct{}, 1)
		var wg sync.WaitGroup
		wg.Add(1)

		go c.OnceRun(q, once, &wg, nil)

		once <- struct{}{}
		wg.Wait()

		// Should have a fatal message in the queue
		if q.Empty() {
			t.Fatalf("expected fatal message in queue")
		}
		items, _ := q.Get(1)
		val := items[0].(Value)
		if val.GetSyncResponse() {
			t.Errorf("expected fatal error, not sync response")
		}
	})

	t.Run("TableData2TypedValue_Error", func(t *testing.T) {
		gnmiPath := &gnmipb.Path{Elem: []*gnmipb.PathElem{{Name: "NEIGH_STATE_TABLE"}, {Name: "10.0.0.57"}}}
		// Use a tablePath with a missing redis client to trigger error
		tblPaths := []tablePath{{dbNamespace: "nonexistent_ns", dbName: "STATE_DB", tableName: "NEIGH_STATE_TABLE", tableKey: "10.0.0.57", delimitor: "|"}}

		c := MixedDbClient{
			mapkey:   mapkey,
			encoding: gnmipb.Encoding_JSON_IETF,
			paths:    []*gnmipb.Path{gnmiPath},
		}

		patches := gomonkey.ApplyPrivateMethod(&c, "getDbtablePath", func(_ *MixedDbClient, _ *gnmipb.Path, _ *gnmipb.Path) ([]tablePath, error) {
			return tblPaths, nil
		})
		defer patches.Reset()

		q := queue.NewPriorityQueue(1, false)
		once := make(chan struct{}, 1)
		var wg sync.WaitGroup
		wg.Add(1)

		go c.OnceRun(q, once, &wg, nil)

		once <- struct{}{}
		wg.Wait()

		// Should have a fatal message in the queue
		if q.Empty() {
			t.Fatalf("expected fatal message in queue")
		}
	})
}
