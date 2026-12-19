// SPDX-License-Identifier: MPL-2.0

package provider

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework-validators/setvalidator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/obot-platform/terraform-provider-obot/internal/client"
)

func tunnelTestToken(seed byte) string {
	raw := make([]byte, 64)
	for i := range raw {
		raw[i] = byte(i) + seed
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

func tunnelTestState(t *testing.T, model tunnelResourceModel) tfsdk.State {
	t.Helper()
	if model.AllowedURLs.ElementType(t.Context()) == nil {
		model.AllowedURLs = types.SetNull(types.StringType)
	}
	var schema resource.SchemaResponse
	newMCPTunnelResource().Schema(t.Context(), resource.SchemaRequest{}, &schema)
	state := tfsdk.State{Schema: schema.Schema}
	if diagnostics := state.Set(t.Context(), &model); diagnostics.HasError() {
		t.Fatal(diagnostics)
	}
	return state
}

func tunnelTestModel() tunnelResourceModel {
	token := tunnelTestToken(1)
	preview, _ := client.TunnelTokenPreview(token)
	return tunnelResourceModel{ID: types.StringValue("mt1"), DisplayName: types.StringValue("private"), Description: types.StringValue(""), AllowedURLs: types.SetValueMust(types.StringType, []attr.Value{types.StringValue("http://internal/*")}), Token: types.StringValue(token), TokenPreview: types.StringValue(preview), TokenRotationVersion: types.Int64Value(0)}
}

func TestTunnelRefreshToken(t *testing.T) {
	for _, test := range []struct {
		name              string
		token             types.String
		wantNull, warning bool
	}{
		{"same", types.StringValue(tunnelTestToken(1)), false, false},
		{"import", types.StringNull(), true, false},
		{"external rotation", types.StringValue(tunnelTestToken(2)), true, true},
		{"invalid cached token", types.StringValue("preview..."), true, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			preview, _ := client.TunnelTokenPreview(tunnelTestToken(1))
			model := tunnelResourceModel{Token: test.token}
			var diagnostics diag.Diagnostics
			model.refreshToken(preview, &diagnostics)
			if model.Token.IsNull() != test.wantNull || (len(diagnostics.Warnings()) > 0) != test.warning || model.TokenPreview.ValueString() != preview {
				t.Fatal("incorrect refresh token handling")
			}
		})
	}
}

func TestTunnelModifyPlan(t *testing.T) {
	for _, test := range []struct {
		name                         string
		old, next                    types.Int64
		imported, unknown, wantError bool
	}{
		{name: "metadata", old: types.Int64Value(0), next: types.Int64Value(0)},
		{name: "imported metadata", old: types.Int64Value(0), next: types.Int64Value(0), imported: true},
		{name: "rotation", old: types.Int64Value(0), next: types.Int64Value(1), unknown: true},
		{name: "unknown rotation", old: types.Int64Value(0), next: types.Int64Unknown(), unknown: true},
		{name: "decrease", old: types.Int64Value(2), next: types.Int64Value(1), wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			model := tunnelTestModel()
			model.TokenRotationVersion = test.old
			if test.imported {
				model.Token = types.StringNull()
			}
			state := tunnelTestState(t, model)
			model.TokenRotationVersion = test.next
			model.Token = types.StringUnknown()
			model.TokenPreview = types.StringUnknown()
			planned := tunnelTestState(t, model)
			plan := tfsdk.Plan(planned)
			response := resource.ModifyPlanResponse{Plan: plan}
			(&mcpTunnelResource{}).ModifyPlan(t.Context(), resource.ModifyPlanRequest{State: state, Plan: plan}, &response)
			if response.Diagnostics.HasError() != test.wantError {
				t.Fatal(response.Diagnostics)
			}
			if test.wantError {
				return
			}
			if d := response.Plan.Get(t.Context(), &model); d.HasError() {
				t.Fatal(d)
			}
			if model.Token.IsUnknown() != test.unknown || (!test.unknown && model.Token.IsNull() != test.imported) {
				t.Fatal("incorrect planned token")
			}
		})
	}
}

