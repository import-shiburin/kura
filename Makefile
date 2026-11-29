SHELL := bash
.SHELLFLAGS := -eu -o pipefail -c

GO ?= go
export CGO_ENABLED := 0

COVDIR   := coverage
RAW      := $(COVDIR)/raw
COVCHECK  = nix run .\#covcheck --
SYSTEM    = $(or $(shell nix eval --raw --impure --expr builtins.currentSystem),$(error cannot tell the nix system))

.PHONY: help
help:
	@sed -n 's/^##//p' $(MAKEFILE_LIST) | column -t -s ':'

## test:run the unit tests
test:
	$(GO) test ./...

## fmt:format everything
fmt:
	gofmt -w .
	nix fmt -- flake.nix nix/*.nix nix/e2e/*.nix nix/e2e/scenarios/*.nix

# ---------------------------------------------------------------- coverage --

## cover:unit coverage, reported but not gated, since the floors count what only the VMs reach
cover:
	@rm -rf $(RAW) && mkdir -p $(RAW)
	$(GO) test ./... -cover -coverpkg=kura/... -args -test.gocoverdir=$(CURDIR)/$(RAW)
	$(COVCHECK) merge $(COVDIR)/unit $(RAW)

## cover-merge:merge local unit coverage with every scenario's (runs the VMs)
cover-merge: cover
	e2e=$$(nix build .#e2e --no-link --print-out-paths); \
	$(COVCHECK) merge $(COVDIR)/all $(RAW) $$(printf '%s/kura-coverage ' "$$e2e"/*)

## cover-gate:cover-merge, then fail if anything is under its floor
cover-gate: cover-merge
	$(COVCHECK) gate $(COVDIR)/all/merged.profile

## cover-todo:the biggest uncovered blocks, worst first
cover-todo: cover-merge
	$(COVCHECK) uncovered $(COVDIR)/all/merged.profile 40

## cover-ratchet:raise every floor to what the suite reaches now
cover-ratchet: cover-merge
	$(COVCHECK) ratchet $(COVDIR)/all/merged.profile

# --------------------------------------------------------------------- e2e --

## e2e-list:the scenarios that exist
e2e-list:
	@basename -s .nix nix/e2e/scenarios/*.nix

## e2e:run every VM scenario
e2e:
	nix build .#e2e -L --no-link

## e2e-1:run one scenario, e.g. make e2e-1 S=bitrot
e2e-1:
	@test -n "$(S)" || { echo "usage: make e2e-1 S=<scenario>"; exit 2; }
	nix build .#checks.$(SYSTEM).e2e-$(S) -L --no-link

## e2e-shell:boot one scenario's VM interactively, e.g. make e2e-shell S=bitrot
e2e-shell:
	@test -n "$(S)" || { echo "usage: make e2e-shell S=<scenario>"; exit 2; }
	nix run .#checks.$(SYSTEM).e2e-$(S).driverInteractive

# ------------------------------------------------------- unit + e2e, gated --

## cover-all:merge unit and every scenario's coverage in nix, then gate (runs the VMs)
cover-all:
	nix build .#coverage -L --out-link $(COVDIR)/nix
	@cat $(COVDIR)/nix/report.txt

## check:everything the flake knows how to check
check:
	nix flake check -L

## clean:remove coverage output
clean:
	rm -rf $(COVDIR) result result-*
