package commvault

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-sdk/helper/schema"
	"github.com/hashicorp/terraform-plugin-sdk/terraform"
)

func TestVMGroupV2IssueFixesSchema(t *testing.T) {
	resource := resourceVMGroup_V2()

	if err := resource.InternalValidate(nil, true); err != nil {
		t.Fatalf("VM Group V2 schema failed validation: %v", err)
	}

	creator := nestedBoolSchema(t, resource, "securityassociations", "iscreatorassociation")
	if creator == nil || creator.Type != schema.TypeBool {
		t.Fatal("iscreatorassociation must remain a native boolean")
	}

	accessNodes := resource.Schema["accessnodes"]
	if accessNodes == nil || accessNodes.Type != schema.TypeSet {
		t.Fatal("accessnodes must be a set block")
	}

	overwriteValidation := nestedStringSchema(t, resource, "content", "overwrite")
	if overwriteValidation == nil || overwriteValidation.Description == "" {
		t.Fatal("content.overwrite must document true/false semantics")
	}
}

func nestedBoolSchema(t *testing.T, resource *schema.Resource, blockName, fieldName string) *schema.Schema {
	t.Helper()
	block := resource.Schema[blockName]
	if block == nil || block.Elem == nil {
		return nil
	}
	nested := block.Elem.(*schema.Resource).Schema[fieldName]
	return nested
}

func nestedStringSchema(t *testing.T, resource *schema.Resource, blockName, fieldName string) *schema.Schema {
	t.Helper()
	block := resource.Schema[blockName]
	if block == nil || block.Elem == nil {
		return nil
	}
	nested := block.Elem.(*schema.Resource).Schema[fieldName]
	return nested
}