func TestTunnelImport(t *testing.T) {
	for _, id := range []string{"mt1", "../mt1", "display name"} {
		t.Run(id, func(t *testing.T) {
			response := resource.ImportStateResponse{State: tunnelTestState(t, tunnelResourceModel{})}
			(&mcpTunnelResource{}).ImportState(t.Context(), resource.ImportStateRequest{ID: id}, &response)
			if response.Diagnostics.HasError() != (id != "mt1") {
				t.Fatal(response.Diagnostics)
			}
			if id != "mt1" {
				return
			}
			var model tunnelResourceModel
			if d := response.State.Get(t.Context(), &model); d.HasError() {
				t.Fatal(d)
			}
			if !model.Token.IsNull() || model.TokenRotationVersion.ValueInt64() != 0 || model.ID.ValueString() != id || len(response.Diagnostics.Warnings()) != 1 {
				t.Fatal("import did not preserve safe token semantics")
			}
		})
	}
}

// The acceptance test for importing a missing tunnel can only see that some
// error names the resource, so this pins the two steps it depends on: the ID is
// accepted as well-formed, and a 404 on the read that follows removes the state.
func TestTunnelImportOfMissingTunnelReadsThatID(t *testing.T) {
	const id = "mt-does-not-exist"
	var (
		mu        sync.Mutex
		requested string
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Discobox may probe a newly listening port at /; only API requests count.
		if strings.HasPrefix(r.URL.Path, "/api/") {
			mu.Lock()
			requested = r.URL.Path
			mu.Unlock()
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()
	conn, err := client.New(server.URL, "test-key", "test")
	if err != nil {
		t.Fatal(err)
	}
	r := &mcpTunnelResource{client: conn}
	imported := resource.ImportStateResponse{State: tunnelTestState(t, tunnelResourceModel{})}
	r.ImportState(t.Context(), resource.ImportStateRequest{ID: id}, &imported)
	if imported.Diagnostics.HasError() {
		t.Fatalf("a well-formed ID was refused: %v", imported.Diagnostics)
	}
	read := resource.ReadResponse{State: imported.State}
	r.Read(t.Context(), resource.ReadRequest{State: imported.State}, &read)
	mu.Lock()
	path := requested
	mu.Unlock()
	if read.Diagnostics.HasError() || !read.State.Raw.IsNull() || !strings.HasSuffix(path, "/"+id) {
		t.Fatalf("read of %q: path %q, state null %t, diagnostics %v", id, path, read.State.Raw.IsNull(), read.Diagnostics)
	}
}

func TestTunnelUpdatePartialFailure(t *testing.T) {
	for _, test := range []struct {
		name                           string
		metadataStatus, rotationStatus int
		version                        int64
		wantName                       string
		wantVersion                    int64
		wantError                      bool
	}{
		{"metadata failure", 400, 200, 1, "private", 0, true},
		{"rotation failure", 200, 500, 1, "updated", 0, true},
		{"success", 200, 200, 1, "updated", 1, false},
		{"decrease at apply", 200, 200, -1, "private", 0, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				result := client.Tunnel{ID: "mt1", Manifest: client.TunnelManifest{DisplayName: "updated", AllowedURLs: []string{"http://internal/*"}}}
				if r.Method == http.MethodPut {
					w.WriteHeader(test.metadataStatus)
					result.Token, _ = client.TunnelTokenPreview(tunnelTestToken(1))
				} else {
					w.WriteHeader(test.rotationStatus)
					result.Token = tunnelTestToken(2)
				}
				_ = json.NewEncoder(w).Encode(result)
			}))
			defer server.Close()
			conn, err := client.New(server.URL, "test-key", "test")
			if err != nil {
				t.Fatal(err)
			}
			model := tunnelTestModel()
			state := tunnelTestState(t, model)
			model.DisplayName = types.StringValue("updated")
			model.TokenRotationVersion = types.Int64Value(test.version)
			plan := tunnelTestState(t, model)
			response := resource.UpdateResponse{State: state}
			(&mcpTunnelResource{client: conn}).Update(t.Context(), resource.UpdateRequest{State: state, Plan: tfsdk.Plan(plan)}, &response)
			if response.Diagnostics.HasError() != test.wantError {
				t.Fatal(response.Diagnostics)
			}
			if d := response.State.Get(t.Context(), &model); d.HasError() {
				t.Fatal(d)
			}
			if model.DisplayName.ValueString() != test.wantName || model.TokenRotationVersion.ValueInt64() != test.wantVersion {
				t.Fatal("successful metadata or prior rotation trigger was not retained")
			}
			if test.version < 0 && calls != 0 {
				t.Fatal("decreasing version mutated the API")
			}
		})
	}
}

