#!/usr/bin/env bash
set -euo pipefail

# Required by current mautrix when using Wails-compatible Go 1.26.
export GOEXPERIMENT="${GOEXPERIMENT:+${GOEXPERIMENT},}jsonv2"

APP_NAME="Loom"
BUNDLE="${APP_NAME}.app"
DMG_NAME="${APP_NAME}.dmg"
BUILD_DIR="build/bin"
ARCH="${1:-$(uname -m)}" # universal | amd64 | arm64
[[ "$ARCH" == "x86_64" ]] && ARCH="amd64"

APP_PATH="${BUILD_DIR}/${BUNDLE}"
BUILD_LOG=$(mktemp)
STAGING=""
trap 'rm -f "$BUILD_LOG"; if [[ -n "$STAGING" ]]; then rm -rf "$STAGING"; fi' EXIT

echo "==> Building ${APP_NAME} (darwin/${ARCH})..."
if GOTOOLCHAIN=go1.26.6 wails build -platform "darwin/${ARCH}" -clean 2>&1 | tee "$BUILD_LOG"; then
  :
else
  BUILD_STATUS=$?
  # Wails 2.13 signs the executable with --deep after packaging. codesign can
  # discover its own temporary file as a nested component and reject it.
  # Recover only this precise post-build failure, never a compilation error.
  SIGN_TEMP="${APP_PATH}/Contents/MacOS/${APP_NAME}.cstemp"
  if grep -Fq 'codesign failed:' "$BUILD_LOG" &&
     grep -Fq "In subcomponent: " "$BUILD_LOG" &&
     grep -Fq "/${APP_NAME}.cstemp" "$BUILD_LOG" &&
     [[ -x "${APP_PATH}/Contents/MacOS/${APP_NAME}" ]]; then
    echo "==> Recovering Wails temporary-file signing failure..."
    rm -f "$SIGN_TEMP"
    codesign --force --sign - "$APP_PATH"
  else
    exit "$BUILD_STATUS"
  fi
fi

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
codesign --verify --deep --strict "$APP_PATH"

echo "==> Creating DMG..."
STAGING=$(mktemp -d)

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
