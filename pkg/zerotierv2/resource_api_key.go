package zerotierv2

import (
	"context"
	"fmt"
	"slices"
	"time"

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
	_ resource.ResourceWithConfigure   = &apiKeyResource{}
	_ resource.ResourceWithImportState = &apiKeyResource{}
)

var _ resource.ResourceWithModifyPlan = &apiKeyResource{}

type apiKeyResource struct {
	baseResource
}

type apiKeyModel struct {
	ID               types.String `tfsdk:"id"`
	ServiceAccountID types.String `tfsdk:"service_account_id"`
	Description      types.String `tfsdk:"description"`
	Expires          types.String `tfsdk:"expires"`
	Key              types.String `tfsdk:"key"`
	CreationTime     types.String `tfsdk:"creation_time"`
}

func newAPIKeyResource() resource.Resource {
	return &apiKeyResource{}
}

func (r *apiKeyResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_v2_api_key"
}

func (r *apiKeyResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "An API key for a Central V2 service account. Central returns the key only when it is created, " +
			"so it is kept in Terraform state; treat the state as secret. Change `expires` (or use `-replace`) to rotate it.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:      true,
				Description:   "API key ID.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"service_account_id": schema.StringAttribute{
				Required:      true,
				Description:   "ID of the service account the key authenticates as.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"description": schema.StringAttribute{
				Optional:    true,
				Computed:    true,
				Default:     stringdefault.StaticString(""),
				Description: "Description (up to 255 characters).",
				Validators:  []validator.String{stringvalidator.LengthAtMost(255)},
			},
			"expires": schema.StringAttribute{
				Required:      true,
				Description:   "When the key expires (RFC 3339, in the future, up to 6 fractional digits). A new instant creates a new key.",
				PlanModifiers: []planmodifier.String{sameInstant{}, stringplanmodifier.RequiresReplace()},
				Validators:    []validator.String{rfc3339Validator{}, maxFractionDigits{6}},
			},
			"key": schema.StringAttribute{
				Computed:      true,
				Sensitive:     true,
				Description:   "The API key. Only available for keys created by Terraform, not imported ones.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"creation_time": schema.StringAttribute{
				Computed:      true,
				Description:   "When the key was created (RFC 3339).",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
		},
	}
}

func (r *apiKeyResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan apiKeyModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	api := r.api(&resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}

	// Check the date here so that the error names the attribute.
	if _, err := time.Parse(time.RFC3339, plan.Expires.ValueString()); err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("expires"), "Invalid expires", err.Error())
		return
	}

	key, err := r.create(ctx, api, plan)
	if err != nil {
		resp.Diagnostics.AddError("Unable to create API key", err.Error())
		return
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, apiKeyModel{
		ID:               types.StringValue(key.Id),
		ServiceAccountID: types.StringValue(key.ServiceAccountId),
		Description:      types.StringValue(key.Description),
		Expires:          expiresValue(plan.Expires, key.Expires),
		Key:              types.StringValue(key.Key),
		CreationTime:     timeString(key.CreationTime),
	})...)
}

// create sends the create request. The request keeps going when ctx is
// cancelled, so that Terraform can save the ID (see createContext).
func (r *apiKeyResource) create(ctx context.Context, api *centralv2.ClientWithResponses, plan apiKeyModel) (*centralv2.NewApiKeyResponse, error) {
	expires, err := time.Parse(time.RFC3339, plan.Expires.ValueString())
	if err != nil {
		return nil, fmt.Errorf("invalid expires: %w", err)
	}
	ctx, cancel := createContext(ctx)
	defer cancel()
	res, err := api.CreateApiKeyWithResponse(ctx, plan.ServiceAccountID.ValueString(), centralv2.CreateApiKeyRequest{
		Description: ptr(plan.Description.ValueString()),
		Expires:     expires,
	})
	return check(err, deref(res).JSON200, deref(res).HTTPResponse, deref(res).Body)
}

func (r *apiKeyResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	if r.skipRefresh(resp) {
		return
	}
	var state apiKeyModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	api := r.api(&resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}

	res, err := api.GetApiKeyWithResponse(ctx, state.ID.ValueString())
	key, err := check(err, deref(res).JSON200, deref(res).HTTPResponse, deref(res).Body)
	if err != nil {
		if classify(err) == errForbidden {
			r.readForbidden(ctx, api, err, state, resp)
			return
		}
		if r.readGone(ctx, err, "API key", state.ID.ValueString(), getAPIKey(api, state.ID.ValueString()), nil, resp) {
			return
		}
		resp.Diagnostics.AddError("Unable to read API key", err.Error())
		return
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, apiKeyFromResponse(key, state))...)
}

