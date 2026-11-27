# Local development. Ports are overridable, e.g. `make dev STEWRD_PG_PORT=5544`.
STEWRD_PG_PORT ?= 55432
STEWRD_GCS_PORT ?= 54443
export STEWRD_PG_PORT STEWRD_GCS_PORT
DATABASE_URL = postgres://stewrd:stewrd@127.0.0.1:$(STEWRD_PG_PORT)/stewrd?sslmode=disable
# The Google Cloud Storage client talks to the compose stand-in when this is set.
export STORAGE_EMULATOR_HOST = http://127.0.0.1:$(STEWRD_GCS_PORT)
DEV_BUCKET = stewrd-dev

.PHONY: dev down build test e2e cli-matrix restore-drill run image

## dev: start Postgres (and the other local dependencies) with Docker Compose
dev:
	docker compose up -d --wait
	@curl -sf -o /dev/null -X POST "$(STORAGE_EMULATOR_HOST)/storage/v1/b?project=dev" \
		-H 'Content-Type: application/json' -d '{"name":"$(DEV_BUCKET)"}' || true

## down: stop the local dependencies (add -v by hand to also delete their data)
down:
	docker compose down

build:
	go build -o bin/stewrd ./cmd/stewrd

## test: unit and API tests (each test gets its own database in the compose Postgres)
test: dev
	STEWRD_TEST_DATABASE_URL='$(DATABASE_URL)' go test ./...

## e2e: drive a fresh server with the real pulumi CLI
e2e: dev
	scripts/e2e.sh

## restore-drill: back up, restore into a fresh environment, and verify
restore-drill: dev
	scripts/restore-drill.sh

## cli-matrix: the e2e test against every supported pulumi CLI release
cli-matrix: dev
	scripts/cli-matrix.sh

## run: run the server against the compose Postgres, with a known dev token
run: dev build
	STEWRD_DATABASE_URL='$(DATABASE_URL)' STEWRD_CHECKPOINT_STORE=gs://$(DEV_BUCKET)/local/ \
	STEWRD_BOOTSTRAP_TOKEN=local-test-token STEWRD_LOG_FORMAT=text \
	STEWRD_USER=me STEWRD_ORG=demo-org ./bin/stewrd serve -addr 127.0.0.1:$${PORT:-8080}

## image: build the container image stewrd:dev (not pushed anywhere)
image:
	docker build --build-arg VERSION=$$(git describe --always --dirty) -t stewrd:dev .
