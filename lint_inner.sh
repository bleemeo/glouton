#!/bin/sh

set -eu

# Prints one "go test" command per fuzz test, each running it for $FUZZTIME.
# go list ./... only lists the packages of this module.
fuzz_commands() {
   go list -f '{{.Dir}}{{range .TestGoFiles}} {{.}}{{end}}{{range .XTestGoFiles}} {{.}}{{end}}' ./... \
      | while read -r dir files; do
         if [ -z "$files" ]; then
            continue
         fi
         for name in $(cd "$dir" && grep -h -o '^func Fuzz[A-Za-z0-9_]*' $files | sed 's/^func //'); do
            echo "go test -run='^\$' -fuzz='^${name}\$' -fuzztime=${FUZZTIME} .${dir#"$PWD"}/"
         done
      done \
      | sort
}

if [ "${FUZZ}" = "list" ]; then
   fuzz_commands
   exit 0
fi

echo "-- Download modules"
go mod download


if [ "${FUZZ}" = "1" ]; then
   fuzz_commands | while read -r command; do
      echo "-- $command"
      eval "$command"
   done
   exit 0
fi

if [ "${COVERAGE}" = "1" ]; then
   echo "-- Run tests coverage"
   go test ./... --coverprofile=coverage.out --covermode=count
   go tool cover -html=coverage.out -o coverage.html
   exit 0
fi

if [ "${LINT}" != "1" ]; then
   echo "-- Run tests"
   go test ./...
   # -race require CGO_ENABLED, ensure it's not set and default is used.
   echo "-- Run tests with -race"
   CGO_ENABLED= go test -race ./... -short
fi

echo "Start lint Linux"
GOOS=linux GOARCH=amd64 golangci-lint run

echo "Start lint FreeBSD"
GOOS=freebsd GOARCH=amd64 golangci-lint run --build-tags noexec,nomeminfo,nozfs,nonetdev,nonetisr


echo "Start lint Windows"
GOOS=windows GOARCH=amd64 golangci-lint run

echo "Success"
