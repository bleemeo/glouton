# Outputs of glouton-inventory-privileged

What `bin/glouton-inventory-privileged` writes to
`/var/lib/glouton/inventory-privileged.out`, for `privileged_test.go`.

| File | Origin |
|---|---|
| `ubuntu2604-unattached.out` | Run on 2026-12-08 in an `ubuntu:26.04` container with `needrestart` and `ubuntu-pro-client` installed: Ubuntu Pro not attached, no systemd hence no service to restart. |
| `rocky9.out` | Run on 2026-12-08 in a `rockylinux/rockylinux:9` container with `dnf-utils` and `kpatch` installed: no systemd, no patch module. |
| `ubuntu-attached.out` | **Written by hand**: the batch output of needrestart as its documentation gives it, `pro status --format json` of an attached machine (trimmed), and `canonical-livepatch status --format json` (trimmed), whose state of the patches is `patchState`. |
| `rocky-kpatch.out` | **Written by hand**: `needs-restarting -s` (one unit per line) and `kpatch list` with a loaded module. |

The hand-written ones are to be replaced by outputs from real hosts: an Ubuntu server
attached to Ubuntu Pro with Livepatch, a Rocky or RHEL server with kpatch. Neither runs in a
container: Livepatch is a snap, and needs-restarting -s asks systemd over D-Bus (dnf5 fails
without it, Fedora 43 container, 2026-12-08).
