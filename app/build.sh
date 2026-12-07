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
OUT=dist/Landline.app
step(){ print -- "== $1"; }

step "build $VERSION"
[[ -d dist ]] && rm -r dist
mkdir -p "$OUT/Contents/MacOS" "$OUT/Contents/Resources" bin
go build -trimpath -ldflags "-s -w" -o bin/landline ./cmd/landline
cp bin/landline "$OUT/Contents/MacOS/landline"
swiftc -O -o "$OUT/Contents/MacOS/LandlineApp" app/Landline/main.swift -framework Cocoa -framework WebKit -framework Contacts
cat > "$OUT/Contents/Info.plist" <<P
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>CFBundleName</key><string>Landline</string>
<key>CFBundleIdentifier</key><string>com.landline.app</string>
<key>CFBundleExecutable</key><string>LandlineApp</string>
<key>CFBundlePackageType</key><string>APPL</string>
<key>CFBundleShortVersionString</key><string>$VERSION</string>
<key>CFBundleVersion</key><string>$VERSION</string>
<key>LSMinimumSystemVersion</key><string>13.0</string>
<key>LSUIElement</key><true/>
<key>NSAppleEventsUsageDescription</key><string>Landline sends a text through Messages only when you allowed an agent to send and approved it.</string>
<key>NSContactsUsageDescription</key><string>Landline reads Contacts on your Mac to show sender names and only adds a contact when you approve it.</string>
<key>NSAppTransportSecurity</key><dict><key>NSAllowsLocalNetworking</key><true/></dict>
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
# The same identifier for the CLI inside and outside the app: one Full Disk Access grant covers both.
sign --identifier com.landline.cli bin/landline
sign --identifier com.landline.cli "$OUT/Contents/MacOS/landline"
sign --identifier com.landline.app "$OUT"

step "verify signatures"
codesign --verify --strict --verbose=2 bin/landline
codesign --verify --deep --strict --verbose=2 "$OUT"
codesign -dv --verbose=2 "$OUT" 2>&1 | grep -E "Authority=Developer ID|TeamIdentifier|flags|Timestamp"

if [[ $MODE == --notarize ]]; then
  step "notarize the app (Apple checks it; this takes a few minutes)"
  ditto -c -k --keepParent "$OUT" dist/Landline.zip
  xcrun notarytool submit dist/Landline.zip --keychain-profile "$PROFILE" --wait --timeout 20m
  xcrun stapler staple "$OUT"
  xcrun stapler validate "$OUT"
  step "notarize the CLI"
  ditto -c -k bin/landline dist/landline-cli.zip
  xcrun notarytool submit dist/landline-cli.zip --keychain-profile "$PROFILE" --wait --timeout 20m
  step "Gatekeeper"
  spctl --assess --type execute --verbose=4 "$OUT"
  ditto -c -k --keepParent "$OUT" "dist/Landline-$VERSION.zip"   # the stapled app, ready to hand out
  shasum -a 256 "dist/Landline-$VERSION.zip" dist/landline-cli.zip | tee dist/SHA256SUMS
fi
print "built $OUT"
