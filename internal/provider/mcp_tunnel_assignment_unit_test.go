// SPDX-License-Identifier: MPL-2.0

package provider

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/obot-platform/terraform-provider-obot/internal/client"
)

func TestTunnelAssignmentPlanID(t *testing.T) {
	const source = "https://github.example/catalog"
	r := &mcpTunnelAssignmentResource{}
	for _, tt := range []struct {
		name string
		key  types.String
		want types.String
	}{
		{name: "same entry", key: types.StringValue("inventory"), want: types.StringValue("default|inventory|" + source)},
		{name: "replacement entry", key: types.StringValue("warehouse"), want: types.StringValue("default|warehouse|" + source)},
		{name: "unknown entry", key: types.StringUnknown(), want: types.StringUnknown()},
	} {
		t.Run(tt.name, func(t *testing.T) {
			model := tunnelAssignmentModel{
				CatalogID: types.StringValue("default"),
				SourceURL: types.StringValue(source),
				EntryKey:  tt.key,
				ID:        types.StringUnknown(),
			}
			plan := tfsdk.Plan(testManagementState(t, r, &model))
			response := resource.ModifyPlanResponse{Plan: plan}
			r.ModifyPlan(t.Context(), resource.ModifyPlanRequest{Plan: plan}, &response)
			if response.Diagnostics.HasError() {
				t.Fatal(response.Diagnostics)
			}
			var id types.String
			if diagnostics := response.Plan.GetAttribute(t.Context(), path.Root("id"), &id); diagnostics.HasError() {
				t.Fatal(diagnostics)
			}
			if id != tt.want {
				t.Fatalf("planned ID = %v, want %v", id, tt.want)
			}
		})
	}
}

