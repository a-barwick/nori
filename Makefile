.PHONY: check check-no-unit-tests check-gofmt test-conformance dst test-postgres eval-personality install-hooks release-tag

SIM_SEEDS ?= 500
SIM_STEPS ?= 120
NORI_TEST_POSTGRES_URL ?= postgres://nori@127.0.0.1:15432/postgres?sslmode=disable

check-no-unit-tests:
	@unit_files="$$(find internal pkg cmd -name '*_test.go' 2>/dev/null || true)"; \
	if [ -n "$$unit_files" ]; then \
		echo "Unit tests are banned in internal/, pkg/, and cmd/. Write black-box DSTs, conformance tests, or Arize evals under sim/ or tests/ instead:" >&2; \
		echo "$$unit_files" >&2; \
		exit 1; \
	fi

check-gofmt:
	@unformatted="$$(gofmt -l pkg internal sim tests cmd 2>/dev/null || true)"; \
	if [ -n "$$unformatted" ]; then \
		echo "Run gofmt on:" >&2; \
		echo "$$unformatted" >&2; \
		exit 1; \
	fi

check: check-no-unit-tests check-gofmt
	GOWORK=off go vet ./...
	python3 evals/personality/voice_lint.py --self-test

test-conformance:
	GOWORK=off NORI_TEST_POSTGRES_URL="$(NORI_TEST_POSTGRES_URL)" go test -race -count=1 -coverpkg=./... ./tests/conformance/...

dst:
	GOWORK=off go test -v -count=1 -coverpkg=./... ./sim/... -sim-seeds=$(SIM_SEEDS) -sim-steps=$(SIM_STEPS)

test-postgres:
	GOWORK=off NORI_TEST_POSTGRES_URL="$(NORI_TEST_POSTGRES_URL)" go test -v -race -count=1 -coverpkg=./... ./tests/postgres/...

eval-personality:
	GOWORK=off go run ./cmd/nori-eval --dataset evals/personality/dataset.json --rules evals/personality/voice_rules.json --calibration-file evals/personality/calibration.json --concurrency 1

install-hooks:
	@if [ -f scripts/pre-push ]; then \
		cp scripts/pre-push .git/hooks/pre-push && chmod +x .git/hooks/pre-push; \
		echo "Installed .git/hooks/pre-push"; \
	else \
		echo "scripts/pre-push not found" >&2; \
		exit 1; \
	fi

release-tag: check
	@if [ -z "$(VERSION)" ]; then \
		echo "Usage: make release-tag VERSION=v0.1.0" >&2; \
		exit 1; \
	fi
	@case "$(VERSION)" in \
		v[0-9]*.[0-9]*.[0-9]*) ;; \
		*) echo "VERSION must match vX.Y.Z (got $(VERSION))" >&2; exit 1 ;; \
	esac
	@if [ -n "$$(git status --porcelain)" ]; then \
		echo "Working tree must be clean before tagging $(VERSION)" >&2; \
		exit 1; \
	fi
	git tag -a "$(VERSION)" -m "Release $(VERSION)"
	@echo "Tagged $(VERSION). Push with: git push origin $(VERSION)"
