# Convenience targets for local development. CI runs the equivalent commands
# directly (see .github/workflows/ci.yml).

.PHONY: test-unit test-db test-desktop

# Run tests that do not need PostgreSQL. DATABASE_URL is cleared so every
# integration test skips cleanly even if the variable is exported in the shell.
test-unit:
	env -u DATABASE_URL go test ./...

# Run the full suite against a migrated PostgreSQL database. Requires
# DATABASE_URL to point at a disposable test database.
test-db:
	@if [ -z "$$DATABASE_URL" ]; then \
		echo "DATABASE_URL is not set; export a disposable test database DSN first" >&2; \
		exit 1; \
	fi
	go test -race ./...

# Run the independent agent-desktop module tests.
test-desktop:
	cd cmd/agent-desktop && GOWORK=off go test ./...
