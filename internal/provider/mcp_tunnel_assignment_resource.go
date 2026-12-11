// SPDX-License-Identifier: MPL-2.0

package provider

import (
	"context"
	"fmt"
	"net/url"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/identityschema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/obot-platform/terraform-provider-obot/internal/client"
)

var (
	_ resource.Resource                = &mcpTunnelAssignmentResource{}
	_ resource.ResourceWithConfigure   = &mcpTunnelAssignmentResource{}
	_ resource.ResourceWithIdentity    = &mcpTunnelAssignmentResource{}
	_ resource.ResourceWithImportState = &mcpTunnelAssignmentResource{}
	_ resource.ResourceWithModifyPlan  = &mcpTunnelAssignmentResource{}
)

type mcpTunnelAssignmentResource struct {
	client *client.Client
}

type tunnelAssignmentModel struct {
	ID            types.String `tfsdk:"id"`
	CatalogID     types.String `tfsdk:"catalog_id"`
	SourceURL     types.String `tfsdk:"source_url"`
	EntryKey      types.String `tfsdk:"entry_key"`
	ExpectedURL   types.String `tfsdk:"expected_url"`
	TunnelID      types.String `tfsdk:"tunnel_id"`
	CurrentURL    types.String `tfsdk:"current_url"`
	Valid         types.Bool   `tfsdk:"valid"`
	InvalidReason types.String `tfsdk:"invalid_reason"`
}

type tunnelAssignmentIdentity struct {
	CatalogID types.String `tfsdk:"catalog_id"`
	SourceURL types.String `tfsdk:"source_url"`
	EntryKey  types.String `tfsdk:"entry_key"`
}

func newMCPTunnelAssignmentResource() resource.Resource {
	return &mcpTunnelAssignmentResource{}
}

func (*mcpTunnelAssignmentResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_mcp_tunnel_assignment"
}

func (*mcpTunnelAssignmentResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	identityAttribute := func(description string, validators ...validator.String) schema.StringAttribute {
		return schema.StringAttribute{
			Required:            true,
			MarkdownDescription: description,
			Validators:          validators,
			PlanModifiers:       []planmodifier.String{stringplanmodifier.RequiresReplace()},
		}
	}
	resp.Schema = schema.Schema{
		MarkdownDescription: "Assigns an existing tunnel to an eligible Git-synced MCP catalog entry. Requires an Obot Admin or Owner and an Obot server with the tunnel assignment API. " +
			"Destroy clears the assignment while preserving the catalog entry and tunnel. Refresh or upgrade affected vMCP snapshots before retiring a tunnel.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "Composite identifier in the form `catalog_id|entry_key|source_url`.",
			},
			"catalog_id": identityAttribute("Obot catalog identifier, usually `default`.",
				stringvalidator.RegexMatches(client.ObjectIDPattern, "must be an Obot catalog ID")),
			"source_url": identityAttribute("Exact configured HTTPS catalog source URL, without userinfo or a query string. Use `obot_mcp_catalog_source.<name>.id` for a managed source and a separate Git credential for private sources.",
				catalogSourceURL{}, assignmentSourceQueryValidator),
			"entry_key": identityAttribute("Explicit `entryKey` from the Git manifest. A display-name change does not change this key.",
				assignmentStringValidator{description: "must be a DNS-style Git catalog entry key", valid: client.ValidCatalogEntryKey}),
			"expected_url": schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "Literal HTTP or HTTPS fixed URL approved for this entry, without userinfo, query, or fragment. It must exactly match Git and be covered by the tunnel allowlist.",
				Validators: []validator.String{
					assignmentStringValidator{description: "must be a literal HTTP or HTTPS URL without userinfo, query, or fragment", valid: client.ValidAssignmentURL},
				},
			},
			"tunnel_id": schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "ID of the existing `obot_mcp_tunnel` to assign.",
				Validators:          []validator.String{tunnelID()},
			},
			"current_url": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "Current Git fixed URL for diagnostics, with userinfo, query, and fragment omitted.",
			},
			"valid": schema.BoolAttribute{
				Computed:            true,
				MarkdownDescription: "Whether the saved assignment is valid for the current Git entry and tunnel policy. This does not indicate vMCP adoption or tunnel connectivity.",
			},
			"invalid_reason": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "Reason Obot considers the saved assignment invalid, or null when valid.",
			},
		},
	}
}

type assignmentStringValidator struct {
	description string
	valid       func(string) bool
}

