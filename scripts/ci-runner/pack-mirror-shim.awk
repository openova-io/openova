# pack-mirror-shim.awk - for a checkout whose scripts/local-pack.sh does not read
# LOCAL_PACK_REGISTRY_MIRROR yet (main before the runner's pull request): the same one-line change
# that pull request makes, so the pack's machines use the runner's registry caches. The line
# MIRROR='...' stays as it is (tests read it); the line after it lets a set
# LOCAL_PACK_REGISTRY_MIRROR replace the file. run-workflow.sh applies it to the install's own
# copy of the checkout, never to the run's checkout that the light workflows read, and says so.
{ print }
$0 == "MIRROR='mirrors:" { inmirror = 1; next }
inmirror && /^      "\^proxy-\(ghcr\|quay\|k8s\|dockerhub\|docker\)\/\(\.\*\)": "\$2"'$/ {
  print "MIRROR=\"${LOCAL_PACK_REGISTRY_MIRROR:-$MIRROR}\""
  inmirror = 0
}
