package zerotier

import (
	"context"

	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
)

// requireV1Token reports a missing V1 token at plan time. The token is
// optional in the provider schema, so the schema cannot check it. The SDK
// does not run CustomizeDiff for a destroy, so a destroy never fails here.
func requireV1Token(_ context.Context, _ *schema.ResourceDiff, meta interface{}) error {
	_, err := v1Client(meta)
	return err
}
