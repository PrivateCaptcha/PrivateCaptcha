.PHONY: clean build deploy provision-local run-local run-postgres-test-db stop-postgres-test-db run-clickhouse-test-db stop-clickhouse-test-db test-local-light test-local widget-size lint-widget bench-puzzle bench-widget bench-puzzle-solver build-puzzle-compat-go build-puzzle-compat-js test-puzzle-compat

STAGE ?= dev
GIT_COMMIT ?= $(shell git rev-list -1 HEAD)
DOCKER_IMAGE ?= private-captcha
DOCKER ?= docker
SQLC_MIGRATION_FIX = pkg/db/migrations/postgres/000000_sqlc_fix.sql
EXTRA_BUILD_FLAGS ?=
EXTRA_LDFLAGS ?=
EXTRA_TEST_FLAGS ?=
CGO_TEST_ENABLED ?= 0
TEST_NAME ?=
TEST_DOCKER_COMPOSE_FILES ?= -f docker/docker-compose.test.yml -f docker/docker-compose.test.clickhouse.yml
POSTGRES_TEST_DOCKER_COMPOSE_FILES ?= -f docker/docker-compose.postgres-test.yml
CLICKHOUSE_TEST_DOCKER_COMPOSE_FILES ?= -f docker/docker-compose.clickhouse-test.yml
CLICKHOUSE_TEST_DOCKER_COMPOSE_PROJECT ?= privatecaptcha-clickhouse-test
CLICKHOUSE_TEST_CLIENT ?= bash scripts/clickhouse-http-client.sh
GOPATH := $(shell go env GOPATH)
OPEN ?= printf "file://%s\n"
TEST_PG_PORT ?= 15432
TEST_CH_PORT ?= 19000
TEST_CH_HTTP_PORT ?= 18123

setup-git:
	git config core.hooksPath scripts/hooks
	git config commit.cleanup whitespace

docker/pc.env: docker/pc.env.example
	cp -v docker/pc.env.example docker/pc.env

setup-docker: docker/pc.env

lint:
	$(GOPATH)/bin/golangci-lint run

lint-widget:
	cd widget && env STAGE="$(STAGE)" npm run lint

format:
	$(GOPATH)/bin/golangci-lint fmt

init-widget:
	cd widget && env STAGE="$(STAGE)" npm install

init-web:
	cd web && env STAGE="$(STAGE)" npm install

test-unit:
	@env GOFLAGS="-mod=vendor" CGO_ENABLED=$(CGO_TEST_ENABLED) go test $(EXTRA_TEST_FLAGS) -tags enterprise -short ./...

test-unit-race: EXTRA_TEST_FLAGS = -race
test-unit-race: CGO_TEST_ENABLED = 1
test-unit-race: test-unit

test-unit-cover:
	@env GOFLAGS="-mod=vendor" CGO_ENABLED=$(CGO_TEST_ENABLED) go test $(EXTRA_TEST_FLAGS) -tags enterprise -short -coverprofile=coverage_unit.cov -coverpkg=$(shell go list ./... | paste -sd, -) ./...

test-unit-cover-race: EXTRA_TEST_FLAGS = -race
test-unit-cover-race: CGO_TEST_ENABLED = 1
test-unit-cover-race: test-unit-cover

test-widget-unit:
	cd widget && env STAGE="$(STAGE)" npm run test

bench-unit:
	env GOFLAGS="-mod=vendor" CGO_ENABLED=0 go test -tags enterprise -bench=. -benchtime=20s -short ./...

bench-puzzle:
	env GOFLAGS="-mod=vendor" CGO_ENABLED=0 go test -tags enterprise -run '^$$' -bench '^BenchmarkArgon2IDVerification$$' -benchtime=$(or $(BENCH_TIME),1x) -benchmem ./pkg/puzzle

bench-widget:
	cd widget && env STAGE="$(STAGE)" npm run benchmark -- $(BENCH_ARGS)

bench-puzzle-solver:
	env GOFLAGS="-mod=vendor" CGO_ENABLED=0 go test -tags enterprise -run '^$$' -bench '^BenchmarkSolver' -benchtime=1s -count=3 -benchmem $(EXTRA_TEST_FLAGS) ./pkg/puzzle

