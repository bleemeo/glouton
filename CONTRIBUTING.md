## Build cache (optional)

Enable the cache to speed-up build and lint.

```sh
docker volume create glouton-buildcache
```

## Test and Develop

To build binary you may use the `build.sh` script. For example to only build Glouton
for your current architecture:

```sh
./build.sh single-target
```

This will build a (Linux) Glouton that you can run

```sh
./dist/glouton_linux_YOUR-ARCH/glouton
```

This also build a Docker image (tagged glouton:latest). You might need to re-tag is to use it with your existing
docker-compose:

```
docker tag glouton:latest bleemeo/bleemeo-agent:proposed
```

### Developing on MacOS

If you can't run `./dist/glouton_linux_YOUR-ARCH/glouton` because it is a Linux binary, you can simply run `go run .`.

Glouton auto-detects the Docker Desktop and Colima socket paths used
on macOS, so containers running in Docker Desktop's Linux VM appear
in the panel without extra configuration. If you run Docker through
a non-standard socket path, point glouton at it explicitly:

```sh
export GLOUTON_CONTAINER_RUNTIME_DOCKER_ADDRESSES="unix:///path/to/docker.sock"
```

### Linters

Glouton uses golangci-lint as linter. You may run it with:

```sh
./lint.sh
```

#### Developing the local UI

When working on the JavaScript rebuilding the Javascript bundle could be slow
and will use minified JavaScript file which are harder to debug.

To avoid this, you may want to run and use webpack-dev-server which will serve non-minified
JavaScript file and rebuild the JavaScript bundle on the file. When doing a change in
any JavaScript files, you will only need to refresh the page on your browser.

To run with this configuration, start webpack-dev-server:

```sh
  docker run --rm -ti -u $UID -e HOME=/tmp/home \
    -v $(pwd):/src -w /src/webui \
    -p 127.0.0.1:3015:3015 \
    $(docker build -q --target base_builder webui) \
    sh -c "
    pnpm install --frozen-lockfile --ignore-scripts && \
    pnpm start
    "
```

Then tell Glouton to use JavaScript file from webpack-dev-server:

```sh
export GLOUTON_WEB_STATIC_CDN_URL=http://localhost:3015/src/index.ts
./glouton
```

Glouton uses eslint as linter. You may run it with:

```sh
(cd webui; pnpm run lint)
```

Glouton uses prettier too. You may run it with:

```sh
(cd webui; pnpm run prettify)
```

### Developing the Windows installer

`packaging/windows` contains three folders:

