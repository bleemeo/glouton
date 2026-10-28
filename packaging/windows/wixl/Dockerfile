#
# Image with wixl (GNOME msitools) used by generate_installer.sh to build the MSI.
# It builds natively on amd64 and arm64, so the MSI can be built on both.
#
# To use it, build your image:
# docker build -t glouton-wixl packaging/windows/wixl
#
# msitools is built from a pinned commit of its main branch because the last release
# (0.106) lacks features our installer needs: WixUI_InstallDir dialogs, SetProperty
# and util:ServiceConfig. Switch to a released version once one ships with them.
#
# hide-target.patch makes wixl honour CustomAction/@HideTarget, which keeps the
# registration key out of the MSI logs. Drop it once upstream supports it.
#

FROM debian:trixie-slim AS build

RUN apt-get update && \
    apt-get install -y --no-install-recommends \
        ca-certificates git meson ninja-build valac bison perl gettext pkg-config gcc libc6-dev \
        libglib2.0-dev libgsf-1-dev libgcab-dev libxml2-dev gobject-introspection libgirepository1.0-dev && \
    rm -rf /var/lib/apt/lists/*

ARG MSITOOLS_COMMIT=980dcc6ed5826a50e4a3d28db05bc45005ec0ec0

RUN git init /src && \
    cd /src && \
    git remote add origin https://gitlab.gnome.org/GNOME/msitools.git && \
    git fetch --depth 1 origin "${MSITOOLS_COMMIT}" && \
    git checkout FETCH_HEAD && \
    git submodule update --init --recursive --depth 1

COPY hide-target.patch /hide-target.patch

RUN cd /src && \
    git apply /hide-target.patch && \
    meson setup build --prefix=/usr && \
    ninja -C build && \
    DESTDIR=/out ninja -C build install

FROM debian:trixie-slim

RUN apt-get update && \
    apt-get install -y --no-install-recommends libglib2.0-0t64 libgsf-1-114 libgcab-1.0-0 libxml2 && \
    rm -rf /var/lib/apt/lists/*

COPY --from=build /out/usr /usr

# The extension directory name contains the msitools version, give it a stable path
# so generate_installer.sh can mount the Bleemeo bitmaps over the default ones.
RUN ln -s /usr/share/wixl-*/ext /usr/share/wixl-ext