// readForbidden handles a 403 or a JSON 404 for the key. The service account
// lists its keys, and a deleted key leaves the list. So a readable
// service account answers the question without a permission check. Before
// it removes the key, the provider reads the key again (see confirmGone).
func (r *apiKeyResource) readForbidden(ctx context.Context, api *centralv2.ClientWithResponses, keyErr error, state apiKeyModel, resp *resource.ReadResponse) {
	const kind = "API key"
	keyID := state.ID.ValueString()
	saID := state.ServiceAccountID.ValueString()
	if saID == "" {
		// An import knows only the key ID.
		addNotSureDetail(&resp.Diagnostics, kind, keyID, apiKeyNoAccountDetail)
		return
	}

	getKey := getAPIKey(api, keyID)
	res, err := api.GetServiceAccountWithResponse(ctx, saID)
	sa, err := check(err, deref(res).JSON200, deref(res).HTTPResponse, deref(res).Body)
	switch {
	case err == nil && sa.Id != saID:
		// The list of another account says nothing about this key.
		addNotSureDetail(&resp.Diagnostics, kind, keyID, fmt.Sprintf(apiKeyOtherAccountDetail, saID))
	case err == nil:
		if slices.ContainsFunc(sa.ApiKeys, func(k centralv2.ApiKeyResponse) bool { return k.Id == keyID }) {
			addNotSureDetail(&resp.Diagnostics, kind, keyID, apiKeyListedDetail)
			return
		}
		removeConfirmed(ctx, kind, keyID, fmt.Sprintf("Central V2 returned %d when reading it, and service account %s does not list it.", statusOf(keyErr), saID), getKey, resp)
	case classify(err) == errForbidden:
		r.readGone(ctx, keyErr, kind, keyID, getKey, []container{accountsContainer(orgFromServiceAccountID(saID))}, resp)
	case classify(err) == errGone:
		// Deleting a service account deletes its keys.
		removeConfirmed(ctx, kind, keyID, fmt.Sprintf("Central V2 returned %d when reading it, and its service account %s no longer exists.", statusOf(keyErr), saID), getKey, resp)
	default:
		addNotSureDetail(&resp.Diagnostics, kind, keyID, fmt.Sprintf(apiKeyAccountErrorDetail, saID, err))
	}
}

// Details for an API key that returned 403 or 404 when no permission check
// ran.
const (
	apiKeyNoAccountDetail = "Central V2 answered 403 or 404 for this API key, and the state has no service account ID to check against. " +
		"Run `terraform apply -refresh-only` with a key that can read it, or remove it with `terraform state rm`."
	apiKeyListedDetail = "Central V2 answered 403 or 404 for this API key, but its service account still lists the key. " +
		"The key in the provider configuration cannot read it."
	apiKeyAccountErrorDetail = "Central V2 answered 403 or 404 for this API key, and the provider could not read service account %s to check its key list: %s. " +
		"If the key was deleted, remove it from state with `terraform state rm`."
	apiKeyOtherAccountDetail = "Central V2 answered 403 or 404 for this API key. The read of service account %s returned another service account, " +
		"so its key list cannot show if the key was deleted. If the key was deleted, remove it from state with `terraform state rm`."
)

func (r *apiKeyResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state apiKeyModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	api := r.api(&resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}

	res, err := api.UpdateApiKeyWithResponse(ctx, state.ID.ValueString(), centralv2.UpdateApiKeyRequest{
		Description: ptr(plan.Description.ValueString()),
	})
	key, err := check(err, deref(res).JSON200, deref(res).HTTPResponse, deref(res).Body)
	if err != nil {
		resp.Diagnostics.AddError("Unable to update API key", err.Error())
		return
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, apiKeyFromResponse(key, state))...)
}

func (r *apiKeyResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state apiKeyModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	api := r.api(&resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}

	id := state.ID.ValueString()
	res, err := api.DeleteApiKeyWithResponse(ctx, id)
	cs := []container{accountsContainer(orgFromServiceAccountID(state.ServiceAccountID.ValueString()))}
	if err := r.deleteGone(ctx, checkNoBody(err, deref(res).HTTPResponse, deref(res).Body), getAPIKey(api, id), cs); err != nil {
		addDeleteError(&resp.Diagnostics, "Unable to delete API key", "API key", id, err)
	}
}

// getAPIKey returns a function that reads the API key again. Gone detection
// uses it.
func getAPIKey(api *centralv2.ClientWithResponses, id string) func(context.Context) error {
	return func(ctx context.Context) error {
		res, err := api.GetApiKeyWithResponse(ctx, id)
		_, err = check(err, deref(res).JSON200, deref(res).HTTPResponse, deref(res).Body)
		return err
	}
}

func (r *apiKeyResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if !validateImportID("API key", req.ID, groupIDPattern, groupIDForm, &resp.Diagnostics) {
		return
	}
	resource.ImportStatePassthroughID(ctx, path.Root("id"), req, resp)
}

// apiKeyFromResponse keeps the key from state: Central never returns it again.
func apiKeyFromResponse(key *centralv2.ApiKeyResponse, prior apiKeyModel) apiKeyModel {
	m := apiKeyModel{
		ID:               types.StringValue(key.Id),
		ServiceAccountID: types.StringValue(key.ServiceAccountId),
		Description:      types.StringValue(key.Description),
		Expires:          prior.Expires,
		Key:              prior.Key,
		CreationTime:     timeString(key.CreationTime),
	}
	if key.Expires != nil {
		m.Expires = expiresValue(prior.Expires, *key.Expires)
	}
	return m
}

// expiresValue keeps the configured spelling of expires when it denotes the
// same instant Central returned, so a timezone offset or precision difference
// does not show as a change.
func expiresValue(configured types.String, actual time.Time) types.String {
	if known(configured) {
		if t, err := time.Parse(time.RFC3339, configured.ValueString()); err == nil && t.Equal(actual) {
			return configured
		}
	}
	return types.StringValue(actual.UTC().Format(time.RFC3339Nano))
}

type rfc3339Validator struct{}

func (rfc3339Validator) Description(context.Context) string {
	return "value must be an RFC 3339 timestamp"
}

func (v rfc3339Validator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (rfc3339Validator) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if !known(req.ConfigValue) {
		return
	}
	if _, err := time.Parse(time.RFC3339, req.ConfigValue.ValueString()); err != nil {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid timestamp",
			fmt.Sprintf("%q is not an RFC 3339 timestamp, for example 2027-01-01T00:00:00Z.", req.ConfigValue.ValueString()))
	}
}
