#
# Image with wixl (GNOME msitools) used by generate_installer.sh to build the MSI.
# It builds natively on amd64 and arm64, so the MSI can be built on both.
#
# To use it, build your image:
# docker build -t glouton-wixl packaging/windows/wixl
#
# msitools is built from a pinned commit of its main branch because the last release
# (0.106) lacks features our installer needs: WixUI_InstallDir dialogs and SetProperty.
# Switch to a released version once one ships with them.
#
# hide-target.patch makes wixl honour CustomAction/@HideTarget, which keeps the
# registration key out of the MSI logs. Drop it once upstream supports it.
#
# empty-tables.patch makes wixl write two tables even empty, like WiX: Signature when there
# are searches (AppSearch), without which the AppSearch of the InstallDir registry search
# fails with error 2228 on Windows, and ListBox with the UI, without which a repair from the
# UI fails with error 2205. Drop it once upstream does the same.
#
# The base image is pinned by digest so the toolchain building wixl only changes with a commit.
#
# The image also has the mingw-w64 compiler, generate_installer.sh uses it to build the
# custom action DLLs of the installer (installer/customaction).
#

ARG DEBIAN_IMAGE=debian:trixie-slim@sha256:89c1ea91e897f0fe0a3731595330bc45b8bdef4047464a07116f891a94054b31

FROM ${DEBIAN_IMAGE} AS build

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

COPY hide-target.patch empty-tables.patch /

RUN cd /src && \
    git apply /hide-target.patch /empty-tables.patch && \
    meson setup build --prefix=/usr && \
    ninja -C build && \
    DESTDIR=/out ninja -C build install

FROM ${DEBIAN_IMAGE}

RUN apt-get update && \
    apt-get install -y --no-install-recommends libglib2.0-0t64 libgsf-1-114 libgcab-1.0-0 libxml2 \
        gcc-mingw-w64-x86-64-win32 && \
    rm -rf /var/lib/apt/lists/*

COPY --from=build /out/usr /usr

# The extension directory name contains the msitools version, give it a stable path
# so generate_installer.sh can mount the Bleemeo bitmaps over the default ones.
RUN ln -s /usr/share/wixl-*/ext /usr/share/wixl-ext