func TestTunnelReadAndDeleteErrors(t *testing.T) {
	for _, status := range []int{400, 403, 404, 500} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
		conn, err := client.New(server.URL, "test-key", "test")
		if err != nil {
			t.Fatal(err)
		}
		r := &mcpTunnelResource{client: conn}
		state := tunnelTestState(t, tunnelTestModel())
		read := resource.ReadResponse{State: state}
		r.Read(t.Context(), resource.ReadRequest{State: state}, &read)
		if read.Diagnostics.HasError() != (status != 404) || read.State.Raw.IsNull() != (status == 404) {
			t.Fatal("read must remove state only on 404")
		}
		deleted := resource.DeleteResponse{State: state}
		r.Delete(t.Context(), resource.DeleteRequest{State: state}, &deleted)
		if deleted.Diagnostics.HasError() != (status != 404) {
			t.Fatal("delete must preserve dependency and permission errors")
		}
		server.Close()
	}
}

func TestTunnelCreateIncompleteSecret(t *testing.T) {
	preview, _ := client.TunnelTokenPreview(tunnelTestToken(1))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(client.Tunnel{ID: "mt1", Token: preview, Manifest: client.TunnelManifest{DisplayName: "private", AllowedURLs: []string{"http://internal/*"}}})
	}))
	defer server.Close()
	conn, err := client.New(server.URL, "test-key", "test")
	if err != nil {
		t.Fatal(err)
	}
	model := tunnelTestModel()
	model.ID = types.StringUnknown()
	model.Token = types.StringUnknown()
	model.TokenPreview = types.StringUnknown()
	plan := tunnelTestState(t, model)
	response := resource.CreateResponse{State: tfsdk.State{Schema: plan.Schema}}
	(&mcpTunnelResource{client: conn}).Create(t.Context(), resource.CreateRequest{Plan: tfsdk.Plan(plan)}, &response)
	if !response.Diagnostics.HasError() {
		t.Fatal("create accepted a preview as a complete secret")
	}
	if d := response.State.Get(t.Context(), &model); d.HasError() {
		t.Fatal(d)
	}
	if model.ID.ValueString() != "mt1" || !model.Token.IsNull() {
		t.Fatal("failed secret capture lost the recoverable ID or stored a preview as a token")
	}
}