func (v assignmentStringValidator) Description(context.Context) string         { return v.description }
func (v assignmentStringValidator) MarkdownDescription(context.Context) string { return v.description }
func (v assignmentStringValidator) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	v.validate(req.ConfigValue, req.Path, &resp.Diagnostics)
}

func (v assignmentStringValidator) validate(value types.String, attribute path.Path, diagnostics *diag.Diagnostics) {
	if !value.IsUnknown() && !value.IsNull() && !v.valid(value.ValueString()) {
		diagnostics.AddAttributeError(attribute, "Invalid Tunnel Assignment Attribute", v.description)
	}
}

// The exact source URL is stored in state and identity. Query values may contain credentials.
var assignmentSourceQueryValidator = assignmentStringValidator{
	description: "The catalog source URL must not contain a query string. Use a separate Git credential for a private Git source.",
	valid: func(raw string) bool {
		u, err := url.Parse(raw)
		return err != nil || (u.RawQuery == "" && !u.ForceQuery)
	},
}

func (*mcpTunnelAssignmentResource) IdentitySchema(_ context.Context, _ resource.IdentitySchemaRequest, resp *resource.IdentitySchemaResponse) {
	resp.IdentitySchema = identityschema.Schema{Attributes: map[string]identityschema.Attribute{
		"catalog_id": identityschema.StringAttribute{RequiredForImport: true, Description: "The Obot catalog ID."},
		"source_url": identityschema.StringAttribute{RequiredForImport: true, Description: "The exact configured source URL."},
		"entry_key":  identityschema.StringAttribute{RequiredForImport: true, Description: "The Git entry key."},
	}}
}

func (r *mcpTunnelAssignmentResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	conn, ok := req.ProviderData.(*client.Client)
	if !ok {
		resp.Diagnostics.AddError("Unexpected Resource Configure Type", fmt.Sprintf("Expected an Obot API client, got %T.", req.ProviderData))
		return
	}
	r.client = conn
}

func (m tunnelAssignmentModel) key() client.TunnelAssignmentKey {
	return client.TunnelAssignmentKey{
		CatalogID: m.CatalogID.ValueString(),
		SourceURL: m.SourceURL.ValueString(),
		EntryKey:  m.EntryKey.ValueString(),
	}
}

func (m tunnelAssignmentModel) id() types.String {
	key := m.key()
	if key.CatalogID == "" || key.SourceURL == "" || key.EntryKey == "" {
		return types.StringUnknown()
	}
	return types.StringValue(key.CatalogID + "|" + key.EntryKey + "|" + key.SourceURL)
}

func (m tunnelAssignmentModel) input() client.TunnelAssignmentInput {
	return client.TunnelAssignmentInput{
		TunnelID:    m.TunnelID.ValueString(),
		ExpectedURL: m.ExpectedURL.ValueString(),
	}
}

func (*mcpTunnelAssignmentResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	var plan tunnelAssignmentModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	assignmentSourceQueryValidator.validate(plan.SourceURL, path.Root("source_url"), &resp.Diagnostics)
	if !resp.Diagnostics.HasError() {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("id"), plan.id())...)
	}
}

func (m tunnelAssignmentModel) identity() tunnelAssignmentIdentity {
	return tunnelAssignmentIdentity{CatalogID: m.CatalogID, SourceURL: m.SourceURL, EntryKey: m.EntryKey}
}

func setTunnelAssignmentIdentity(ctx context.Context, identity *tfsdk.ResourceIdentity, model tunnelAssignmentModel, diagnostics *diag.Diagnostics) {
	if identity != nil {
		diagnostics.Append(identity.Set(ctx, model.identity())...)
	}
}

func (m *tunnelAssignmentModel) setAssignment(result *client.TunnelAssignment) {
	m.ID = m.id()
	m.TunnelID = types.StringValue(result.TunnelID)
	m.ExpectedURL = types.StringValue(result.ExpectedURL)
	m.CurrentURL = stringOrNull(result.CurrentURL)
	m.Valid = types.BoolValue(result.Valid)
	m.InvalidReason = stringOrNull(result.Reason)
}

func (r *mcpTunnelAssignmentResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan tunnelAssignmentModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	assignmentSourceQueryValidator.validate(plan.SourceURL, path.Root("source_url"), &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	if _, err := r.client.GetTunnelAssignment(ctx, plan.key()); err == nil {
		resp.Diagnostics.AddError("MCP Tunnel Assignment Already Exists", "Import the saved assignment before managing it with Terraform.")
		return
	} else if !client.IsNotFound(err) {
		resp.Diagnostics.AddError("Error Checking MCP Tunnel Assignment", err.Error())
		return
	}
	r.write(ctx, plan, true, &resp.State, resp.Identity, &resp.Diagnostics)
}

func (r *mcpTunnelAssignmentResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state tunnelAssignmentModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	assignment, err := r.client.GetTunnelAssignment(ctx, state.key())
	if client.IsNotFound(err) {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		resp.Diagnostics.AddError("Error Reading MCP Tunnel Assignment", err.Error())
		return
	}
	state.setAssignment(assignment)
	// Omit unsupported values from state so Terraform can plan a correction without recording raw credentials.
	if !client.ValidTunnelID(assignment.TunnelID) {
		state.TunnelID = types.StringNull()
	}
	if !client.ValidAssignmentURL(assignment.ExpectedURL) {
		state.ExpectedURL = types.StringNull()
	}
	if state.TunnelID.IsNull() || state.ExpectedURL.IsNull() {
		state.Valid = types.BoolValue(false)
		state.InvalidReason = types.StringValue("The saved tunnel ID or approved URL is unsupported by this provider.")
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
	setTunnelAssignmentIdentity(ctx, resp.Identity, state, &resp.Diagnostics)
	if !state.Valid.ValueBool() {
		resp.Diagnostics.AddAttributeWarning(path.Root("expected_url"), "MCP Tunnel Assignment Is Invalid",
			strings.TrimSpace("Review the Git entry's current fixed URL and tunnel allowlist. A changed destination needs explicit approval in expected_url. "+state.InvalidReason.ValueString()))
	}
}

func (r *mcpTunnelAssignmentResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan tunnelAssignmentModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	assignmentSourceQueryValidator.validate(plan.SourceURL, path.Root("source_url"), &resp.Diagnostics)
	if !resp.Diagnostics.HasError() {
		r.write(ctx, plan, false, &resp.State, resp.Identity, &resp.Diagnostics)
	}
}

func (r *mcpTunnelAssignmentResource) write(ctx context.Context, plan tunnelAssignmentModel, creating bool, state *tfsdk.State, identity *tfsdk.ResourceIdentity, diagnostics *diag.Diagnostics) {
	assignment, err := r.client.PutTunnelAssignment(ctx, plan.key(), plan.input())
	if err != nil {
		diagnostics.AddError("Error Saving MCP Tunnel Assignment", err.Error())
		// Terraform needs the confirmed assignment's identity to clean up a failed Create.
		if !creating || assignment == nil {
			return
		}
	}
	plan.setAssignment(assignment)
	diagnostics.Append(state.Set(ctx, &plan)...)
	setTunnelAssignmentIdentity(ctx, identity, plan, diagnostics)
}

func (r *mcpTunnelAssignmentResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state tunnelAssignmentModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if !resp.Diagnostics.HasError() {
		if err := r.client.DeleteTunnelAssignment(ctx, state.key()); err != nil {
			resp.Diagnostics.AddError("Error Clearing MCP Tunnel Assignment", err.Error())
		}
	}
}

func (*mcpTunnelAssignmentResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	var identity tunnelAssignmentIdentity
	if req.ID != "" {
		parts := strings.SplitN(req.ID, "|", 3)
		if len(parts) == 3 {
			identity = tunnelAssignmentIdentity{
				CatalogID: types.StringValue(parts[0]),
				EntryKey:  types.StringValue(parts[1]),
				SourceURL: types.StringValue(parts[2]),
			}
		}
	} else if resp.Identity != nil {
		resp.Diagnostics.Append(resp.Identity.Get(ctx, &identity)...)
	}
	if resp.Diagnostics.HasError() {
		return
	}
	if identity.SourceURL.ValueString() == legacyCatalogSource {
		resp.Diagnostics.AddError("Legacy Catalog Source", "Obot replaces this URL at startup. Import the assignment using the exact source URL currently listed in Obot.")
		return
	}
	if !client.ValidObjectID(identity.CatalogID.ValueString()) || !client.ValidCatalogEntryKey(identity.EntryKey.ValueString()) || !validCatalogSourceURL(identity.SourceURL.ValueString()) {
		resp.Diagnostics.AddError("Invalid MCP Tunnel Assignment Import ID", "Use catalog_id|entry_key|source_url, or import by those three identity attributes.")
		return
	}
	assignmentSourceQueryValidator.validate(identity.SourceURL, path.Root("source_url"), &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}

	state := tunnelAssignmentModel{CatalogID: identity.CatalogID, SourceURL: identity.SourceURL, EntryKey: identity.EntryKey}
	state.ID = state.id()
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
	setTunnelAssignmentIdentity(ctx, resp.Identity, state, &resp.Diagnostics)
}