- `installer` contains the WiX sources of the MSI installer. They are built with
  [wixl](https://gitlab.gnome.org/GNOME/msitools) (GNOME msitools), a WiX-like compiler that runs on Linux,
  so they use the WiX v3 document layout (`<Product>` root, `TARGETDIR` directory tree) and only the WiX
  features wixl supports. The standard dialogs (Welcome, Browse, Progress...) come from wixl's UI extension.
  `installer/customaction` contains the C sources of the DLL custom actions: one writes the credentials, the other
  runs the install and uninstall scripts and `sc.exe` without a console window.
- `wixl` contains the Dockerfile of the image with wixl, built from a pinned msitools commit, and the mingw-w64
  compiler that builds the custom action DLLs.
- `chocolatey` contains a [Chocolatey](https://docs.chocolatey.org/en-us/) project.

`build.sh` builds the MSI and the Chocolatey package when the Windows binary is built, on amd64 and arm64
(Linux or macOS with Docker):

```sh
GOOS=windows GOARCH=amd64 ./build.sh skip-test
```

Without `GOARCH=amd64` on an arm64 host, the binary and the MSI are built for Windows arm64. This MSI is
named `glouton_<version>_arm64.msi` and is for testing only. The Chocolatey package is only built on amd64
hosts, because the `chocolatey/choco` image is amd64-only.

To inspect an MSI, use the msitools commands of the same image, for instance:

```sh
docker build -t glouton-wixl packaging/windows/wixl
docker run --rm -v "$(pwd)/dist:/dist" glouton-wixl msiinfo export /dist/glouton_<version>.msi CustomAction
mkdir -p dist/tables
docker run --rm --user "$(id -u):$(id -g)" -v "$(pwd)/dist:/dist" -w /dist/tables glouton-wixl msidump -t -d /dist/tables /dist/glouton_<version>.msi
```

## Build a release

Our release version will be set from the current date.

The release build will

* Build the local UI written in ReactJS using pnpm and webpack.
* Compile the Go binary for supported systems
* Build Docker image using Docker buildx
* Build a Windows installer (MSI) using wixl

A builder needs to be created to build multi-arch images if it doesn't exist.

```sh
docker buildx create --name glouton-builder
```

### Test release

To do a test release, run:

```sh
export GLOUTON_VERSION="$(date -u +%y.%m.%d.%H%M%S)"
export GLOUTON_BUILDX_OPTION="--builder glouton-builder -t glouton:latest --load"

./build.sh
unset GLOUTON_VERSION GLOUTON_BUILDX_OPTION
```

The release files are created in the `dist/` folder and a Docker image named `glouton:latest` is built.

### Production release

For production releases, you will want to build the Docker image for multiple architecture, which requires to
push the image into a registry. Set image tags ("-t" options) to the wanted destination and ensure you
are authorized to push to the destination registry:

```sh
export GLOUTON_VERSION="$(date -u +%y.%m.%d.%H%M%S)"
export GLOUTON_BUILDX_OPTION="--builder glouton-builder --platform linux/amd64,linux/arm64/v8,linux/arm/v7 -t glouton:latest -t glouton:${GLOUTON_VERSION} --push"

./build.sh
unset GLOUTON_VERSION GLOUTON_BUILDX_OPTION
```

## Run Glouton

On Linux amd64, after building the release you may run it with:

```sh
./dist/glouton_linux_amd64/glouton
```

Before running the binary, you may want to configure it with:

- (optional) Configure your credentials for Bleemeo Cloud platform:

```sh
export GLOUTON_BLEEMEO_ACCOUNT_ID=YOUR_ACCOUNT_ID
export GLOUTON_BLEEMEO_REGISTRATION_KEY=YOUR_REGISTRATION_KEY
```

- (optional) If the Bleemeo Cloud platform is running locally:

```sh
export GLOUTON_BLEEMEO_API_BASE=http://localhost:8000
export GLOUTON_BLEEMEO_MQTT_HOST=localhost
export GLOUTON_BLEEMEO_MQTT_PORT=1883
export GLOUTON_BLEEMEO_MQTT_SSL=False
```

### Local metric history (TSDB)

When the Bleemeo connector is disabled, Glouton enables an embedded
Prometheus TSDB by default so the local UI can serve historical data
across restarts. Files are stored under `${state_directory}/tsdb` (so
`/var/lib/glouton/tsdb` on a packaged install, or the working directory
during `go run`).

To force the behavior either way, set `agent.local_store.enable` in the
config or use the env var:

```sh
export GLOUTON_AGENT_LOCAL_STORE_ENABLE=true   # always on
export GLOUTON_AGENT_LOCAL_STORE_ENABLE=false  # always off
```

Retention defaults to 15 days; tune it via `agent.local_store.retention`
(any Go duration string, e.g. `7d`, `720h`).

The capability is exposed at `GET /data/store-info` so the UI can decide
which time-range buttons are meaningful given how far back data actually
goes:

```json
{ "persistent": true, "retention_seconds": 1296000, "oldest_point_ms": 1777925810000 }
```

If the configured path is not writable, Glouton logs a warning and
continues without persistence — the agent does not fail to start.

## Advanced testing

### Benchmark

Glouton have few benchmark. You might run and test for regression with:

```
# You might want to limit to specific package or test, depending on you use case
go test -run='^$' -bench=. -count=10 -benchmem ./... > bench-old.txt

# Apply your changes (run normal test to ensure the change is valid) and re-run benchmark:
go test -run='^$' -bench=. -count=10 -benchmem ./... > bench-new.txt

# Show diff between benchmark:
go run golang.org/x/perf/cmd/benchstat@latest bench-old.txt bench-new.txt
```

### Fuzzing

Glouton has a few fuzz tests. `go test` runs them on their seed inputs only: searching for new inputs needs a
dedicated run for each fuzz test.

`./lint.sh fuzz` runs each fuzz test for 60 seconds, in the linter container. Set `FUZZTIME` to change the duration,
e.g. `FUZZTIME=10m ./lint.sh fuzz`. It stops at the first failure and writes the failing input in `testdata/fuzz/`
of the package: commit it with the fix, `go test` then runs it like a seed.

To run only some of them, e.g. after a change in Zabbix, `./lint.sh fuzz-list` prints the commands `./lint.sh fuzz`
runs:

```
$ ./lint.sh fuzz-list
go test -run='^$' -fuzz='^FuzzLabelsRoundTrip$' -fuzztime=60s ./types/
go test -run='^$' -fuzz='^FuzzSplitData$' -fuzztime=60s ./zabbix/
go test -run='^$' -fuzz='^FuzzTextToLabelsNoCrash$' -fuzztime=60s ./types/
```

## Advanced debugging

During some debugging workflow, you might need a Glouton binary with debug symbols,
`./build.sh debug` does it.

For example, to analyze the state (goroutines, values of variables, ...) from a Glouton running
on some server (e.g. you can't start glouton in debug from your VS code):

* Build Glouton with debug:
```
./build.sh debug

# You might even want to build with optimization skipped. Optimization could cause
# local variable to be unavailable ("unreadable could not find loclist entry" from debugger).
# This is due to variable being omitted / stored in processor register. Build without optimization to
# help debugging
./build.sh debug no-optimize
```

* Install Glouton on the server, likely using the `./dist/glouton*.deb`
* Take a core dump of the glouton, on the server (gcore is included in gdb package):
```
gcore $(pgrep -x glouton)
```

* alternative: if you want to get the core dump when Glouton crash (panic), you need:
  * Configure `GOTRACEBACK=crash`, for example for Glouton run by systemd:
    ```
    # systemctl edit glouton.service
    [Service]
    Environment="GOTRACEBACK=crash"
    ```
  * Restart Glouton (`systemctl restart glouton.service`)
  * Attach gdb to the running process: `gdb attach $(pgrep -x glouton) -ex continue`
  * In gdb, type "continue"
  * Reproduce the crash, GDB will show that process "received signal SIGSEGV" or "SIGABRT"
  * type "generate-core-file core", it will produce a core file in current folder
  * You can quit gdb. Don't generate core-file for sub-sequent signal (a SIGABRT will be procuded after the SIGSEGV)

* Copy the produced core file to your VS code
* In VS code, create a launch.json with:
```
{
    "version": "0.2.0",
    "configurations": [
        {
            "name": "Debug Core file for Linux arm64",
            "type": "go",
            "request": "launch",
            "mode": "core",
            "program": "./dist/glouton_linux_arm64_v8.0/glouton",
            "coreFilePath": "./core",
            "substitutePath": [
                {
                    "to": "/usr/local/go",
                    "from": "${env:GOROOT}"
                },
                {
                    "to": "/go/pkg/mod",
                    "from": "${env:GOPATH}/pkg/mod"
                },
                {
                    "to": "/src",
                    "from": "${workspaceFolder}"
                }
            ]
        }
    ]
}
```

* Finally start this debug target in VS code, you can inspect the full state of this Glouton.


It's also possible to use command line, and run them from the goreleaser image. This avoid the needs for
a substitudePath configuration:

```
./build.sh shell

-- Example: runing delve debugger
go run github.com/go-delve/delve/cmd/dlv@latest core dist/glouton_linux_arm64_v8.0/glouton core

-- Example: ruuning Golang viewcore, which had option like "breakdown" to view what consum memory
go run golang.org/x/debug/cmd/viewcore@latest core --exe dist/glouton_linux_arm64_v8.0/glouton
```