test-docker:
	@env GIT_COMMIT="$(GIT_COMMIT)" $(DOCKER) compose $(TEST_DOCKER_COMPOSE_FILES) down -v --remove-orphans
	@env GIT_COMMIT="$(GIT_COMMIT)" $(DOCKER) compose $(TEST_DOCKER_COMPOSE_FILES) run --build --remove-orphans --rm migration
	@env GIT_COMMIT="$(GIT_COMMIT)" TEST_NAME="$(TEST_NAME)" $(DOCKER) compose $(TEST_DOCKER_COMPOSE_FILES) up --build --abort-on-container-exit --remove-orphans --force-recreate testserver
	@mkdir -p coverage_integration
	@$(DOCKER) compose $(TEST_DOCKER_COMPOSE_FILES) cp testserver:/app/coverage_reports/. coverage_integration/
	@env GIT_COMMIT="$(GIT_COMMIT)" $(DOCKER) compose $(TEST_DOCKER_COMPOSE_FILES) down -v --remove-orphans

test-docker-light: TEST_DOCKER_COMPOSE_FILES = -f docker/docker-compose.test.yml
test-docker-light: test-docker

run-postgres-test-db:
	@env PG_PORT=$(TEST_PG_PORT) $(DOCKER) compose $(POSTGRES_TEST_DOCKER_COMPOSE_FILES) up -d --wait

stop-postgres-test-db:
	@$(DOCKER) compose $(POSTGRES_TEST_DOCKER_COMPOSE_FILES) down -v --remove-orphans

run-clickhouse-test-db:
	@env CH_PORT=$(TEST_CH_PORT) CH_HTTP_PORT=$(TEST_CH_HTTP_PORT) $(DOCKER) compose -p $(CLICKHOUSE_TEST_DOCKER_COMPOSE_PROJECT) $(CLICKHOUSE_TEST_DOCKER_COMPOSE_FILES) up -d --wait clickhouse-test

stop-clickhouse-test-db:
	@env CH_PORT=$(TEST_CH_PORT) CH_HTTP_PORT=$(TEST_CH_HTTP_PORT) $(DOCKER) compose -p $(CLICKHOUSE_TEST_DOCKER_COMPOSE_PROJECT) $(CLICKHOUSE_TEST_DOCKER_COMPOSE_FILES) down -v

test-local-light: build-server-ee build-tests-ee
	@log_file="$$(mktemp "$${TMPDIR:-/tmp}/privatecaptcha-tests.XXXXXX")"; \
	if PGPASSWORD="$${PGPASSWORD:-postgres}" PG_ADMIN_USER="$${PG_ADMIN_USER:-postgres}" PG_HOST="$${PG_HOST:-localhost}" PG_PORT="$(TEST_PG_PORT)" GIT_COMMIT="$(GIT_COMMIT)" bash scripts/test-local-postgres.sh ./docker/run-tests.sh >"$$log_file" 2>&1; then \
		echo "SUCCESS: $$log_file"; \
	else status=$$?; echo "FAILURE: $$log_file"; exit $$status; fi

test-local: build-server-ee build-tests-ee
	@log_file="$$(mktemp "$${TMPDIR:-/tmp}/privatecaptcha-tests.XXXXXX")"; \
	if PGPASSWORD="$${PGPASSWORD:-postgres}" PG_ADMIN_USER="$${PG_ADMIN_USER:-postgres}" PG_HOST="$${PG_HOST:-localhost}" PG_PORT="$(TEST_PG_PORT)" CH_HOST="localhost" CH_PORT="$(TEST_CH_PORT)" CH_HTTP_PORT="$(TEST_CH_HTTP_PORT)" CH_ADMIN_PASSWORD="" CLICKHOUSE_CLIENT_CMD="$(CLICKHOUSE_TEST_CLIENT)" GIT_COMMIT="$(GIT_COMMIT)" bash scripts/test-local-postgres.sh bash scripts/test-local-clickhouse.sh ./docker/run-tests.sh >"$$log_file" 2>&1; then \
		echo "SUCCESS: $$log_file"; \
	else status=$$?; echo "FAILURE: $$log_file"; exit $$status; fi

vendors:
	go mod tidy
	go mod vendor

build: build-server build-loadtest build-view-emails build-view-widget build-puzzledbg

build-tests:
	env GOFLAGS="-mod=vendor" CGO_ENABLED=$(CGO_TEST_ENABLED) go test $(EXTRA_TEST_FLAGS) -c -cover -covermode=atomic $(EXTRA_BUILD_FLAGS) -o tests/ $(shell go list $(EXTRA_BUILD_FLAGS) -f '{{if .TestGoFiles}}{{.ImportPath}}{{end}}' ./...) -coverpkg=$(shell go list $(EXTRA_BUILD_FLAGS) ./... | paste -sd, -)