func TestTunnelAssignmentResourceLifecycle(t *testing.T) {
	const (
		source = "https://github.example/catalog/tree/main/entries"
		target = "https://inventory.internal/mcp"
		newURL = "https://warehouse.internal/mcp"
		id     = "default|inventory.v1|" + source
	)
	var lock sync.Mutex
	var saved *client.TunnelAssignmentInput
	current := target
	var writes int
	var putAttempts int
	failBeforeSave := false
	failAfterSave := true
	conn := testManagementClient(t, func(w http.ResponseWriter, r *http.Request) {
		lock.Lock()
		defer lock.Unlock()
		if r.URL.Path != "/api/mcp-catalogs/default/entries/by-key/inventory.v1/tunnel" || r.URL.Query().Get("sourceURL") != source {
			t.Errorf("incorrect scoped assignment endpoint: %s", r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch r.Method {
		case http.MethodPut:
			putAttempts++
			var input client.TunnelAssignmentInput
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil || input.ExpectedURL != current {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if failBeforeSave {
				failBeforeSave = false
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			saved = &input
			writes++
			if failAfterSave {
				failAfterSave = false
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
		case http.MethodDelete:
			saved = nil
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if saved == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		result := client.TunnelAssignment{
			TunnelAssignmentInput: *saved,
			CurrentURL:            current,
			Valid:                 saved.ExpectedURL == current,
		}
		if !result.Valid {
			result.Reason = "expectedURL must match the current Git catalog entry fixedURL"
		}
		if err := json.NewEncoder(w).Encode(result); err != nil {
			t.Error(err)
		}
	})
	r := &mcpTunnelAssignmentResource{client: conn}
	ctx := t.Context()
	model := tunnelAssignmentModel{
		CatalogID:   types.StringValue("default"),
		SourceURL:   types.StringValue(source),
		EntryKey:    types.StringValue("inventory.v1"),
		ExpectedURL: types.StringValue(target),
		TunnelID:    types.StringValue("mt1office"),
	}
	plan := func() tfsdk.State { return testManagementState(t, r, &model) }
	read := func(state tfsdk.State) resource.ReadResponse {
		t.Helper()
		response := resource.ReadResponse{State: state}
		r.Read(ctx, resource.ReadRequest{State: state}, &response)
		if response.Diagnostics.HasError() {
			t.Fatal(response.Diagnostics)
		}
		return response
	}

	created := resource.CreateResponse{State: plan()}
	r.Create(ctx, resource.CreateRequest{Plan: tfsdk.Plan(plan())}, &created)
	if created.Diagnostics.HasError() {
		t.Fatal(created.Diagnostics)
	}
	recreated := resource.CreateResponse{State: plan()}
	r.Create(ctx, resource.CreateRequest{Plan: tfsdk.Plan(plan())}, &recreated)
	if !recreated.Diagnostics.HasError() {
		t.Fatal("create adopted an existing matching assignment")
	}
	model.TunnelID = types.StringValue("mt1other")
	conflict := resource.CreateResponse{State: plan()}
	r.Create(ctx, resource.CreateRequest{Plan: tfsdk.Plan(plan())}, &conflict)
	if !conflict.Diagnostics.HasError() {
		t.Fatal("create accepted a different existing tunnel assignment")
	}
	model.TunnelID = types.StringValue("mt1office")

	imported := resource.ImportStateResponse{State: plan()}
	r.ImportState(ctx, resource.ImportStateRequest{ID: id}, &imported)
	if imported.Diagnostics.HasError() {
		t.Fatal(imported.Diagnostics)
	}
	adopted := read(imported.State)
	if !adopted.State.Raw.Equal(created.State.Raw) {
		t.Fatal("import did not adopt the saved assignment")
	}

	lock.Lock()
	current = newURL
	lock.Unlock()
	drifted := read(adopted.State)
	var refreshed tunnelAssignmentModel
	if diagnostics := drifted.State.Get(ctx, &refreshed); diagnostics.HasError() {
		t.Fatal(diagnostics)
	}
	if refreshed.Valid.ValueBool() || refreshed.CurrentURL.ValueString() != newURL || refreshed.ExpectedURL.ValueString() != target || len(drifted.Diagnostics.Warnings()) != 1 {
		t.Fatal("refresh did not show the invalid saved assignment without implicitly approving the new destination")
	}

	model.ExpectedURL = types.StringValue(newURL)
	model.TunnelID = types.StringValue("mt1warehouse")
	lock.Lock()
	failBeforeSave = true
	lock.Unlock()
	failed := resource.UpdateResponse{State: drifted.State}
	r.Update(ctx, resource.UpdateRequest{Plan: tfsdk.Plan(plan()), State: drifted.State}, &failed)
	if !failed.Diagnostics.HasError() || !failed.State.Raw.Equal(drifted.State.Raw) {
		t.Fatal("update retried despite a different saved assignment")
	}

	lock.Lock()
	failAfterSave = true
	lock.Unlock()
	updated := resource.UpdateResponse{State: drifted.State}
	r.Update(ctx, resource.UpdateRequest{Plan: tfsdk.Plan(plan()), State: drifted.State}, &updated)
	if updated.Diagnostics.HasError() {
		t.Fatal(updated.Diagnostics)
	}
	var updatedModel tunnelAssignmentModel
	if diagnostics := updated.State.Get(ctx, &updatedModel); diagnostics.HasError() {
		t.Fatal(diagnostics)
	}
	if updatedModel.ExpectedURL != model.ExpectedURL || updatedModel.TunnelID != model.TunnelID || !updatedModel.Valid.ValueBool() {
		t.Fatal("update did not record the confirmed assignment")
	}
	lock.Lock()
	saved.ExpectedURL = newURL + "?token=secret"
	lock.Unlock()
	unsupported := read(updated.State)
	if diagnostics := unsupported.State.Get(ctx, &refreshed); diagnostics.HasError() {
		t.Fatal(diagnostics)
	}
	if !refreshed.ExpectedURL.IsNull() || refreshed.TunnelID != model.TunnelID || refreshed.Valid.ValueBool() || len(unsupported.Diagnostics.Warnings()) != 1 {
		t.Fatal("refresh did not omit the query-bearing approved URL and warn")
	}

	for range 2 {
		var response resource.DeleteResponse
		r.Delete(ctx, resource.DeleteRequest{State: updated.State}, &response)
		if response.Diagnostics.HasError() {
			t.Fatal(response.Diagnostics)
		}
	}
	if state := read(updated.State).State; !state.Raw.IsNull() {
		t.Fatal("refresh retained a cleared assignment")
	}
	lock.Lock()
	defer lock.Unlock()
	if saved != nil || writes != 4 || putAttempts != 5 {
		t.Fatalf("unexpected assignment writes or remaining approval after destroy: %d writes, %d PUT attempts", writes, putAttempts)
	}
}

func TestTunnelAssignmentFailedCreateKeepsConfirmedAssignment(t *testing.T) {
	const target = "https://inventory.internal/mcp"
	var lock sync.Mutex
	var saved bool
	conn := testManagementClient(t, func(w http.ResponseWriter, req *http.Request) {
		lock.Lock()
		defer lock.Unlock()
		switch req.Method {
		case http.MethodPut:
			saved = true
			http.Error(w, "could not request catalog sync", http.StatusInternalServerError)
		case http.MethodGet:
			if !saved {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			result := client.TunnelAssignment{
				TunnelAssignmentInput: client.TunnelAssignmentInput{TunnelID: "mt1office", ExpectedURL: target},
				CurrentURL:            target,
				Valid:                 true,
			}
			if err := json.NewEncoder(w).Encode(result); err != nil {
				t.Error(err)
			}
		case http.MethodDelete:
			saved = false
			w.WriteHeader(http.StatusNoContent)
		}
	})
	r := &mcpTunnelAssignmentResource{client: conn}
	model := tunnelAssignmentModel{
		CatalogID:   types.StringValue("default"),
		SourceURL:   types.StringValue("https://github.example/catalog"),
		EntryKey:    types.StringValue("inventory"),
		ExpectedURL: types.StringValue(target),
		TunnelID:    types.StringValue("mt1office"),
	}
	state := testManagementState(t, r, &model)
	created := resource.CreateResponse{State: state}
	r.Create(t.Context(), resource.CreateRequest{Plan: tfsdk.Plan(state)}, &created)
	if !created.Diagnostics.HasError() {
		t.Fatal("create did not report failed reconciliation")
	}
	var recorded tunnelAssignmentModel
	if diagnostics := created.State.Get(t.Context(), &recorded); diagnostics.HasError() {
		t.Fatal(diagnostics)
	}
	if recorded.ID != model.id() {
		t.Fatal("failed create did not record the confirmed assignment")
	}
	var destroyed resource.DeleteResponse
	r.Delete(t.Context(), resource.DeleteRequest{State: created.State}, &destroyed)
	lock.Lock()
	defer lock.Unlock()
	if destroyed.Diagnostics.HasError() || saved {
		t.Fatal("destroy did not clear the retained assignment", destroyed.Diagnostics)
	}
}

func TestTunnelAssignmentRejectsLegacySourceImport(t *testing.T) {
	r := &mcpTunnelAssignmentResource{}
	resp := resource.ImportStateResponse{}
	r.ImportState(t.Context(), resource.ImportStateRequest{ID: "default|inventory|" + legacyCatalogSource}, &resp)
	if errors := resp.Diagnostics.Errors(); len(errors) != 1 || !strings.Contains(errors[0].Summary(), "Legacy Catalog Source") {
		t.Fatal(resp.Diagnostics)
	}
}

func TestTunnelAssignmentRejectsSourceQuery(t *testing.T) {
	ctx := t.Context()
	const source = "https://github.example/catalog?private_token=fixture-secret"
	r := &mcpTunnelAssignmentResource{client: testManagementClient(t, func(w http.ResponseWriter, _ *http.Request) {
		t.Error("query-bearing source should be rejected before contacting Obot")
		w.WriteHeader(http.StatusBadRequest)
	})}
	model := tunnelAssignmentModel{
		CatalogID:   types.StringValue("default"),
		SourceURL:   types.StringValue(source),
		EntryKey:    types.StringValue("inventory"),
		TunnelID:    types.StringValue("mt1office"),
		ExpectedURL: types.StringValue("https://inventory.example/mcp"),
	}
	state := testManagementState(t, r, &model)
	plan := tfsdk.Plan(state)
	state.RemoveResource(ctx)

	var schemaResponse resource.SchemaResponse
	r.Schema(ctx, resource.SchemaRequest{}, &schemaResponse)
	sourceAttribute, ok := schemaResponse.Schema.Attributes["source_url"].(schema.StringAttribute)
	if !ok {
		t.Fatal("expected source_url to be a string attribute")
	}
	var validated validator.StringResponse
	for _, v := range sourceAttribute.Validators {
		v.ValidateString(ctx, validator.StringRequest{Path: path.Root("source_url"), ConfigValue: model.SourceURL}, &validated)
	}
	planned := resource.ModifyPlanResponse{Plan: plan}
	r.ModifyPlan(ctx, resource.ModifyPlanRequest{Plan: plan}, &planned)
	created := resource.CreateResponse{State: state}
	r.Create(ctx, resource.CreateRequest{Plan: plan}, &created)
	updated := resource.UpdateResponse{State: state}
	r.Update(ctx, resource.UpdateRequest{Plan: plan}, &updated)

	imported := resource.ImportStateResponse{State: state}
	r.ImportState(ctx, resource.ImportStateRequest{ID: "default|inventory|" + source}, &imported)
	var identitySchema resource.IdentitySchemaResponse
	r.IdentitySchema(ctx, resource.IdentitySchemaRequest{}, &identitySchema)
	identity := &tfsdk.ResourceIdentity{Schema: identitySchema.IdentitySchema}
	if diagnostics := identity.Set(ctx, model.identity()); diagnostics.HasError() {
		t.Fatal(diagnostics)
	}
	identityImport := resource.ImportStateResponse{State: state, Identity: identity}
	r.ImportState(ctx, resource.ImportStateRequest{}, &identityImport)

	for _, result := range []struct {
		name   string
		errors []diag.Diagnostic
	}{
		{name: "configuration", errors: validated.Diagnostics.Errors()},
		{name: "plan", errors: planned.Diagnostics.Errors()},
		{name: "create", errors: created.Diagnostics.Errors()},
		{name: "update", errors: updated.Diagnostics.Errors()},
		{name: "ID import", errors: imported.Diagnostics.Errors()},
		{name: "identity import", errors: identityImport.Diagnostics.Errors()},
	} {
		if len(result.errors) != 1 || !strings.Contains(result.errors[0].Detail(), "query") || strings.Contains(result.errors[0].Detail(), "fixture-secret") {
			t.Errorf("%s did not report the query restriction safely", result.name)
		}
	}
	if !created.State.Raw.IsNull() || !updated.State.Raw.IsNull() || !imported.State.Raw.IsNull() || !identityImport.State.Raw.IsNull() {
		t.Fatal("an assignment with a query-bearing source was recorded in state")
	}
}
