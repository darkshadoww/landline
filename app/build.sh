#!/bin/zsh
# Builds, signs and (with --notarize) notarizes the Landline CLI and Landline.app.
#
#   app/build.sh              signed with the Developer ID, Hardened Runtime, secure timestamp
#   app/build.sh --notarize   also: Apple notarization, stapled ticket, Gatekeeper check
#   app/build.sh --adhoc      no Developer ID (local testing only; Full Disk Access is lost at each rebuild)
#
# A Developer ID signature is what lets a Full Disk Access grant survive an update: macOS ties the grant to the
# signing identity and identifier, not to the file's hash.
# Settings: LANDLINE_SIGN_IDENTITY, LANDLINE_NOTARY_PROFILE (a `notarytool store-credentials` profile).
set -euo pipefail
cd "$(dirname "$0")/.."
IDENTITY=${LANDLINE_SIGN_IDENTITY:-$(security find-identity -v -p codesigning 2>/dev/null | sed -n 's/.*"\(Developer ID Application: [^"]*\)".*/\1/p' | head -n 1)}
if [[ ${1:-sign} != --adhoc && -z "$IDENTITY" ]]; then
  print -u2 -- "No Developer ID Application signing identity found. Pass --adhoc for local testing, or set LANDLINE_SIGN_IDENTITY."
  exit 1
fi
PROFILE=${LANDLINE_NOTARY_PROFILE:-landline-notary}
MODE=${1:-sign}
VERSION=$(sed -n 's/^const Version = "\(.*\)"/\1/p' internal/api/api.go)
BUILD_COMMIT=${LANDLINE_BUILD_COMMIT:-$(git rev-parse --short=12 HEAD 2>/dev/null || echo "dev")}
BUILD_TIME=$(date -u +"%Y-%m-%dT%H:%M:%SZ")
LDFLAGS="-s -w -X github.com/delty/landline/internal/api.BuildCommit=${BUILD_COMMIT} -X github.com/delty/landline/internal/api.BuildTime=${BUILD_TIME}"
OUT=dist/Landline.app
step(){ print -- "== $1"; }

step "build $VERSION ($BUILD_COMMIT)"
[[ -d dist ]] && rm -r dist
mkdir -p "$OUT/Contents/MacOS" "$OUT/Contents/Resources" bin
rm -f bin/landline
if [[ $MODE == --notarize || ${LANDLINE_UNIVERSAL:-0} == 1 ]]; then
  step "compile universal (arm64 + x86_64)"
  CGO_ENABLED=1 GOOS=darwin GOARCH=arm64 CC="clang -arch arm64" CGO_CFLAGS="-arch arm64" CGO_LDFLAGS="-arch arm64" go build -trimpath -ldflags "$LDFLAGS" -o dist/landline-arm64 ./cmd/landline
  CGO_ENABLED=1 GOOS=darwin GOARCH=amd64 CC="clang -arch x86_64" CGO_CFLAGS="-arch x86_64" CGO_LDFLAGS="-arch x86_64" go build -trimpath -ldflags "$LDFLAGS" -o dist/landline-amd64 ./cmd/landline
  lipo -create -output bin/landline dist/landline-arm64 dist/landline-amd64
  rm -f dist/landline-arm64 dist/landline-amd64
  cp bin/landline "$OUT/Contents/MacOS/landline"
  swiftc -O -target arm64-apple-macos13.0 -o dist/LandlineApp-arm64 app/Landline/main.swift -framework Cocoa -framework WebKit -framework Contacts -framework ApplicationServices
  swiftc -O -target x86_64-apple-macos13.0 -o dist/LandlineApp-amd64 app/Landline/main.swift -framework Cocoa -framework WebKit -framework Contacts -framework ApplicationServices
  lipo -create -output "$OUT/Contents/MacOS/LandlineApp" dist/LandlineApp-arm64 dist/LandlineApp-amd64
  rm -f dist/LandlineApp-arm64 dist/LandlineApp-amd64
  GATE_FW=(-framework AppKit -framework CoreGraphics -framework CoreMedia -framework CoreVideo -framework CoreImage -framework ImageIO -framework ScreenCaptureKit -framework ApplicationServices -framework UniformTypeIdentifiers)
  swiftc -O -target arm64-apple-macos13.0 -o dist/gate-arm64 app/GateDriver/main.swift "${GATE_FW[@]}"
  swiftc -O -target x86_64-apple-macos13.0 -o dist/gate-amd64 app/GateDriver/main.swift "${GATE_FW[@]}"
  lipo -create -output bin/landline-gate-driver dist/gate-arm64 dist/gate-amd64
  rm -f dist/gate-arm64 dist/gate-amd64
  cp bin/landline-gate-driver "$OUT/Contents/MacOS/landline-gate-driver"
  lipo -info bin/landline "$OUT/Contents/MacOS/LandlineApp" "$OUT/Contents/MacOS/landline-gate-driver"
else
  go build -trimpath -ldflags "$LDFLAGS" -o bin/landline ./cmd/landline
  cp bin/landline "$OUT/Contents/MacOS/landline"
  swiftc -O -o "$OUT/Contents/MacOS/LandlineApp" app/Landline/main.swift -framework Cocoa -framework WebKit -framework Contacts -framework ApplicationServices
  GATE_FW=(-framework AppKit -framework CoreGraphics -framework CoreMedia -framework CoreVideo -framework CoreImage -framework ImageIO -framework ScreenCaptureKit -framework ApplicationServices -framework UniformTypeIdentifiers)
  swiftc -O -o bin/landline-gate-driver app/GateDriver/main.swift "${GATE_FW[@]}"
  cp bin/landline-gate-driver "$OUT/Contents/MacOS/landline-gate-driver"