build-tests-ee: EXTRA_BUILD_FLAGS = -tags enterprise
build-tests-ee: build-tests

build-tests-ee-race: EXTRA_TEST_FLAGS = -race
build-tests-ee-race: CGO_TEST_ENABLED = 1
build-tests-ee-race: build-tests-ee

build-server:
	env GOFLAGS="-mod=vendor" CGO_ENABLED=0 go build -ldflags="-s -w -X main.GitCommit=$(GIT_COMMIT) $(EXTRA_LDFLAGS)" $(EXTRA_BUILD_FLAGS) -o bin/server ./cmd/server

build-server-profile: EXTRA_BUILD_FLAGS = -tags profile -gcflags=all=-N
build-server-profile: build-server

build-server-ee: EXTRA_BUILD_FLAGS = -tags enterprise
build-server-ee: build-server

build-loadtest:
	env GOFLAGS="-mod=vendor" CGO_ENABLED=0 go build -ldflags="-s -w" -o bin/loadtest cmd/loadtest/*.go

build-puzzledbg:
	env GOFLAGS="-mod=vendor" CGO_ENABLED=0 go build -ldflags="-s -w" -o bin/puzzledbg cmd/puzzledbg/*.go

build-puzzle-compat-go:
	env GOFLAGS="-mod=vendor" CGO_ENABLED=0 go build -o bin/puzzlecompat ./cmd/puzzlecompat

build-puzzle-compat-js:
	cd widget && npm run build:puzzle-compat

test-puzzle-compat: PUZZLE_CHALLENGE ?= blake2b
test-puzzle-compat: PUZZLE_COUNT ?= $(if $(filter argon2id,$(PUZZLE_CHALLENGE)),20,10000)
test-puzzle-compat: PUZZLE_DIFFICULTY ?= $(if $(filter argon2id,$(PUZZLE_CHALLENGE)),24,84)
test-puzzle-compat: build-puzzle-compat-go build-puzzle-compat-js
	@bash -o pipefail -c './bin/puzzlecompat -mode generate -challenge "$(PUZZLE_CHALLENGE)" -count "$(PUZZLE_COUNT)" -difficulty "$(PUZZLE_DIFFICULTY)" | node ./bin/puzzle-compat-solver.mjs | ./bin/puzzlecompat -mode verify -count "$(PUZZLE_COUNT)"'

deploy:
	@echo "Deploy target is not implemented. Please use your CI/CD pipeline or add deployment steps here."
	@false

build-docker:
	$(DOCKER) build -f ./docker/Dockerfile --build-arg GIT_COMMIT=$(GIT_COMMIT) -t $(DOCKER_IMAGE):latest .

build-js:
	rm -fv web/static/js/* || echo 'Nothing to remove'
	cd web && env STAGE="$(STAGE)" npm run build

build-widget-script:
	rm -fv widget/static/js/* || echo 'Nothing to remove'
	rm -fv widget/whitelabel/js/* || echo 'Nothing to remove'
	cd widget && env STAGE="$(STAGE)" npm run build

widget-size:
	@test -f widget/static/js/privatecaptcha.js
	@raw_size="$$(wc -c < "widget/static/js/privatecaptcha.js" | tr -d '[:space:]')"; \
	gzip_size="$$(gzip -9 -c -n "widget/static/js/privatecaptcha.js" | wc -c | tr -d '[:space:]')"; \
	printf 'widget_raw_bytes=%s\nwidget_gzip_bytes=%s\n' "$$raw_size" "$$gzip_size"

build-widget-library:
	rm -fv widget/lib/*.js widget/lib/*.js.map || echo 'Nothing to remove'
	cd widget && env STAGE="$(STAGE)" BUILD_TARGET="library" npm run build

publish-widget-library: EXTRA_PUBLISH_FLAGS = --access public
publish-widget-library:
	cd widget/lib && npm publish $(EXTRA_PUBLISH_FLAGS)

build-view-emails:
	env GOFLAGS="-mod=vendor" go build -o bin/viewemails cmd/viewemails/*.go

build-view-portal:
	env GOFLAGS="-mod=vendor" go build -tags "enterprise viewportal" -o bin/viewportal cmd/viewportal/*.go

build-view-widget:
	env GOFLAGS="-mod=vendor" go build -tags enterprise -o bin/viewwidget cmd/viewwidget/*.go

generate-easyjson:
	# NOTE: api package has to be first because portal imports it
	# might require commenting out init() method in pkg/api/server.go
	GOFLAGS=-mod=mod $(GOPATH)/bin/easyjson pkg/api/response.go
	GOFLAGS=-mod=mod $(GOPATH)/bin/easyjson pkg/portal/response.go

copy-static-js:
	cp -v web/js/index.js web/static/js/bundle.js
	cp -v web/js/htmx.min.js web/static/js/
	cp -v web/js/alpine.min.js web/static/js/
	cp -v web/js/alpine.persist.min.js web/static/js/
	cp -v web/js/d3.v7.min.js web/static/js/

init: init-widget init-web build-js build-widget-script copy-static-js

serve: build-js build-widget-script copy-static-js build-server
	bin/server

run:
	reflex -r '^(pkg|cmd|vendor|web)/' -R '^(web/static/js|web/node_modules)' -s -- sh -c 'make serve'

provision-local:
	@export PGHOST="$${PG_HOST:-localhost}" PGPORT="$(TEST_PG_PORT)"; \
	app_password="$${PC_DB_PASSWORD:-QMS0fJmTHS8Gzq}"; \
	printf '%s\n' \
		"SELECT format('CREATE USER captchasrv WITH ENCRYPTED PASSWORD %L', :'app_password') WHERE NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'captchasrv')" '\gexec' \
		"SELECT 'CREATE DATABASE privatecaptcha OWNER captchasrv' WHERE NOT EXISTS (SELECT FROM pg_database WHERE datname = 'privatecaptcha')" '\gexec' | \
		PGUSER="$${PG_ADMIN_USER:-postgres}" PGPASSWORD="$${PGPASSWORD:-postgres}" psql -d postgres -v ON_ERROR_STOP=1 -v app_password="$$app_password" && \
	PGUSER=captchasrv PGPASSWORD="$$app_password" PGDATABASE=privatecaptcha PC_DB_PASSWORD="$$app_password" bash pkg/db/migrations/init/postgres.sh privatecaptcha captchasrv
	@CH_HOST=localhost CH_PORT="$(TEST_CH_PORT)" CH_HTTP_PORT="$(TEST_CH_HTTP_PORT)" CLICKHOUSE_CLIENT_CMD="$(CLICKHOUSE_TEST_CLIENT)" bash pkg/db/migrations/init/clickhouse.sh privatecaptcha captchasrv
	@printf '%s\n' 'GRANT ALL ON privatecaptcha.* TO captchasrv;' | CH_HOST=localhost CH_PORT="$(TEST_CH_PORT)" CH_HTTP_PORT="$(TEST_CH_HTTP_PORT)" $(CLICKHOUSE_TEST_CLIENT) -n

run-local: build-server
	@if [ ! -r docker/pc.env ]; then \
		echo "Error: docker/pc.env is missing or unreadable. Run 'make setup-docker' and configure docker/pc.env." >&2; \
		exit 1; \
	fi
	@bash -o pipefail -c '{ \
		sed -E "/^PC_POSTGRES=/ { s#@postgres:5432/#@localhost:$(TEST_PG_PORT)/#; s#sslmode=require#sslmode=disable#; }" docker/pc.env && \
		printf "\nPC_CLICKHOUSE_HOST=localhost\nPC_CLICKHOUSE_PORT=%s\n" "$(TEST_CH_PORT)"; \
	} | ./bin/server -env stdin -mode auto -migrate-hash "$(GIT_COMMIT)"'

run-local-ee: EXTRA_BUILD_FLAGS = -tags enterprise
run-local-ee: EXTRA_LDFLAGS += -X github.com/PrivateCaptcha/PrivateCaptcha/pkg/maintenance.LicenseURL=http://localhost:8181/selfhosted/activation
run-local-ee: run-local

run-docker:
	@env GIT_COMMIT="$(GIT_COMMIT)" $(DOCKER) compose -f docker/docker-compose.base.yml -f docker/docker-compose.local.yml up --build
	@$(DOCKER) compose -f docker/docker-compose.base.yml logs server --no-log-prefix 2>/dev/null | ./scripts/error-logs-summary.sh || true
	@$(OPEN) "$$( $(DOCKER) compose -f docker/docker-compose.base.yml logs server --no-log-prefix | go run cmd/formatlogs/main.go )"

run-docker-ce:
	@env GIT_COMMIT="$(GIT_COMMIT)" $(DOCKER) compose -f docker/docker-compose.base.yml -f docker/docker-compose.local.yml -f docker/docker-compose.ce.yml up --build
	@$(DOCKER) compose -f docker/docker-compose.base.yml logs server --no-log-prefix 2>/dev/null | ./scripts/error-logs-summary.sh || true
	@$(OPEN) "$$( $(DOCKER) compose -f docker/docker-compose.base.yml logs server --no-log-prefix | go run cmd/formatlogs/main.go )"

run-docker-ee:
	@env GIT_COMMIT="$(GIT_COMMIT)" $(DOCKER) compose -f docker/docker-compose.base.yml -f docker/docker-compose.local.yml -f docker/docker-compose.ee.yml up --build
	@$(DOCKER) compose -f docker/docker-compose.base.yml logs server --no-log-prefix 2>/dev/null | ./scripts/error-logs-summary.sh || true
	@$(OPEN) "$$( $(DOCKER) compose -f docker/docker-compose.base.yml logs server --no-log-prefix | go run cmd/formatlogs/main.go )"

profile-docker:
	@env GIT_COMMIT="$(GIT_COMMIT)" $(DOCKER) compose -f docker/docker-compose.base.yml -f docker/docker-compose.monitoring.yml up --build

watch-docker:
	@$(DOCKER) compose -f docker/docker-compose.base.yml watch

clean-docker:
	@$(DOCKER) compose -f docker/docker-compose.base.yml down -v --remove-orphans

find-local-2fa:
	@PGPASSWORD="$${PGPASSWORD:-postgres}" psql -h localhost -p "$(TEST_PG_PORT)" \
		-U "$${PG_ADMIN_USER:-postgres}" -d privatecaptcha -Atc \
		"SELECT challenge_code FROM backend.sessions WHERE challenge_code IS NOT NULL AND challenge_expires_at > NOW() ORDER BY challenge_expires_at DESC LIMIT 1"


find-docker-2fa:
	@$(DOCKER) compose -f docker/docker-compose.base.yml exec -T postgres psql -U postgres -d privatecaptcha -Atc "SELECT challenge_code FROM backend.sessions WHERE challenge_code IS NOT NULL AND challenge_expires_at > NOW() ORDER BY challenge_expires_at DESC LIMIT 1"

sqlc:
	# https://github.com/sqlc-dev/sqlc/issues/3571
	echo "CREATE SCHEMA backend;" > $(SQLC_MIGRATION_FIX)
	cd pkg/db && sqlc generate --no-remote
	go run cmd/clumpbools/main.go -w pkg/db/generated/models.go
	find pkg/db -type f -name '*.sql.go' -exec go run cmd/clumpbools/main.go -w {} \;
	gofmt -w pkg/db/generated/models.go
	rm -v $(SQLC_MIGRATION_FIX)

vet-sqlc:
	# https://github.com/sqlc-dev/sqlc/issues/3571
	echo "CREATE SCHEMA backend;" > $(SQLC_MIGRATION_FIX)
	cd pkg/db && sqlc vet
	rm -v $(SQLC_MIGRATION_FIX)

vet-sqlc-local:
	@PGPASSWORD="$${PGPASSWORD:-postgres}" PG_ADMIN_USER="$${PG_ADMIN_USER:-postgres}" PG_HOST="$${PG_HOST:-localhost}" PG_PORT="$(TEST_PG_PORT)" GIT_COMMIT="$(GIT_COMMIT)" bash scripts/test-local-postgres.sh make vet-sqlc

vet-sqlc-docker:
	@$(DOCKER) compose -f docker/docker-compose.test.yml run --build --remove-orphans --rm vetsqlc

view-docker-logs: OPEN = open
view-docker-logs:
	@$(OPEN) "$$( $(DOCKER) compose -f docker/docker-compose.base.yml logs server --no-log-prefix | go run cmd/formatlogs/main.go )"

view-emails: build-view-emails
	bin/viewemails

run-view-emails:
	reflex -r '^(pkg\/email|cmd\/viewemails)/' -s -- sh -c 'make view-emails'

view-portal: build-js build-widget-script copy-static-js build-view-portal
	bin/viewportal

# Set PC_PORT to override the default, or use PC_PORT= or PC_PORT=0 for an available port.
run-view-portal:
	reflex -r '^(pkg\/portal|web|cmd\/viewportal|pkg\/api)/' \
		-R '^(web/static/js|web/node_modules)' \
		-s -- sh -c 'make view-portal'

view-widget: NOTICE =
view-widget: build-js build-widget-script build-view-widget
	bin/viewwidget $(if $(NOTICE),-notice "$(NOTICE)")

run-view-widget:
	reflex -r '^(widget|web|cmd\/viewwidget)/' \
		-R '^(web/static/js|widget/static/js|widget/whitelabel/js|widget/node_modules|web/node_modules)' \
		-s -- sh -c 'make view-widget'