func TestTunnelDataSources(t *testing.T) {
	preview, _ := client.TunnelTokenPreview(tunnelTestToken(1))
	for _, test := range []struct {
		name, body string
		wantError  bool
		count      int
	}{
		{"empty", `{"items":[]}`, false, 0},
		{"null items", `{"items":null}`, false, 0},
		{"sorted", `{"items":[{"id":"mt2","token":"` + preview + `"},{"id":"mt1","token":"` + preview + `"}]}`, false, 2},
		{"unrecognized preview format", `{"items":[{"id":"mt1","token":"abc123..."}]}`, false, 1},
		{"reject full tokens", `{"items":[{"id":"mt1","token":"` + tunnelTestToken(1) + `"}]}`, true, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(test.body)) }))
			defer server.Close()
			conn, err := client.New(server.URL, "test-key", "test")
			if err != nil {
				t.Fatal(err)
			}
			d := &mcpTunnelsDataSource{client: conn}
			var schema datasource.SchemaResponse
			d.Schema(t.Context(), datasource.SchemaRequest{}, &schema)
			response := datasource.ReadResponse{State: tfsdk.State{Schema: schema.Schema}}
			d.Read(t.Context(), datasource.ReadRequest{}, &response)
			if response.Diagnostics.HasError() != test.wantError {
				t.Fatal(response.Diagnostics)
			}
			if test.wantError {
				return
			}
			var model tunnelsDataModel
			if ds := response.State.Get(t.Context(), &model); ds.HasError() {
				t.Fatal(ds)
			}
			if model.Tunnels.IsNull() || len(model.Tunnels.Elements()) != test.count {
				t.Fatal("incorrect list shape")
			}
			if test.count > 0 {
				first, ok := model.Tunnels.Elements()[0].(types.Object)
				if !ok {
					t.Fatal("expected an object")
				}
				id, ok := first.Attributes()["id"].(types.String)
				if !ok || id.ValueString() != "mt1" {
					t.Fatal("list is not sorted")
				}
			}
		})
	}
}

func TestTunnelValidators(t *testing.T) {
	for _, test := range []struct {
		value      string
		allowEmpty bool
		valid      bool
	}{
		{"private", false, true},
		{"", false, false},
		{"", true, true},
		{" trailing ", false, false},
		{" trailing ", true, false},
		{"multi\nline", true, true},
	} {
		var resp validator.StringResponse
		trimmedString(test.allowEmpty).ValidateString(t.Context(), validator.StringRequest{ConfigValue: types.StringValue(test.value)}, &resp)
		if resp.Diagnostics.HasError() == test.valid {
			t.Errorf("unexpected trimmed-string validation for %q (allowEmpty=%v)", test.value, test.allowEmpty)
		}
	}
	allowlist := setvalidator.ValueStringsAre(trimmedString(false), allowedURLRule{})
	for _, test := range []struct {
		value types.String
		valid bool
	}{
		{types.StringValue("*"), true},
		{types.StringValue("*.internal"), true},
		{types.StringValue("http://internal/*"), true},
		{types.StringValue(""), false},
		{types.StringValue("a*b"), false},
		{types.StringValue("*a*"), false},
		{types.StringValue(" x"), false},
		{types.StringUnknown(), true},
	} {
		var resp validator.SetResponse
		allowlist.ValidateSet(t.Context(), validator.SetRequest{ConfigValue: types.SetValueMust(types.StringType, []attr.Value{test.value})}, &resp)
		if resp.Diagnostics.HasError() == test.valid {
			t.Errorf("unexpected allowlist validation for %s", test.value)
		}
	}
	for _, test := range []struct {
		value string
		valid bool
	}{{"mt1", true}, {"../mt1", false}, {"Display Name", false}} {
		var resp validator.StringResponse
		tunnelID().ValidateString(t.Context(), validator.StringRequest{ConfigValue: types.StringValue(test.value)}, &resp)
		if resp.Diagnostics.HasError() == test.valid {
			t.Errorf("unexpected ID validation for %q", test.value)
		}
	}
}

func TestTunnelRefreshTokenUnrecognizedPreview(t *testing.T) {
	model := tunnelResourceModel{Token: types.StringValue(tunnelTestToken(1))}
	var diagnostics diag.Diagnostics
	model.refreshToken("new-format-preview", &diagnostics)
	if model.Token.IsNull() || len(diagnostics.Warnings()) != 1 || model.TokenPreview.ValueString() != "new-format-preview" {
		t.Fatal("an unrecognized preview format must keep the token and warn")
	}
}

