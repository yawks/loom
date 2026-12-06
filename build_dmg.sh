#!/usr/bin/env bash
set -euo pipefail

APP_NAME="Loom"
BUNDLE="${APP_NAME}.app"
DMG_NAME="${APP_NAME}.dmg"
BUILD_DIR="build/bin"
ARCH="${1:-$(uname -m)}" # universal | amd64 | arm64
[[ "$ARCH" == "x86_64" ]] && ARCH="amd64"

echo "==> Building ${APP_NAME} (darwin/${ARCH})..."
GOTOOLCHAIN=go1.26.6 wails build -platform "darwin/${ARCH}" -clean

APP_PATH="${BUILD_DIR}/${BUNDLE}"
if [[ ! -d "$APP_PATH" ]]; then
  echo "ERROR: ${APP_PATH} not found after build." >&2
  exit 1
fi

echo "==> Bundling Delta Chat engine..."
RESOURCES="${APP_PATH}/Contents/Resources"
mkdir -p "$RESOURCES"
if [[ "$ARCH" == "universal" ]]; then
  ENGINE_STAGE=$(mktemp -d)
  python3 scripts/install-deltachat.py --os darwin --arch arm64 --output "$ENGINE_STAGE/arm64"
  python3 scripts/install-deltachat.py --os darwin --arch amd64 --output "$ENGINE_STAGE/amd64"
  lipo -create "$ENGINE_STAGE/arm64" "$ENGINE_STAGE/amd64" -output "$RESOURCES/deltachat-rpc-server"
  rm "$ENGINE_STAGE/arm64" "$ENGINE_STAGE/amd64"
  rmdir "$ENGINE_STAGE"
else
  python3 scripts/install-deltachat.py --os darwin --arch "$ARCH" --output "$RESOURCES/deltachat-rpc-server"
fi
cp docs/deltachat-thirdparty.txt "$RESOURCES/DeltaChat-NOTICE.txt"
# Resource changes invalidate the signature emitted by Wails.
SIGN_IDENTITY="${LOOM_CODESIGN_IDENTITY:--}"
codesign --force --sign "$SIGN_IDENTITY" "$RESOURCES/deltachat-rpc-server"
codesign --force --deep --preserve-metadata=entitlements,requirements,flags --sign "$SIGN_IDENTITY" "$APP_PATH"

echo "==> Creating DMG..."
STAGING=$(mktemp -d)
trap 'rm -rf "$STAGING"' EXIT

cp -r "$APP_PATH" "$STAGING/"
ln -s /Applications "$STAGING/Applications"

# Remove existing DMG
rm -f "$DMG_NAME"

hdiutil create \
  -volname "$APP_NAME" \
  -srcfolder "$STAGING" \
  -ov \
  -format UDZO \
  "$DMG_NAME"

echo ""
echo "Done → ${DMG_NAME}"
echo "Install: open ${DMG_NAME}, drag ${BUNDLE} to Applications."
