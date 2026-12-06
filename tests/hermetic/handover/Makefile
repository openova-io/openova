# The hand-over scenario on the local provider pack (SOV-210 part 1, SOV-212 part 2). The job
# handover-hermetic of .github/workflows/conformance-local.yaml runs it:
#
#   make -C tests/hermetic/handover self-test   the tests of the closure and of the parent's API
#                                               stub, and the self-test of handover.sh
#   make -C tests/hermetic/handover bootstrap   the closure is current, the fixture parent, then
#                                               two regions of the pack Ready on the reduced kit
#   make -C tests/hermetic/handover handover    the flip, started by its start route, followed
#                                               to its end
#   make -C tests/hermetic/handover assert      the lifecycle checks of the suite that list local
#   make -C tests/hermetic/handover evidence    the record of the flip in each region, before down
#   make -C tests/hermetic/handover down        removes the parent and the pack
#
# handover.sh holds the steps and their environment (BRANCH, COMMIT, CHANGED, GHCR_USER,
# GHCR_TOKEN, HANDOVER_DIR); tools/guards/cmd/handover-kit writes and checks the reduced kit;
# tools/guards/cmd/handover-stub is the parent's API.
SHELL := /bin/bash
ROOT := $(abspath $(CURDIR)/../../..)
HANDOVER := bash $(CURDIR)/handover.sh

.PHONY: kit self-test parent bootstrap handover assert evidence down

# The reduced kit fixtures/kit is the closure of fixtures/roots.txt over the shared kit.
kit:
	cd $(ROOT)/tools/guards && go run ./cmd/handover-kit -check

self-test:
	cd $(ROOT)/tools/guards && go test -count=1 ./cmd/handover-kit ./cmd/handover-stub
	$(HANDOVER) --self-test

parent: kit
	$(HANDOVER) parent

bootstrap: parent
	$(HANDOVER) bootstrap

handover:
	$(HANDOVER) handover

assert:
	$(HANDOVER) assert

evidence:
	$(HANDOVER) evidence

down:
	$(HANDOVER) down
