#!/usr/bin/env bash

set -eu

# The MSI is built with wixl (GNOME msitools), which runs natively on amd64 and arm64 hosts.
# See "Developing the Windows installer" in CONTRIBUTING.md for the arm64 MSI.

shopt -s nullglob
BINARIES=(dist/glouton_windows_*/glouton.exe)

if [ ${#BINARIES[@]} -ne 1 ]
then
    echo "!!! Expected exactly one Windows executable in dist/, found ${#BINARIES[@]}. Please run ./build.sh to generate Windows installer"
    exit 1
fi

BINARY="${BINARIES[0]}"
VERSION=$(cat dist/VERSION)

case "${BINARY}" in
    dist/glouton_windows_amd64*)
        WIXL_ARCH=x64
        MSI_NAME="glouton_${VERSION}.msi"
        ;;
    dist/glouton_windows_arm64*)
        # Developer only: the auto-upgrade script and Chocolatey only use glouton_${VERSION}.msi.
        WIXL_ARCH=arm64
        MSI_NAME="glouton_${VERSION}_arm64.msi"
        ;;
    *)
        echo "!!! Unsupported Windows executable ${BINARY}"
        exit 1
        ;;
esac

# Like WiX, drop the leading zeros of each version field (26.10.27.082634 -> 26.10.27.82634).
MSI_VERSION=$(echo "${VERSION}" | awk 'BEGIN { FS = OFS = "." } { for (i = 1; i <= NF; i++) $i += 0; print }')

WORK_PATH="$(pwd)/work"
INSTALLER_PATH="${WORK_PATH}/installer"
CHOCOLATEY_PATH="${WORK_PATH}/chocolatey"

mkdir -p "${WORK_PATH}"
cp -r packaging/windows/installer packaging/windows/chocolatey "${WORK_PATH}"

# Create MSI package.
cp "${BINARY}" "${INSTALLER_PATH}/assets/glouton.exe"

WIXL_IMAGE=$(docker build -q packaging/windows/wixl)
WIXL_RUN=(docker run --rm --user "$(id -u):$(id -g)" -v "${INSTALLER_PATH}:/installer" -w /installer)

# The custom action DLLs are x64 for both MSIs: Debian has no arm64 Windows compiler and the arm64 MSI is for testing only.
# --no-insert-timestamp and --disable-auto-image-base (the automatic base depends on the output path) keep the DLLs
# the same for the same sources.
for CUSTOM_ACTION in write_credentials quiet_exec
do
    "${WIXL_RUN[@]}" "${WIXL_IMAGE}" \
        x86_64-w64-mingw32-gcc -shared -O2 -Wall -Wextra -Werror -s -Wl,--no-insert-timestamp,--disable-auto-image-base \
            -o "assets/${CUSTOM_ACTION}.dll" "customaction/${CUSTOM_ACTION}.c" -lmsi
done

# The Bleemeo bitmaps are mounted over the ones of the UI extension shipped with wixl.
"${WIXL_RUN[@]}" \
    -v "${INSTALLER_PATH}/assets/banner.bmp:/usr/share/wixl-ext/ui/bitmaps/bannrbmp.bmp:ro" \
    -v "${INSTALLER_PATH}/assets/dialog.bmp:/usr/share/wixl-ext/ui/bitmaps/dlgbmp.bmp:ro" \
    "${WIXL_IMAGE}" \
    wixl -a "${WIXL_ARCH}" --ext ui -D AssetsPath=assets/ -D Version="${MSI_VERSION}" -o glouton.msi \
        product.wxs ui.wxs credentials.wxs

cp "${INSTALLER_PATH}/glouton.msi" "dist/${MSI_NAME}"

# Create chocolatey package.
if [ "${WIXL_ARCH}" = "x64" ] && [ "$(docker version --format '{{.Server.Arch}}')" = "amd64" ]
then
    cp "${INSTALLER_PATH}/glouton.msi" "${CHOCOLATEY_PATH}/tools"

    sed -e "s/<version>1.2.3.4<\/version>/<version>${VERSION}<\/version>/" packaging/windows/chocolatey/glouton.nuspec > "${CHOCOLATEY_PATH}/glouton.nuspec"

    docker run --rm -v "${CHOCOLATEY_PATH}:/root/glouton" chocolatey/choco sh -c "cd glouton && choco pack"

    cp "${CHOCOLATEY_PATH}"/*.nupkg dist
elif [ "${WIXL_ARCH}" = "x64" ]
then
    echo "(i) skipping Chocolatey package since the chocolatey/choco image only runs on amd64"
fi

rm -rf "${WORK_PATH}"
