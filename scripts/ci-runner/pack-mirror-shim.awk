# pack-mirror-shim.awk - for a checkout whose scripts/local-pack.sh does not read
# LOCAL_PACK_REGISTRY_MIRROR yet (main before the runner's pull request): the same two-line change
# that pull request makes, so the pack's machines use the runner's registry caches. The registry
# file the pack writes by default is unchanged; only a set LOCAL_PACK_REGISTRY_MIRROR replaces it.
# run-workflow.sh applies it to the run's checkout and says so in the run's output.
$0 == "MIRROR='mirrors:" { print "MIRROR_DEFAULT='mirrors:"; inmirror = 1; next }
{ print }
inmirror && /^      "\^proxy-\(ghcr\|quay\|k8s\|dockerhub\|docker\)\/\(\.\*\)": "\$2"'$/ {
  print "MIRROR=\"${LOCAL_PACK_REGISTRY_MIRROR:-$MIRROR_DEFAULT}\""
  inmirror = 0
}
