package zerotierv2

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/zerotier/terraform-provider-zerotier/pkg/centralv2"
)

var (
	_ resource.ResourceWithConfigure   = &networkGroupResource{}
	_ resource.ResourceWithImportState = &networkGroupResource{}
)

var _ resource.ResourceWithModifyPlan = &networkGroupResource{}

type networkGroupResource struct {
	baseResource
}

type networkGroupModel struct {
	ID          types.String `tfsdk:"id"`
	OrgID       types.String `tfsdk:"org_id"`
	Name        types.String `tfsdk:"name"`
	Description types.String `tfsdk:"description"`
}

func newNetworkGroupResource() resource.Resource {
	return &networkGroupResource{}
}

func (r *networkGroupResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_v2_network_group"
}

func (r *networkGroupResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "A Central V2 network group: a collection of networks within an organization. " +
			"Deleting a network group also deletes every network in it.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:      true,
				Description:   "Network group ID.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"org_id": schema.StringAttribute{
				Required:      true,
				Description:   "ID of the organization the network group belongs to.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"name": schema.StringAttribute{
				Required:    true,
				Description: "Name of the network group (3 to 255 characters).",
				Validators:  []validator.String{stringvalidator.LengthBetween(3, 255)},
			},
			"description": schema.StringAttribute{
				Optional:    true,
				Computed:    true,
				Default:     stringdefault.StaticString(""),
				Description: "Description of the network group (up to 1024 characters).",
				Validators:  []validator.String{stringvalidator.LengthAtMost(1024)},
			},
		},
	}
}

func (r *networkGroupResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan networkGroupModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	api := r.api(&resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}

	group, err := r.create(ctx, api, plan)
	if err != nil {
		resp.Diagnostics.AddError("Unable to create network group", err.Error())
		return
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, networkGroupToModel(group))...)
}

// create sends the create request. The request keeps going when ctx is
// cancelled, so that Terraform can save the ID (see createContext).
func (r *networkGroupResource) create(ctx context.Context, api *centralv2.ClientWithResponses, plan networkGroupModel) (*centralv2.NetworkGroup, error) {
	ctx, cancel := createContext(ctx)
	defer cancel()
	res, err := api.CreateNetworkGroupWithResponse(ctx, plan.OrgID.ValueString(), centralv2.CreateNetworkGroupRequest{
		Name:        plan.Name.ValueString(),
		Description: ptr(plan.Description.ValueString()),
	})
	return check(err, deref(res).JSON200, deref(res).HTTPResponse, deref(res).Body)
}

func (r *networkGroupResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	if r.skipRefresh(resp) {
		return
	}
	var state networkGroupModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	api := r.api(&resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}

	res, err := api.GetNetworkGroupWithResponse(ctx, state.ID.ValueString())
	group, err := check(err, deref(res).JSON200, deref(res).HTTPResponse, deref(res).Body)
	if err != nil {
		if r.readGone(ctx, err, "Network group", state.ID.ValueString(), getGroup(api, state.ID.ValueString()), []container{orgContainer(state.OrgID.ValueString())}, resp) {
			return
		}
		resp.Diagnostics.AddError("Unable to read network group", err.Error())
		return
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, networkGroupToModel(group))...)
}

func (r *networkGroupResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state networkGroupModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	api := r.api(&resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}

	res, err := api.UpdateNetworkGroupWithResponse(ctx, state.ID.ValueString(), centralv2.UpdateNetworkGroupRequest{
		Name:        ptr(plan.Name.ValueString()),
		Description: ptr(plan.Description.ValueString()),
	})
	group, err := check(err, deref(res).JSON200, deref(res).HTTPResponse, deref(res).Body)
	if err != nil {
		resp.Diagnostics.AddError("Unable to update network group", err.Error())
		return
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, networkGroupToModel(group))...)
}

func (r *networkGroupResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state networkGroupModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	api := r.api(&resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}

	id := state.ID.ValueString()
	res, err := api.DeleteNetworkGroupWithResponse(ctx, id)
	cs := []container{orgContainer(state.OrgID.ValueString())}
	if err := r.deleteGone(ctx, checkNoBody(err, deref(res).HTTPResponse, deref(res).Body), getGroup(api, id), cs); err != nil {
		addDeleteError(&resp.Diagnostics, "Unable to delete network group", "Network group", id, err)
	}
}

func (r *networkGroupResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if !validateImportID("network group", req.ID, groupIDPattern, groupIDForm, &resp.Diagnostics) {
		return
	}
	resource.ImportStatePassthroughID(ctx, path.Root("id"), req, resp)
}

// getGroup returns a function that reads the group again. Gone detection
// uses it.
func getGroup(api *centralv2.ClientWithResponses, id string) func(context.Context) error {
	return func(ctx context.Context) error {
		res, err := api.GetNetworkGroupWithResponse(ctx, id)
		_, err = check(err, deref(res).JSON200, deref(res).HTTPResponse, deref(res).Body)
		return err
	}
}

func networkGroupToModel(g *centralv2.NetworkGroup) networkGroupModel {
	return networkGroupModel{
		ID:          types.StringValue(g.Id),
		OrgID:       types.StringValue(g.OrgId),
		Name:        types.StringValue(g.Name),
		Description: types.StringValue(g.Description),
	}
}