func TestVMGroupV2AccessNodeLifecycle(t *testing.T) {
	tests := []struct {
		name         string
		oldKey       string
		newKey       string
		oldID        int
		newID        int
		previousBoth bool
	}{
		{name: "legacy update", oldKey: "accessnode", newKey: "accessnode", oldID: 1, newID: 2},
		{name: "plural update", oldKey: "accessnodes", newKey: "accessnodes", oldID: 1, newID: 2},
		{name: "migrate unchanged", oldKey: "accessnode", newKey: "accessnodes", oldID: 1, newID: 1},
		{name: "migrate and change", oldKey: "accessnode", newKey: "accessnodes", oldID: 1, newID: 2},
		{name: "remove legacy", oldKey: "accessnode", oldID: 1},
		{name: "remove plural", oldKey: "accessnodes", oldID: 1},
		{name: "remove polluted prior state", oldKey: "accessnode", oldID: 1, previousBoth: true},
		{name: "legacy with polluted prior state", oldKey: "accessnode", newKey: "accessnode", oldID: 1, newID: 2, previousBoth: true},
		{name: "migrate polluted prior state", oldKey: "accessnode", newKey: "accessnodes", oldID: 1, newID: 1, previousBoth: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			nodes := []map[string]interface{}{{"id": tt.oldID, "type": 3}}
			var puts []map[string]json.RawMessage
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/V4/VmGroup/42" {
					t.Errorf("unexpected path %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
					return
				}
				switch r.Method {
				case http.MethodGet:
					_ = json.NewEncoder(w).Encode(map[string]interface{}{
						"name": "group", "accessNodeList": map[string]interface{}{"accessNode": nodes},
					})
				case http.MethodPut:
					var body map[string]json.RawMessage
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Errorf("decode PUT: %v", err)
					}
					puts = append(puts, body)
					if raw, ok := body["accessNode"]; ok {
						if err := json.Unmarshal(raw, &nodes); err != nil {
							t.Errorf("decode accessNode: %v", err)
						}
					}
					fmt.Fprint(w, `{"response":[{"errorCode":0}]}`)
				default:
					t.Errorf("unexpected method %s", r.Method)
				}
			}))
			defer server.Close()
			t.Setenv("CV_CSIP", server.URL)

			resource := resourceVMGroup_V2()
			oldConfig := map[string]interface{}{"name": "group", tt.oldKey: []interface{}{map[string]interface{}{"id": tt.oldID, "type": 3}}}
			if tt.previousBoth {
				oldConfig["accessnodes"] = oldConfig["accessnode"]
			}
			data := schema.TestResourceDataRaw(t, resource.Schema, oldConfig)
			data.SetId("42")
			state, err := resource.RefreshWithoutUpgrade(data.State(), nil)
			if err != nil {
				t.Fatal(err)
			}
			if !tt.previousBoth {
				other := "accessnodes"
				if tt.oldKey == other {
					other = "accessnode"
				}
				if state.Attributes[other+".#"] != "" && state.Attributes[other+".#"] != "0" {
					t.Fatalf("refresh populated unused alias %s: %#v", other, state.Attributes)
				}
			}

			config := map[string]interface{}{"name": "group"}
			if tt.newKey != "" {
				config[tt.newKey] = []interface{}{map[string]interface{}{"id": tt.newID, "type": 3}}
			}
			diff, err := resource.Diff(state, terraform.NewResourceConfigRaw(config), nil)
			if err != nil {
				t.Fatal(err)
			}
			if diff == nil {
				t.Fatal("expected a diff")
			}
			if diff.RequiresNew() {
				t.Fatal("access-node change would recreate the VM group")
			}
			state, err = resource.Apply(state, diff, nil)
			if tt.previousBoth && tt.newKey == "" {
				if err == nil || !strings.Contains(err.Error(), "cannot safely remove") || len(puts) != 0 {
					t.Fatalf("ambiguous removal must fail without an update: error=%v PUTs=%d", err, len(puts))
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(puts) != 1 {
				t.Fatalf("got %d PUT requests", len(puts))
			}
			raw, ok := puts[0]["accessNode"]
			if !ok {
				t.Fatalf("PUT omitted accessNode: %v", puts[0])
			}
			if tt.newKey == "" {
				if string(raw) != "[]" {
					t.Fatalf("removal sent %s; want []", raw)
				}
			} else {
				var sent []struct {
					ID int `json:"id"`
				}
				if err := json.Unmarshal(raw, &sent); err != nil || len(sent) != 1 || sent[0].ID != tt.newID {
					t.Fatalf("incorrect accessNode payload %s: %v", raw, err)
				}
				if state.Attributes[tt.newKey+".#"] != "1" {
					t.Fatalf("new alias not in state: %#v", state.Attributes)
				}
			}
			next, err := resource.Diff(state, terraform.NewResourceConfigRaw(config), nil)
			if err != nil {
				t.Fatal(err)
			}
			if next != nil {
				for key := range next.Attributes {
					if strings.HasPrefix(key, "accessnode.") || strings.HasPrefix(key, "accessnodes.") {
						t.Errorf("access-node drift after apply: %s", key)
					}
				}
			}
		})
	}
}

