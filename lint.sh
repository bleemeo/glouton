#!/bin/sh

set -e

LINTER_VERSION=v2.15.0

USER_UID=$(id -u)

FUZZTIME=${FUZZTIME:-60s}

# Prints one "go test" command per fuzz test, each running it for $FUZZTIME.
fuzz_commands() {
   grep -r -o --include='*_test.go' --exclude-dir=.git --exclude-dir=node_modules '^func Fuzz[A-Za-z0-9_]*' . \
      | sed -E 's#^\./(.*/)?[^/]*_test\.go:func (Fuzz[A-Za-z0-9_]*)$#go test -run='"'"'^$'"'"' -fuzz='"'"'^\2$'"'"' -fuzztime='"${FUZZTIME}"' ./\1#' \
      | sort
}

case "$1" in
   "")
      ;;
   "coverage")
      COVERAGE=1
      ;;
   "lint")
      LINT=1
      ;;
   "fuzz")
      FUZZ=1
      FUZZ_COMMANDS=$(fuzz_commands)
      ;;
   "fuzz-list")
      fuzz_commands
      exit 0
      ;;
   "shell")
      OPEN_SHELL=1
      ;;
   *)
      echo "Usage: $0 [coverage|lint|fuzz|fuzz-list|shell]"
      echo "  coverage: run test coverage"
      echo "  lint: run linter only, skip tests"
      echo "  fuzz: run each fuzz test for \$FUZZTIME (default 60s), skip tests and linter"
      echo "  fuzz-list: print the commands run by fuzz"
      echo "  shell: open a shell inside linter container"
      exit 1
esac

if docker volume ls | grep -q glouton-buildcache; then
   GO_MOUNT_CACHE="-v glouton-buildcache:/go/pkg"
   GO_CACHE_PERSISTED=1
else
   GO_CACHE_PERSISTED=0
fi

# Cap the linter's heap. Loading and type-checking the whole dependency graph is what
# dominates the memory used, and without this the Go runtime lets the heap grow until the
# container gets OOM-killed (measured: >9 GiB, killed). Forcing the GC to work instead
# brings the peak back to ~7.3 GiB and lets the run complete, at the cost of some CPU.
# The linter set has almost no influence here: 87 linters peak at 7303 MiB, 29 at 7218 MiB.
LINTER_MEMORY_LIMIT="-e GOMEMLIMIT=5GiB -e GOGC=50"

DOCKER_RUN_EXTRA_OPTION=""
if [ "${OPEN_SHELL}" = "1" ]; then
   DOCKER_RUN_EXTRA_OPTION="-it"
fi

docker run --rm -e HOME=/go/pkg -e CGO_ENABLED=0 \
   -v $(pwd):/src -w /src ${GO_MOUNT_CACHE} \
   --entrypoint '' \
   -e LINT=$LINT -e COVERAGE=$COVERAGE -e OPEN_SHELL=$OPEN_SHELL \
   -e FUZZ=$FUZZ -e FUZZ_COMMANDS="$FUZZ_COMMANDS" \
   -e GO_CACHE_PERSISTED=$GO_CACHE_PERSISTED \
   -e GOOS -e GOARCH \
   -w /src \
   --tmpfs /src/webui/node_modules:exec \
   ${LINTER_MEMORY_LIMIT} ${DOCKER_RUN_EXTRA_OPTION} \
   golangci/golangci-lint:${LINTER_VERSION} \
   sh -euc "
      mkdir -p /go/pkg
      git config --global --add safe.directory /src
      if [ \"${OPEN_SHELL}\" = \"1\" ]; then
         exec bash
      fi
      if [ \"${COVERAGE}\" = \"1\" ]; then
         trap 'chown $USER_UID coverage.out coverage.html' EXIT
      fi
      if [ \"${FUZZ}\" = \"1\" ]; then
         trap 'find . -path ./webui/node_modules -prune -o -path \"*/testdata*\" -user 0 -exec chown $USER_UID {} +' EXIT
      fi
      sh lint_inner.sh
   "