fi
[[ -f app/AppIcon.icns ]] && cp app/AppIcon.icns "$OUT/Contents/Resources/AppIcon.icns"
cat > "$OUT/Contents/Info.plist" <<P
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>CFBundleName</key><string>Landline</string>
<key>CFBundleIdentifier</key><string>com.landline.app</string>
<key>CFBundleExecutable</key><string>LandlineApp</string>
<key>CFBundleIconFile</key><string>AppIcon</string>
<key>CFBundlePackageType</key><string>APPL</string>
<key>CFBundleShortVersionString</key><string>$VERSION</string>
<key>CFBundleVersion</key><string>$VERSION</string>
<key>LandlineBuildCommit</key><string>$BUILD_COMMIT</string>
<key>LSMinimumSystemVersion</key><string>13.0</string>
<key>LSUIElement</key><true/>
<key>NSAppleEventsUsageDescription</key><string>Landline sends a text through Messages only when you allowed an agent to send and approved it.</string>
<key>NSContactsUsageDescription</key><string>Landline reads Contacts on your Mac to show sender names and only adds a contact when you approve it.</string>
<key>NSAppTransportSecurity</key><dict><key>NSAllowsLocalNetworking</key><true/></dict>
<key>CFBundleURLTypes</key><array><dict>
  <key>CFBundleURLName</key><string>com.landline.app</string>
  <key>CFBundleURLSchemes</key><array><string>landline</string></array>
</dict></array>
</dict></plist>
P

if [[ $MODE == --adhoc ]]; then
  step "ad-hoc signature (local testing only)"
  codesign --force --sign - bin/landline
  codesign --force --deep --sign - "$OUT"
  print "built $OUT (ad hoc)"; exit 0
fi

step "sign with: $IDENTITY"
security find-identity -v -p codesigning | grep -qF "$IDENTITY" || { print "signing identity not found in the Keychain. Use --adhoc, or set LANDLINE_SIGN_IDENTITY"; exit 1; }
sign(){ codesign --force --options runtime --timestamp --entitlements app/entitlements.plist --sign "$IDENTITY" "$@"; }
# Sign the bundled daemon with the app's own bundle identifier (com.landline.app) so macOS TCC
# grants (Full Disk Access, Contacts, Automation) given to Landline.app apply to the daemon and
# survive every automatic update. Standalone bin/landline keeps com.landline.cli.
sign --identifier com.landline.cli bin/landline
sign --identifier com.landline.app bin/landline-gate-driver
sign --identifier com.landline.app "$OUT/Contents/MacOS/landline"
sign --identifier com.landline.app "$OUT/Contents/MacOS/landline-gate-driver"
sign --identifier com.landline.app "$OUT"

step "verify signatures"
codesign --verify --strict --verbose=2 bin/landline
codesign --verify --deep --strict --verbose=2 "$OUT"
codesign -dv --verbose=2 "$OUT" 2>&1 | grep -E "Authority=Developer ID|TeamIdentifier|flags|Timestamp"

if [[ $MODE == --notarize ]]; then
  NOTARY_ARGS=(--keychain-profile "$PROFILE" --wait --timeout 20m)
  [[ -n "${LANDLINE_NOTARY_KEYCHAIN:-}" ]] && NOTARY_ARGS+=(--keychain "$LANDLINE_NOTARY_KEYCHAIN")
  step "notarize the app (Apple checks it; this takes a few minutes)"
  ditto -c -k --keepParent "$OUT" dist/Landline.zip
  xcrun notarytool submit dist/Landline.zip "${NOTARY_ARGS[@]}"
  xcrun stapler staple "$OUT"
  xcrun stapler validate "$OUT"
  step "notarize the CLI"
  ditto -c -k bin/landline dist/landline-cli.zip
  xcrun notarytool submit dist/landline-cli.zip "${NOTARY_ARGS[@]}"
  step "Gatekeeper (app)"
  spctl --assess --type execute --verbose=4 "$OUT"
  ditto -c -k --keepParent "$OUT" "dist/Landline-$VERSION.zip"   # the stapled app, ready to hand out

  step "package, sign, and notarize DMG"
  DMG_STAGE=dist/dmg-stage
  DMG_OUT="dist/Landline-$VERSION.dmg"
  rm -rf "$DMG_STAGE" "$DMG_OUT"
  mkdir -p "$DMG_STAGE"
  ditto "$OUT" "$DMG_STAGE/Landline.app"
  ln -s /Applications "$DMG_STAGE/Applications"
  hdiutil create -volname "Landline" -srcfolder "$DMG_STAGE" -ov -format UDZO "$DMG_OUT"
  rm -rf "$DMG_STAGE"
  codesign --force --timestamp --sign "$IDENTITY" "$DMG_OUT"
  xcrun notarytool submit "$DMG_OUT" "${NOTARY_ARGS[@]}"
  xcrun stapler staple "$DMG_OUT"
  xcrun stapler validate "$DMG_OUT"
  spctl --assess --type open --context context:primary-signature --verbose=4 "$DMG_OUT"

  shasum -a 256 "$DMG_OUT" "dist/Landline-$VERSION.zip" dist/landline-cli.zip | tee dist/SHA256SUMS
fi
print "built $OUT"
