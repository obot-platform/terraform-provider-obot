// SPDX-License-Identifier: MPL-2.0

package provider

import (
	"encoding/json"
	"net/http"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/obot-platform/terraform-provider-obot/internal/client"
)

func TestTunnelAssignmentResourceLifecycle(t *testing.T) {
	const (
		source = "https://github.example/catalog/tree/main/entries?ref=example&subdir=mcp"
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
		t.Fatal("create accepted an existing tunnel assignment")
	}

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
