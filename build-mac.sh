#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
APP_NAME="Llama Agent"
BIN_NAME="llama-agent"
BUNDLE_ID="com.llamaagent.desktop"
APP_BUNDLE="${ROOT_DIR}/${APP_NAME}.app"
ZIP_OUT="${ROOT_DIR}/Llama-Agent-macOS-arm64.zip"

if [[ "$(uname -s)" != "Darwin" ]]; then
    echo "Error: build-mac.sh must be run on macOS (Wails requires Xcode / Cocoa / WebKit SDK)." >&2
    exit 1
fi

echo "[1/3] Compiling ${BIN_NAME} for darwin/arm64..."
pushd "${ROOT_DIR}" >/dev/null
rm -rf "${APP_BUNDLE}" "${ZIP_OUT}"
mkdir -p "${APP_BUNDLE}/Contents/MacOS" "${APP_BUNDLE}/Contents/Resources"

GOOS=darwin GOARCH=arm64 CGO_ENABLED=1 \
    CGO_LDFLAGS="-framework UniformTypeIdentifiers" \
    go build -tags "desktop,production" -ldflags="-s -w" \
    -o "${APP_BUNDLE}/Contents/MacOS/${BIN_NAME}" .
popd >/dev/null

echo "[2/3] Creating ${APP_NAME}.app bundle and icon..."
ICON_SRC="${ROOT_DIR}/dist/pwa-512x512.png"
if [[ -f "${ICON_SRC}" ]] && command -v sips >/dev/null 2>&1 && command -v iconutil >/dev/null 2>&1; then
    ICONSET_DIR="$(mktemp -d)/AppIcon.iconset"
    mkdir -p "${ICONSET_DIR}"
    for size in 16 32 128 256 512; do
        sips -z "${size}" "${size}" "${ICON_SRC}" --out "${ICONSET_DIR}/icon_${size}x${size}.png" >/dev/null
        double=$((size * 2))
        if [[ ${double} -le 512 ]]; then
            sips -z "${double}" "${double}" "${ICON_SRC}" --out "${ICONSET_DIR}/icon_${size}x${size}@2x.png" >/dev/null
        else
            cp "${ICON_SRC}" "${ICONSET_DIR}/icon_${size}x${size}@2x.png"
        fi
    done
    iconutil -c icns "${ICONSET_DIR}" -o "${APP_BUNDLE}/Contents/Resources/AppIcon.icns"
    rm -rf "$(dirname "${ICONSET_DIR}")"
fi

cat > "${APP_BUNDLE}/Contents/Info.plist" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>CFBundleDevelopmentRegion</key>
    <string>en</string>
    <key>CFBundleExecutable</key>
    <string>${BIN_NAME}</string>
    <key>CFBundleIconFile</key>
    <string>AppIcon</string>
    <key>CFBundleIdentifier</key>
    <string>${BUNDLE_ID}</string>
    <key>CFBundleInfoDictionaryVersion</key>
    <string>6.0</string>
    <key>CFBundleName</key>
    <string>${APP_NAME}</string>
    <key>CFBundleDisplayName</key>
    <string>${APP_NAME}</string>
    <key>CFBundlePackageType</key>
    <string>APPL</string>
    <key>CFBundleShortVersionString</key>
    <string>1.0.0</string>
    <key>CFBundleVersion</key>
    <string>1.0.0</string>
    <key>LSMinimumSystemVersion</key>
    <string>11.0</string>
    <key>NSHighResolutionCapable</key>
    <true/>
    <key>NSAppTransportSecurity</key>
    <dict>
        <key>NSAllowsLocalNetworking</key>
        <true/>
        <key>NSAllowsArbitraryLoads</key>
        <true/>
    </dict>
</dict>
</plist>
EOF

echo "[3/3] Ad-hoc signing and zipping..."
codesign --force --deep --sign - "${APP_BUNDLE}"

pushd "${ROOT_DIR}" >/dev/null
ditto -c -k --sequesterRsrc --keepParent "${APP_NAME}.app" "${ZIP_OUT}"
popd >/dev/null

echo "Built:"
echo "  App bundle: ${APP_BUNDLE}"
echo "  Zip archive: ${ZIP_OUT}"