func TestTunnelUpdateKeepsPlannedToken(t *testing.T) {
	// The server reports a different preview, as after an external rotation
	// between refresh and apply. Apply must still match the plan.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		preview, _ := client.TunnelTokenPreview(tunnelTestToken(9))
		_ = json.NewEncoder(w).Encode(client.Tunnel{ID: "mt1", Token: preview, Manifest: client.TunnelManifest{DisplayName: "updated", AllowedURLs: []string{"http://internal/*"}}})
	}))
	defer server.Close()
	conn, err := client.New(server.URL, "test-key", "test")
	if err != nil {
		t.Fatal(err)
	}
	model := tunnelTestModel()
	state := tunnelTestState(t, model)
	model.DisplayName = types.StringValue("updated")
	plan := tunnelTestState(t, model)
	response := resource.UpdateResponse{State: state}
	(&mcpTunnelResource{client: conn}).Update(t.Context(), resource.UpdateRequest{State: state, Plan: tfsdk.Plan(plan)}, &response)
	if response.Diagnostics.HasError() {
		t.Fatal(response.Diagnostics)
	}
	var got tunnelResourceModel
	if d := response.State.Get(t.Context(), &got); d.HasError() {
		t.Fatal(d)
	}
	if !got.Token.Equal(model.Token) || !got.TokenPreview.Equal(model.TokenPreview) || got.DisplayName.ValueString() != "updated" {
		t.Fatal("metadata update changed planned token values")
	}
}

func TestTunnelRotationIncompleteSecret(t *testing.T) {
	// Obot revokes the old token as soon as it rotates, so state must not
	// keep it even when the new secret is unusable.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		preview, _ := client.TunnelTokenPreview(tunnelTestToken(2))
		_ = json.NewEncoder(w).Encode(client.Tunnel{ID: "mt1", Token: preview})
	}))
	defer server.Close()
	conn, err := client.New(server.URL, "test-key", "test")
	if err != nil {
		t.Fatal(err)
	}
	model := tunnelTestModel()
	state := tunnelTestState(t, model)
	model.TokenRotationVersion = types.Int64Value(1)
	plan := tunnelTestState(t, model)
	response := resource.UpdateResponse{State: state}
	(&mcpTunnelResource{client: conn}).Update(t.Context(), resource.UpdateRequest{State: state, Plan: tfsdk.Plan(plan)}, &response)
	if len(response.Diagnostics.Errors()) != 1 {
		t.Fatalf("expected one error, got %v", response.Diagnostics)
	}
	var got tunnelResourceModel
	if d := response.State.Get(t.Context(), &got); d.HasError() {
		t.Fatal(d)
	}
	if !got.Token.IsNull() || got.TokenRotationVersion.ValueInt64() != 1 {
		t.Fatal("rotation kept a revoked token or lost the rotation version")
	}
}

func TestTunnelImportByIdentity(t *testing.T) {
	r := &mcpTunnelResource{}
	var identitySchema resource.IdentitySchemaResponse
	r.IdentitySchema(t.Context(), resource.IdentitySchemaRequest{}, &identitySchema)
	for _, test := range []struct {
		id    string
		valid bool
	}{{"mt1", true}, {"../mt1", false}} {
		identity := &tfsdk.ResourceIdentity{Schema: identitySchema.IdentitySchema}
		if d := identity.Set(t.Context(), tunnelIdentityModel{ID: types.StringValue(test.id)}); d.HasError() {
			t.Fatal(d)
		}
		response := resource.ImportStateResponse{State: tunnelTestState(t, tunnelResourceModel{}), Identity: identity}
		r.ImportState(t.Context(), resource.ImportStateRequest{Identity: identity}, &response)
		if response.Diagnostics.HasError() == test.valid {
			t.Fatal(response.Diagnostics)
		}
		if !test.valid {
			continue
		}
		var model tunnelResourceModel
		if d := response.State.Get(t.Context(), &model); d.HasError() {
			t.Fatal(d)
		}
		if model.ID.ValueString() != test.id || !model.Token.IsNull() || model.TokenRotationVersion.ValueInt64() != 0 {
			t.Fatal("identity import did not preserve safe token semantics")
		}
	}
}
