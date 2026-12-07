# Inventories of real hosts

Each directory holds what the inventory collector reads on a host, as collected there on
2026-11-28:

- `root/`: the host's files the collector reads (os-release, the dpkg status or a marker of
  the rpm database, apt's lists, dnf's locks and cache, the reboot flag);
- `commands/<name>.out` and `<name>.exit`: the output and exit code of each command the
  collector runs, run as an ordinary user with `LC_ALL=C` (127: not installed);
- `expected.json`: the document the collector builds from them.

`TestRealHosts` (`real_test.go`) collects each of them and compares the result with
`expected.json`. After a change of the collector, check the difference, then rewrite them with:

```sh
go test ./inventory/ -run TestRealHosts -update
```

## Hosts

| Directory | Host |
|---|---|
| `ubuntu2604` | Ubuntu 26.04, a Bleemeo server, with Docker CE's and Bleemeo's repositories |
| `debian13` | `debian:trixie` container (amd64) |
| `rocky8` | `rockylinux/rockylinux:8` container (aarch64), dnf4, Berkeley DB rpm database |
| `rocky9` | `rockylinux/rockylinux:9` container (aarch64), dnf4 |
| `fedora43` | `fedora:43` container (aarch64), dnf5 |

Each container was given what a server has and an image has not: a held or locked package
(`tzdata`, `openssl-libs`), a package built locally (`local-tool`), on Rocky a package from
EPEL with EPEL then disabled (`htop`), and a kernel package. They are kept whole: they hold
nothing but public packages.

## Anonymization

The Ubuntu host is a Bleemeo server: its package list would be a map of it. Only a sample of
public packages is kept (libc, OpenSSL, systemd, apt, the kernels, update-notifier, Docker and
Glouton), with their lines of `apt list`, `extended_states` and the reboot flag; no hostname,
user or other package remains. The `Packages` index of its two third-party repositories was
not collected: it is rebuilt from the installed versions, which `apt list` shows these
repositories provide.

## Worth knowing

- The repository ids made of 32 hexadecimal digits (Fedora, Rocky 9) are those of the
  repository the container image was built with; Rocky 8's dnf leaves them empty.
- In a container, the running kernel is the Docker VM's: the tests set it to the newest
  installed kernel, as on a host up to date.
