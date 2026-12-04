# The hand-over scenario on the local provider pack (SOV-210 part 1; SOV-212 adds handover and
# assert). The job handover-hermetic of .github/workflows/conformance-local.yaml runs it:
#
#   make -C tests/hermetic/handover self-test   the self-tests of the closure and of handover.sh
#   make -C tests/hermetic/handover bootstrap   the closure is current, the fixture parent, then
#                                               two regions of the pack Ready on the reduced kit
#   make -C tests/hermetic/handover down        removes the parent and the pack
#
# handover.sh holds the steps and their environment (BRANCH, COMMIT, CHANGED, GHCR_USER,
# GHCR_TOKEN, HANDOVER_DIR); tools/guards/cmd/handover-kit writes and checks the reduced kit.
SHELL := /bin/bash
ROOT := $(abspath $(CURDIR)/../../..)
HANDOVER := bash $(CURDIR)/handover.sh

.PHONY: kit self-test parent bootstrap down

# The reduced kit fixtures/kit is the closure of fixtures/roots.txt over the shared kit.
kit:
	cd $(ROOT)/tools/guards && go run ./cmd/handover-kit -check

self-test:
	cd $(ROOT)/tools/guards && go test -count=1 ./cmd/handover-kit
	$(HANDOVER) --self-test

parent: kit
	$(HANDOVER) parent

bootstrap: parent
	$(HANDOVER) bootstrap

down:
	$(HANDOVER) down
