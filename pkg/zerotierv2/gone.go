package zerotierv2

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-log/tflog"
	"github.com/zerotier/terraform-provider-zerotier/pkg/centralv2"
)

// Gone detection.
//
// Central V2 returns the same 403 for a deleted object, for an ID that never
// existed and for an object the API key cannot access (F1). So a 403 alone
// does not prove a delete. On a 403, readGone asks Central if the key can
// create children in the object's container (F14). A key that can create
// children can read and delete every child (F16). So if the answer is
// "allowed", the 403 means that the object does not exist.

// ancestorsKey is the private state key for the ancestors of an object.
const ancestorsKey = "ancestors"

// ancestors are the IDs of the containers above a network or a member, which
// the resource schema does not hold. Private state keeps them.
type ancestors struct {
	GroupID string `json:"group_id,omitempty"`
	OrgID   string `json:"org_id,omitempty"`
}

// privateState is the part of the framework's private state that the
// requests and responses share.
type privateState interface {
	GetKey(context.Context, string) ([]byte, diag.Diagnostics)
	SetKey(context.Context, string, []byte) diag.Diagnostics
}

// loadAncestors reads the ancestors from private state. It returns the zero
// value when they are missing or cannot be read.
func loadAncestors(ctx context.Context, p privateState) ancestors {
	var a ancestors
	raw, diags := p.GetKey(ctx, ancestorsKey)
	if diags.HasError() || len(raw) == 0 || json.Unmarshal(raw, &a) != nil {
		return ancestors{}
	}
	return a
}

// saveAncestors writes the ancestors to private state.
func saveAncestors(ctx context.Context, p privateState, a ancestors) diag.Diagnostics {
	raw, err := json.Marshal(a)
	if err != nil {
		var diags diag.Diagnostics
		diags.AddError("Unable to save ancestor IDs", err.Error())
		return diags
	}
	return p.SetKey(ctx, ancestorsKey, raw)
}

// lookupAncestors reads the IDs above an object. Give the network ID for a
// member, or the group ID when it is known. It GETs the network only when
// groupID is empty, then the group for the org ID. It returns what it could
// read and never fails: a missing ID only leaves out one check later.
func (r *baseResource) lookupAncestors(ctx context.Context, networkID, groupID string) ancestors {
	a := ancestors{GroupID: groupID}
	if a.GroupID == "" {
		if networkID == "" {
			return a
		}
		res, err := r.client.GetNetworkWithResponse(ctx, networkID)
		network, err := check(err, deref(res).JSON200, deref(res).HTTPResponse, deref(res).Body)
		if err != nil {
			tflog.Debug(ctx, "Unable to look up the network group of a network", map[string]any{"network_id": networkID, "error": err.Error()})
			return a
		}
		a.GroupID = network.NetworkGroupId
		if a.GroupID == "" {
			return a
		}
	}

	res, err := r.client.GetNetworkGroupWithResponse(ctx, a.GroupID)
	group, err := check(err, deref(res).JSON200, deref(res).HTTPResponse, deref(res).Body)
	if err != nil {
		tflog.Debug(ctx, "Unable to look up the org of a network group", map[string]any{"network_group_id": a.GroupID, "error": err.Error()})
		return a
	}
	a.OrgID = group.OrgId
	return a
}

// backfillAncestors saves the ancestors when private state does not have all
// of them. It is for a Read that found the object.
func (r *baseResource) backfillAncestors(ctx context.Context, p privateState, networkID, groupID string) diag.Diagnostics {
	have := loadAncestors(ctx, p)
	if have.GroupID != "" && have.OrgID != "" {
		return nil
	}
	if groupID == "" {
		groupID = have.GroupID
	}
	got := r.lookupAncestors(ctx, networkID, groupID)
	if got.OrgID == "" {
		got.OrgID = have.OrgID
	}
	return saveAncestors(ctx, p, got)
}

// container is a parent object and the permission to create children in it.
type container struct {
	Type       centralv2.CheckPermissionRequestResourceType
	ID         string
	Permission string
}

// groupContainer is a network group, for its networks.
func groupContainer(id string) container {
	return container{Type: centralv2.CheckPermissionRequestResourceTypeNetworkGroup, ID: id, Permission: "createNetwork"}
}

// orgContainer is an org, for its network groups.
func orgContainer(id string) container {
	return container{Type: centralv2.CheckPermissionRequestResourceTypeOrg, ID: id, Permission: "createNetworkGroup"}
}

