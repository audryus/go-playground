# Pipeline for the lean/ examples: prove first, then test.
#
#   make          same as `make ci`
#   make proofs   check every Lean proof (fails on errors AND on `sorry`)
#   make test     Go unit tests with the race detector
#   make ci       proofs, then tests: what a CI job would run
#
# In CI (GitHub Actions, GitLab, ...) install the tools and run `make ci`:
#   mise install          # installs go and lean from mise config
#   make -C lean ci

LEAN       ?= lean
GO         ?= go
# A proof containing `sorry` (a placeholder meaning "trust me") only gives a
# warning, and lean still exits 0. Turning warnings into errors makes CI fail.
LEAN_FLAGS := -DwarningAsError=true
PROOFS     := $(shell find . -name '*.lean' -not -path '*/.lake/*' | sort)

.PHONY: ci proofs test tools

ci: proofs test

tools:
	@command -v $(LEAN) >/dev/null || { echo "lean not found: mise use -g lean@latest"; exit 1; }
	@command -v $(GO)   >/dev/null || { echo "go not found"; exit 1; }
	@$(LEAN) --version

proofs: tools
	@for f in $(PROOFS); do \
		echo "==> lean $$f"; \
		$(LEAN) $(LEAN_FLAGS) $$f || exit 1; \
	done
	@echo "all proofs OK"

test: tools
	$(GO) test -race -count=1 ./...