func TestVMGroupV2AccessNodeUpdateFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"response":[{"errorCode":123,"errorMessage":"invalid node"}]}`)
	}))
	defer server.Close()
	t.Setenv("CV_CSIP", server.URL)
	data := schema.TestResourceDataRaw(t, resourceVMGroup_V2().Schema, map[string]interface{}{
		"name": "group", "accessnodes": []interface{}{map[string]interface{}{"id": 9, "type": 3}},
	})
	data.SetId("42")
	err := resourceUpdateVMGroup_V2(data, nil)
	if err == nil || !strings.Contains(err.Error(), "123") || !strings.Contains(err.Error(), "invalid node") {
		t.Fatalf("expected API error, got %v", err)
	}
}

func TestVMGroupV2AccessNodeCreate(t *testing.T) {
	for _, alias := range []string{"accessnode", "accessnodes", ""} {
		t.Run("alias_"+alias, func(t *testing.T) {
			var methods []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				methods = append(methods, r.Method)
				switch r.Method {
				case http.MethodPost:
					if r.URL.Path != "/v5/VmGroup" {
						t.Errorf("unexpected create path: %s", r.URL.Path)
					}
					fmt.Fprint(w, `{"subclientId":42,"errorCode":0}`)
				case http.MethodPut:
					var body map[string]json.RawMessage
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
					}
					if string(body["accessNode"]) != `[{"id":9,"type":3}]` {
						t.Errorf("unexpected access nodes: %s", body["accessNode"])
					}
					fmt.Fprint(w, `{"response":[{"errorCode":0}]}`)
				case http.MethodGet:
					fmt.Fprint(w, `{"name":"group","accessNodeList":{"accessNode":[{"id":9,"type":3}]}}`)
				default:
					t.Errorf("unexpected method %s", r.Method)
				}
			}))
			defer server.Close()
			t.Setenv("CV_CSIP", server.URL)
			config := map[string]interface{}{
				"name":       "group",
				"hypervisor": []interface{}{map[string]interface{}{"id": 7}},
			}
			if alias != "" {
				config[alias] = []interface{}{map[string]interface{}{"id": 9, "type": 3}}
			}
			data := schema.TestResourceDataRaw(t, resourceVMGroup_V2().Schema, config)
			if err := resourceCreateVMGroup_V2(data, nil); err != nil {
				t.Fatal(err)
			}
			want := "POST,GET"
			if alias != "" {
				want = "POST,PUT,GET"
			}
			if got := strings.Join(methods, ","); got != want {
				t.Fatalf("got methods %s, want %s", got, want)
			}
			for _, key := range []string{"accessnode", "accessnodes"} {
				_, present := data.GetOk(key)
				if present != (key == alias) {
					t.Fatalf("%s present=%v for alias %s", key, present, alias)
				}
			}
		})
	}
}

func TestVMGroupV2AccessNodeReadOmitted(t *testing.T) {
	for _, body := range []string{`{"name":"group"}`, `{"name":"group","accessNodeList":{}}`} {
		t.Run(body, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, body)
			}))
			defer server.Close()
			t.Setenv("CV_CSIP", server.URL)
			data := schema.TestResourceDataRaw(t, resourceVMGroup_V2().Schema, map[string]interface{}{
				"accessnode": []interface{}{map[string]interface{}{"id": 9, "type": 3}},
			})
			data.SetId("42")
			if err := resourceReadVMGroup_V2(data, nil); err != nil {
				t.Fatal(err)
			}
			if _, ok := data.GetOk("accessnode"); !ok {
				t.Fatal("omitted API access nodes cleared existing state")
			}
		})
	}
}

func TestVMGroupV2AccessNodeAliasesConflict(t *testing.T) {
	config := terraform.NewResourceConfigRaw(map[string]interface{}{
		"name":        "group",
		"accessnode":  []interface{}{map[string]interface{}{"id": 1}},
		"accessnodes": []interface{}{map[string]interface{}{"id": 2}},
	})
	_, errs := resourceVMGroup_V2().Validate(config)
	for _, err := range errs {
		if strings.Contains(err.Error(), "conflicts with") {
			return
		}
	}
	t.Fatalf("expected conflicting aliases error, got %v", errs)
}

func TestVMGroupV2AccessNodeCreateUpdateFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			fmt.Fprint(w, `{"subclientId":42}`)
		case http.MethodPut:
			fmt.Fprint(w, `{"response":[{"errorCode":123,"errorMessage":"invalid node"}]}`)
		default:
			t.Errorf("unexpected request %s", r.Method)
		}
	}))
	defer server.Close()
	t.Setenv("CV_CSIP", server.URL)
	data := schema.TestResourceDataRaw(t, resourceVMGroup_V2().Schema, map[string]interface{}{
		"name":       "group",
		"hypervisor": []interface{}{map[string]interface{}{"id": 7}},
		"accessnode": []interface{}{map[string]interface{}{"id": 9, "type": 3}},
	})
	err := resourceCreateVMGroup_V2(data, nil)
	if err == nil || !strings.Contains(err.Error(), "invalid node") || data.Id() != "42" {
		t.Fatalf("expected error and created group ID, got id=%s error=%v", data.Id(), err)
	}
}

func TestVMGroupV2UpdateResponseErrors(t *testing.T) {
	tests := []struct {
		name string
		body string
		want string
	}{
		{"second result", `{"response":[{"errorCode":0},{"errorCode":123,"errorMessage":"invalid node"}]}`, "invalid node"},
		{"top level", `{"errorCode":8,"errorMessage":"update failed"}`, "update failed"},
		{"invalid json", `{`, "decode VM group update response"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, tt.body)
			}))
			defer server.Close()
			t.Setenv("CV_CSIP", server.URL)
			data := schema.TestResourceDataRaw(t, resourceVMGroup_V2().Schema, map[string]interface{}{
				"accessnodes": []interface{}{map[string]interface{}{"id": 9}},
			})
			data.SetId("42")
			if err := resourceUpdateVMGroup_V2(data, nil); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("expected %q, got %v", tt.want, err)
			}
		})
	}
}

func TestVMGroupV2UnrelatedUpdateOmitsAccessNodes(t *testing.T) {
	var request map[string]json.RawMessage
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error(err)
			}

			fmt.Fprint(w, `{"response":[{"errorCode":0}]}`)
		} else {
			fmt.Fprint(w, `{"name":"new","accessNodeList":{"accessNode":[{"id":9,"type":3}]}}`)
		}
	}))
	defer server.Close()
	t.Setenv("CV_CSIP", server.URL)
	resource := resourceVMGroup_V2()
	nodes := []interface{}{map[string]interface{}{"id": 9, "type": 3}}
	data := schema.TestResourceDataRaw(t, resource.Schema, map[string]interface{}{"name": "old", "accessnode": nodes})
	data.SetId("42")
	config := terraform.NewResourceConfigRaw(map[string]interface{}{"name": "new", "accessnode": nodes})
	diff, err := resource.Diff(data.State(), config, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := resource.Apply(data.State(), diff, nil); err != nil {
		t.Fatal(err)
	}
	if _, ok := request["accessNode"]; ok {
		t.Fatalf("unrelated update unexpectedly modified access nodes: %s", request["accessNode"])
	}
}

func TestVMGroupV2RefreshDoesNotAddUnconfiguredAccessNodeType(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"name":"group","accessNodeList":{"accessNode":[{"id":9,"type":3}]}}`)
	}))
	defer server.Close()
	t.Setenv("CV_CSIP", server.URL)
	resource := resourceVMGroup_V2()
	config := map[string]interface{}{
		"name":       "group",
		"accessnode": []interface{}{map[string]interface{}{"id": 9}},
	}

	data := schema.TestResourceDataRaw(t, resource.Schema, config)
	data.SetId("42")
	state, err := resource.RefreshWithoutUpgrade(data.State(), nil)
	if err != nil {
		t.Fatal(err)
	}
	diff, err := resource.Diff(state, terraform.NewResourceConfigRaw(config), nil)
	if err != nil {
		t.Fatal(err)
	}
	if diff != nil {
		for key := range diff.Attributes {
			if strings.HasPrefix(key, "accessnode.") {
				t.Errorf("refresh caused access-node drift: %s", key)
			}
		}
	}
}

func TestVMGroupV2SavedGuestCredentialID(t *testing.T) {
	data := schema.TestResourceDataRaw(t, resourceVMGroup_V2().Schema, map[string]interface{}{
		"settings": []interface{}{map[string]interface{}{
			"guestcredentials": []interface{}{map[string]interface{}{
				"savedcredentials": []interface{}{map[string]interface{}{"id": 29}},
			}},
		}},
	})
	settings := build_vmgroup_v2_msgvmgroupsettings(data, data.Get("settings").([]interface{}))
	if settings == nil || settings.GuestCredentials == nil || settings.GuestCredentials.SavedCredentials == nil ||
		settings.GuestCredentials.SavedCredentials.Id == nil || *settings.GuestCredentials.SavedCredentials.Id != 29 {
		t.Fatalf("saved guest credential ID not sent: %#v", settings)
	}
}
