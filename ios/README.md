# Landline Voice (iOS)

Native SwiftUI companion app for Landline. Design source: `work/ios-voice-inbox/UI_DESIGN_SPEC.md`.

## Build for the Simulator

```sh
cd ios
xcodegen generate
xcodebuild -project LandlineVoice.xcodeproj -scheme LandlineVoice \
  -destination 'platform=iOS Simulator,name=iPhone 17 Pro,OS=26.5' \
  CODE_SIGNING_ALLOWED=NO build
```

## Install on a device

1. Copy `Config/Local.xcconfig.example` to `Config/Local.xcconfig`.
2. Set `DEVELOPMENT_TEAM` to your Apple Developer team ID. Set `LL_BUNDLE_ID` if the default bundle ID is not available to your team.
3. Run `xcodegen generate`, open `LandlineVoice.xcodeproj`, select your device and run.

## Pair

Open Landline on your Mac, make a pairing code, then scan the QR code or enter the server address and the 6 digits.
The app accepts `https://` addresses. `http://127.0.0.1` and `http://localhost` are accepted for Simulator tests.

## Entry points

- `landline://listen` opens the app with the microphone on (plus an inline typing field that cancels voice if you start typing).
- `landline://type` opens the app directly into the focused typing composer (no microphone).
- `landline://pair?url=<url>&code=<6 digits>` pairs the app.
- `landline://gate?id=<session_id>` opens an active Browser Gate verification session (CAPTCHA, 2FA/PIN, or macOS Passkey sheet) authenticated with the paired device token.
- `landline://home` opens the app with no action. The Live Activity uses it.
- `Listen` opens the app with the microphone on: Home Screen long press, Siri, the small Home Screen widget, the Lock Screen widget, and the `Listen` control (Action Button, Lock Screen corner, Control Center).
- `Type` opens directly into the focused text composer: Home Screen long press, Siri ("Type to Landline"), Home Screen/Lock Screen widget, and `Type` control.
- `Quick Record` (iOS 18 and later) records in the background, also on a locked iPhone: the `Quick Record` control, interactive widget, and the Siri phrase "Quick record in Landline". A Live Activity shows the timer and the transcript with `Cancel` and `Route`. A second press routes the recording.
- **iOS Share Sheet (`LandlineVoiceShare`):** Share photos, audio, videos, links, text, or files from any app into Landline.
- Settings, then Shortcuts, has a guide for each entry point.
