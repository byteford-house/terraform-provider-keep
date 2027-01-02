GO ?= go

.PHONY: default build vet fmt test testacc docs

default: build

build:
	$(GO) build ./...

vet:
	$(GO) vet ./...

fmt:
	gofmt -s -w -e .

# Unit tests; the acceptance tests skip themselves without TF_ACC.
test:
	$(GO) test ./...

# Acceptance tests against a real Keep (needs a terraform CLI and an admin-role
# API key). They create and delete rules, mapping rules, workflows and API keys named
# tfacc-*; point them at a throwaway Keep, not at the one that runs the alerting.
# See README "Development".
#   KEEP_ENDPOINT=http://localhost:8080 KEEP_API_KEY=... make testacc
testacc:
	@test -n "$$KEEP_ENDPOINT" -a -n "$$KEEP_API_KEY" || { echo "testacc: set KEEP_ENDPOINT and KEEP_API_KEY" >&2; exit 1; }
	TF_ACC=1 $(GO) test -count=1 -v -timeout 20m ./internal/provider/

# Regenerate docs/ from the provider schema, templates/ and examples/ (needs
# network for the tool and a terraform CLI on PATH). Commit the result.
docs:
	$(GO) run github.com/hashicorp/terraform-plugin-docs/cmd/tfplugindocs@v0.25.0 generate --provider-name keep
