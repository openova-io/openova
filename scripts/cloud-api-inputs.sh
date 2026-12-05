# cloud-api-inputs.sh - the cloud API of the installation that a deployment's variables document
# (its tofu.auto.tfvars.json) belongs to, read the way the cloud's OpenTofu module reads it: the API
# domain (key cloud_api_domain) and the cloud region (regions[0].cloud_region; every region of the
# document names the same one). The engine writes both from the installation document. Each service
# of the cloud answers at <service>.<region>.<domain>.
#
# There is no default and no other source. A document that gives no domain or no region, or one
# that is not a DNS name, is refused with one sentence that names the value.
#
# Sourced (not run) by scripts/prov-preflight.sh, scripts/region-kill-drill.sh and
# scripts/reclaim-obs-orphans.sh; scripts/tests/test-cloud-api-inputs.sh tests it. Needs jq.
#
# cloud_api_inputs <document>: returns 0 and sets CLOUD_API_DOMAIN and CLOUD_REGION when both are
# given and well formed; otherwise returns 1, leaves both empty and sets CLOUD_API_REFUSAL to the
# sentence that names the missing or malformed value.
cloud_api_inputs() {
  CLOUD_API_DOMAIN=""
  CLOUD_REGION=""
  CLOUD_API_REFUSAL=""
  if ! command -v jq > /dev/null 2>&1; then
    CLOUD_API_REFUSAL="jq is not on the PATH, so the cloud API domain and region of the variables document $1 cannot be read"
    return 1
  fi
  if ! _cai_pair="$(jq -r '[(.cloud_api_domain // "" | tostring), (.regions[0].cloud_region // "" | tostring)] | @tsv' "$1" 2> /dev/null)"; then
    CLOUD_API_REFUSAL="the variables document $1 cannot be read as a JSON object whose regions is a list, so its cloud API domain and region are not known"
    return 1
  fi
  _cai_domain="${_cai_pair%%	*}"
  _cai_region="${_cai_pair#*	}"
  # A domain: two or more labels of lowercase letters, digits and inner hyphens, joined by dots.
  case "$_cai_domain" in
    '')
      CLOUD_API_REFUSAL="the variables document $1 gives no cloud_api_domain, the API domain of the cloud's installation (the engine writes it from the installation document; there is no default)"
      return 1 ;;
    *[!abcdefghijklmnopqrstuvwxyz0123456789.-]* | .* | *. | *..* | -* | *- | *.-* | *-.*) _cai_domain_ok=0 ;;
    *.*) _cai_domain_ok=1 ;;
    *) _cai_domain_ok=0 ;;
  esac
  if [ "$_cai_domain_ok" != 1 ]; then
    CLOUD_API_REFUSAL="the cloud_api_domain '$_cai_domain' of the variables document $1 is not a domain name (two or more labels of lowercase letters, digits and inner hyphens, joined by dots)"
    return 1
  fi
  # A region: lowercase letters, digits and inner hyphens.
  case "$_cai_region" in
    '')
      CLOUD_API_REFUSAL="the variables document $1 gives no regions[0].cloud_region, the cloud region of the installation (the engine writes it from the installation document; there is no default)"
      return 1 ;;
    *[!abcdefghijklmnopqrstuvwxyz0123456789-]* | -* | *-)
      CLOUD_API_REFUSAL="the regions[0].cloud_region '$_cai_region' of the variables document $1 is not a cloud region name (lowercase letters, digits and inner hyphens)"
      return 1 ;;
  esac
  CLOUD_API_DOMAIN="$_cai_domain"
  CLOUD_REGION="$_cai_region"
  return 0
}
