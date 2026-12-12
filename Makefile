-include .env
export

.PHONY: run build test test-e2e migrate-up migrate-down migrate-test db-roles

run:            ## start the service (reads .env)
	go run ./cmd/acct-service

build:
	go build -o bin/acct-service ./cmd/acct-service

test:           ## unit tests (no database)
	go test ./...

E2E_PORT ?= 8116
E2E_FAKE_PORT ?= 8117

# Black-box suite (positive, negative, stress) over HTTP against the TEST database. Portal Master, Authentication and
# Freight Forwarding are one fake started by the suite on E2E_FAKE_PORT with fixed masters, so results never depend on
# development data. The service runs in the Asia/Jakarta zone on purpose (times must still be UTC).
test-e2e: build migrate-test
	@PORT=$(E2E_PORT) ACCT_AUTH_MODE=default-user ACCT_PM_URL=http://localhost:$(E2E_FAKE_PORT) ACCT_AUTH_URL=http://localhost:$(E2E_FAKE_PORT) \
	ACCT_FF_URL=http://localhost:$(E2E_FAKE_PORT) ACCT_SERVICE_SECRET=e2e-secret-e2e-secret-e2e-secret-e2e ACCT_WORKERS=off \
	DATABASE_URL="$(TEST_APP_DATABASE_URL)" TZ=Asia/Jakarta PGTZ=Asia/Jakarta LOG_LEVEL=warn ./bin/acct-service & pid=$$!; \
	trap "kill $$pid" EXIT; \
	curl -s -o /dev/null --retry 20 --retry-connrefused --retry-delay 1 http://localhost:$(E2E_PORT)/readyz; \
	E2E_BASE_URL=http://localhost:$(E2E_PORT) E2E_FAKE_PORT=$(E2E_FAKE_PORT) go test -tags e2e -count=1 -v ./test/e2e/

# Migrations run as the owner; afterwards the application role gets access to the (new) tables.
migrate-up:
	migrate -path migrations -database "$(MIGRATE_DATABASE_URL)" up
	psql "$(MIGRATE_DATABASE_URL)" -v ON_ERROR_STOP=1 -q -f deploy/grants.sql

migrate-down:   ## roll back the last migration
	migrate -path migrations -database "$(MIGRATE_DATABASE_URL)" down 1

migrate-test:
	migrate -path migrations -database "$(TEST_DATABASE_URL)" up
	psql "$(TEST_DATABASE_URL)" -v ON_ERROR_STOP=1 -q -f deploy/grants.sql

db-roles:       ## create/update the application role alir_acct_app (once per cluster; ACCT_APP_PASSWORD)
	PGOPTIONS="-c acct.app_password=$(ACCT_APP_PASSWORD)" psql "$(MIGRATE_DATABASE_URL)" -v ON_ERROR_STOP=1 -q -f deploy/roles.sql
