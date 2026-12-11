# terraform-provider-zerotier CHANGELOG

## Unreleased
- Adding Central V2 resources: zerotier_v2_network_group, zerotier_v2_network, zerotier_v2_member, zerotier_v2_service_account, zerotier_v2_api_key
- Adding provider settings zerotier_central_v2_url and zerotier_central_v2_api_key (ZEROTIER_CENTRAL_V2_URL, ZEROTIER_CENTRAL_V2_API_KEY)
- zerotier_central_token is now optional; only the Central V1 resources need it
- The Central V2 resources use the Terraform plugin framework, served alongside the existing resources with terraform-plugin-mux (still plugin protocol 5)
- When a V2 API key is set, the provider checks the Central V2 URL and the key at startup
- The provider removes a V2 resource from state only with proof of its deletion
- Without proof, a V2 read that gets a 403 stops with "Unable to confirm that ... was deleted"
- A V2 destroy fails when the API key cannot delete the object
- Each V2 request has a 60-second limit and up to 30 seconds of retries for 429, 500, 502, 503, 504 and connection errors, except creates
- V2 member changes on one network run one at a time
- The provider checks the result of each V2 member status change
- A missing V1 token or V2 API key is an error at plan time
- The provider validates V2 network settings, name and description lengths, slugs, expires values and import IDs before any request to Central
- The provider logs each Central V2 request at debug level with its method, path, status, duration and attempt, without headers or bodies

## v1.6.0
- Adding support for sso_exempt to zerotier_member

## v1.5.3
- Updating go deps

## v1.5.2
- data_source_members fixes

## v1.5.1
- Fixing up tests

## v1.5.0
- Network members datasource

## v1.4.2
- Signing with correct GPG key

## v1.4.1
- fixing 6plane / rfc4193 address flipping #38
- Update terraform-plugin-docs + generated files + dependencies #39

## v1.4.0
- Add rfc4193 and sixplane to member.go
- Return human-readable error on malformed member id #35
- Thanks Andrew Sichevoi!

## v1.3.1
- Fix for managing DNS setting (#23)
- Fix for avoid unnecessary diffs of members (#33)
- Documentation fixes (#31) (#26)

## v1.3.0
- Allow importing zerotier_member resources

## v1.2.0
- Support importing network resources

## v1.1.0
- Support tags in member definition
- Support zerotier_central_url
- Fix version tagging in user_agent

## v1.0.2
- BUGFIX: Networks are now private by default

## v1.0.1
- Updating deps

## v1.0.0

Initial Stable Release!
This project will follow semantic versioning as described at https://semver.org/

- Changes from v0.1.62...
- CIDR has been removed in favor of start/end ranges, as that is what
  the API actually uses.
- If you would like to describe subnets with CIDR, please see the
  module at https://registry.terraform.io/modules/zerotier/network/zerotier/latest
- Removed MTU, as you cannot actually set it.
- Both assign_ipv4 and assign_ipv6 have been changed to sets instead
  of maps, This allows them to be presented as blocks (useful for
  dynamic configurations).  
- Adding zerotier_token resource