// accountsContainer is an org, for its service accounts.
func accountsContainer(orgID string) container {
	return container{Type: centralv2.CheckPermissionRequestResourceTypeOrg, ID: orgID, Permission: "createServiceAccount"}
}

// canCreateIn asks Central, in one call, if the key can create children in
// any of the containers. It skips a container with an empty ID, and it makes
// no call when none is left.
func (r *baseResource) canCreateIn(ctx context.Context, cs []container) (bool, error) {
	var body []centralv2.CheckPermissionRequest
	for _, c := range cs {
		if c.ID != "" {
			body = append(body, centralv2.CheckPermissionRequest{ResourceId: c.ID, ResourceType: c.Type, Permission: c.Permission})
		}
	}
	if len(body) == 0 {
		return false, nil
	}

	res, err := r.client.CheckPermissionsWithResponse(ctx, body)
	results, err := check(err, deref(res).JSON200, deref(res).HTTPResponse, deref(res).Body)
	if err != nil {
		return false, err
	}
	for _, p := range *results {
		if p.Allowed && asked(body, p) {
			return true, nil
		}
	}
	return false, nil
}

// asked reports whether p answers one of the checks in body.
func asked(body []centralv2.CheckPermissionRequest, p centralv2.CheckPermissionResponse) bool {
	for _, b := range body {
		if b.ResourceId == p.ResourceId && string(b.ResourceType) == string(p.ResourceType) && b.Permission == p.Permission {
			return true
		}
	}
	return false
}

// notSureDetail explains why the provider keeps an object that returned 403.
const notSureDetail = `Central V2 returned 403 for this object, and the API key cannot create objects in its parent. ` +
	`Either the object was deleted, or the key lost access to it. ` +
	`If it was deleted, remove it from state with "terraform state rm <address>".`

// readGone handles a Read error that can mean "the object is gone". It
// returns false when err says nothing about that, and the caller reports err.
//
//   - errGone: a warning, and the object leaves the state.
//   - errForbidden: the probe on cs. "Allowed" means gone, as above.
//     Otherwise the state stays and Read fails, so that plan and apply stop.
func (r *baseResource) readGone(ctx context.Context, err error, kind, id string, cs []container, resp *resource.ReadResponse) bool {
	switch classify(err) {
	case errGone:
		removeGone(ctx, kind, id, fmt.Sprintf("Central V2 answered %q when reading it.", err), resp)
		return true
	case errForbidden:
		allowed, probeErr := r.canCreateIn(ctx, cs)
		if allowed {
			removeGone(ctx, kind, id, "Central V2 returned 403 when reading it, and the API key can create objects in its parent. So the object no longer exists.", resp)
			return true
		}
		addNotSure(&resp.Diagnostics, kind, id, probeErr)
		return true
	}
	return false
}

// removeGone drops an object that was deleted outside Terraform from state.
func removeGone(ctx context.Context, kind, id, reason string, resp *resource.ReadResponse) {
	resp.Diagnostics.AddWarning(
		fmt.Sprintf("%s %s no longer found", kind, id),
		reason+" It was deleted outside Terraform, and Terraform will plan to create it again.",
	)
	resp.State.RemoveResource(ctx)
}

// addNotSure reports a 403 that the permission check cannot explain. The
// state is not changed.
func addNotSure(diags *diag.Diagnostics, kind, id string, probeErr error) {
	detail := notSureDetail
	if probeErr != nil {
		detail += "\n\nThe check failed: " + probeErr.Error()
	}
	addNotSureDetail(diags, kind, id, detail)
}

// addNotSureDetail reports a 403 that the provider cannot explain, with a
// detail for the check that ran. The state is not changed.
func addNotSureDetail(diags *diag.Diagnostics, kind, id, detail string) {
	diags.AddError(fmt.Sprintf("Unable to confirm that %s %s was deleted", kind, id), detail)
}

// orgFromServiceAccountID returns the org ID in a service account ID,
// `<slug>@org-<org id>.ztsa`, or "" if the ID does not have that form.
func orgFromServiceAccountID(id string) string {
	_, rest, ok := strings.Cut(id, "@org-")
	if !ok {
		return ""
	}
	org, ok := strings.CutSuffix(rest, ".ztsa")
	if !ok {
		return ""
	}
	return org
}
