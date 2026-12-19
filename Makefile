.PHONY: build test test-db up down lint

TEST_DATABASE_URL ?= postgres://postgres@localhost:5432/initsaja_test?sslmode=disable

build:
	go build -o bin/initsaja ./cmd/initsaja

test:
	go test ./...

# Needs a Postgres where the user can create roles.
test-db:
	TEST_DATABASE_URL="$(TEST_DATABASE_URL)" go test ./...

lint:
	go vet ./...
	gofmt -l . | (! grep .)

up:
	docker compose up --build

down:
	docker compose down
