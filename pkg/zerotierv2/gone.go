package zerotierv2

import (
	"context"
	"encoding/json"
	"errors"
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
// existed and for an object the API key cannot access. So a 403 alone does
// not prove a delete. A JSON 404 does not either: a gateway sends one for an
// unknown route. On a 403 or a JSON 404, readGone asks Central if the key can
// create children in the object's container (POST user/check-permissions).
// In the Central permission policy, a key that can create children can read
// and delete every child. So if the answer is "allowed" and a second read is
// again forbidden, the object does not exist. Delete uses the same check in
// deleteGone, after a GET of the object.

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

// notSureDetail explains why the provider keeps an object that returned 403
// or 404. It also shows when no parent ID is known and when the check failed.
const notSureDetail = `Central V2 returned 403 or 404 for this object, ` +
	`and the provider could not confirm that the API key can create objects in its parent. ` +
	`Either the object was deleted, or the key lost access to it. ` +
	`If it was deleted, remove it from state with "terraform state rm <address>".`

// foundAgainDetail explains why the provider keeps an object that a second
// read found after the permission check said "allowed".
const foundAgainDetail = `Central V2 returned 403 or 404 for this object, but a second read found it. ` +
	`The access of the API key changed during the check. The state did not change. Run the command again.`

// readGone handles a Read error that can mean "the object is gone". It
// returns false when err says nothing about that, and the caller reports err.
// get reads the object again.
//
//   - errGone: a warning, and the object leaves the state.
//   - errForbidden: the probe on cs. "Allowed" and a second forbidden read
//     mean gone, as above. Otherwise the state stays and Read fails, so that
//     plan and apply stop.
func (r *baseResource) readGone(ctx context.Context, err error, kind, id string, get func(context.Context) error, cs []container, resp *resource.ReadResponse) bool {
	switch classify(err) {
	case errGone:
		removeGone(ctx, kind, id, fmt.Sprintf("Central V2 answered %q when reading it.", err), resp)
		return true
	case errForbidden:
		allowed, probeErr := r.canCreateIn(ctx, cs)
		if !allowed {
			addNotSure(&resp.Diagnostics, kind, id, probeErr)
			return true
		}
		reason := fmt.Sprintf("Central V2 returned %d when reading it, and the API key can create objects in its parent. "+
			"So the object no longer exists.", statusOf(err))
		removeConfirmed(ctx, kind, id, reason, get, resp)
		return true
	}
	return false
}

// errFoundAgain: the second read in confirmGone found the object.
var errFoundAgain = errors.New("a second read found the object")

// confirmGone reads the object a second time. An admin can give the key its
// role between the first read and the permission check. The check then says
// "allowed", but the object exists. confirmGone returns nil when the second
// read is forbidden or gone again, errFoundAgain when it finds the object,
// and else the error of the read.
func confirmGone(ctx context.Context, get func(context.Context) error) error {
	err := get(ctx)
	if err == nil {
		return errFoundAgain
	}
	if c := classify(err); c == errForbidden || c == errGone {
		return nil
	}
	return err
}

// removeConfirmed removes the object from state when confirmGone proves that
// it is gone. Otherwise it reports why the state stays.
func removeConfirmed(ctx context.Context, kind, id, reason string, get func(context.Context) error, resp *resource.ReadResponse) {
	switch err := confirmGone(ctx, get); {
	case err == nil:
		removeGone(ctx, kind, id, reason, resp)
	case errors.Is(err, errFoundAgain):
		addNotSureDetail(&resp.Diagnostics, kind, id, foundAgainDetail)
	default:
		addNotSureDetail(&resp.Diagnostics, kind, id,
			"The provider read the object again to confirm the delete, and the read failed: "+err.Error())
	}
}

// removeGone drops an object that was deleted outside Terraform from state.
func removeGone(ctx context.Context, kind, id, reason string, resp *resource.ReadResponse) {
	resp.Diagnostics.AddWarning(
		fmt.Sprintf("%s %s no longer found", kind, id),
		reason+" It was deleted outside Terraform, and Terraform will plan to create it again.",
	)
	resp.State.RemoveResource(ctx)
}

// addNotSure reports a 403 or 404 that the permission check cannot explain.
// The state is not changed.
func addNotSure(diags *diag.Diagnostics, kind, id string, probeErr error) {
	addNotSureDetail(diags, kind, id, (&notSureError{probeErr: probeErr}).Error())
}

// addNotSureDetail reports a 403 or 404 that the provider cannot explain,
// with a detail for the check that ran. The state is not changed.
func addNotSureDetail(diags *diag.Diagnostics, kind, id, detail string) {
	diags.AddError(fmt.Sprintf("Unable to confirm that %s %s was deleted", kind, id), detail)
}

// cannotDeleteError: the DELETE returned status (403 or 404), but a GET
// still found the object.
func cannotDeleteError(status int) error {
	return fmt.Errorf("the API key cannot delete this object (%d)", status)
}

// notSureError: the DELETE and the GET returned 403 or 404, and the
// permission check did not say "allowed". probeErr is the error of the
// check, if any.
type notSureError struct {
	probeErr error
}

func (e *notSureError) Error() string {
	if e.probeErr != nil {
		return notSureDetail + "\n\nThe check failed: " + e.probeErr.Error()
	}
	return notSureDetail
}

// deleteGone decides if a Delete is done. deleteErr is the error from the
// DELETE call. get reads the object again. It returns nil when the object
// is gone; otherwise the error to show.
//
// A read-only key gets 403 on DELETE while the object exists. So a 403 is
// not "gone" until a GET also fails. The GET is a normal request. Its retry
// covers the 500 that Central can send for some seconds after a delete.
// After the permission check says "allowed", confirmGone reads the object
// one more time.
func (r *baseResource) deleteGone(ctx context.Context, deleteErr error, get func(context.Context) error, cs []container) error {
	switch classify(deleteErr) {
	case errGone:
		return nil
	case errOther:
		return deleteErr
	}

	getErr := get(ctx)
	if getErr == nil {
		return cannotDeleteError(statusOf(deleteErr))
	}
	switch classify(getErr) {
	case errGone:
		return nil
	case errForbidden:
		allowed, probeErr := r.canCreateIn(ctx, cs)
		if !allowed {
			return &notSureError{probeErr: probeErr}
		}
		err := confirmGone(ctx, get)
		if errors.Is(err, errFoundAgain) {
			return cannotDeleteError(statusOf(deleteErr))
		}
		return err
	}
	return getErr
}

// addDeleteError reports an error from deleteGone. A "not sure" error gets
// the same text as in Read. The other errors get summary, and a detail that
// names the object. The state is not changed.
func addDeleteError(diags *diag.Diagnostics, summary, kind, id string, err error) {
	var ns *notSureError
	if errors.As(err, &ns) {
		addNotSure(diags, kind, id, ns.probeErr)
		return
	}
	diags.AddError(summary, fmt.Sprintf("%s %s: %s", kind, id, err))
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
