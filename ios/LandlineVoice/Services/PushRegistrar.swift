import Foundation
import UIKit
import UserNotifications

/// Manages Apple Push Notification service (APNs) registration and syncs the device token with Landline.
@MainActor
final class PushRegistrar {
    static let shared = PushRegistrar()

    private var currentToken: String?
    private var lastUploadedKey: String?
    private var requestedAutoPrompt = false

    /// True once an APNs token has been registered and uploaded to Landline.
    var isRegistered: Bool { lastUploadedKey != nil }

    private init() {}

    /// Detects whether this build is provisioned for APNs `sandbox` (Xcode/USB development) or `production` (TestFlight/App Store).
    static var apnsEnvironment: String {
        if let url = Bundle.main.url(forResource: "embedded", withExtension: "mobileprovision"),
           let data = try? Data(contentsOf: url),
           let raw = String(data: data, encoding: .isoLatin1) {
            if raw.contains("<key>aps-environment</key>") {
                if let range = raw.range(of: "<key>aps-environment</key>") {
                    let tail = raw[range.upperBound...].prefix(120)
                    if tail.contains("<string>production</string>") { return "production" }
                    if tail.contains("<string>development</string>") { return "sandbox" }
                }
            }
        }
        #if DEBUG
        return "sandbox"
        #else
        return "production"
        #endif
    }

    func registerForRemoteNotifications() {
        UIApplication.shared.registerForRemoteNotifications()
    }

    /// Registers with APNs immediately if already authorized, or requests notification authorization once when paired.
    func ensureRegistered(promptIfNotDetermined: Bool) async {
        let center = UNUserNotificationCenter.current()
        let settings = await center.notificationSettings()
        switch settings.authorizationStatus {
        case .authorized, .provisional, .ephemeral:
            UIApplication.shared.registerForRemoteNotifications()
        case .notDetermined:
            guard promptIfNotDetermined, !requestedAutoPrompt else { return }
            requestedAutoPrompt = true
            let granted = (try? await center.requestAuthorization(options: [.alert, .sound, .badge])) ?? false
            if granted {
                UIApplication.shared.registerForRemoteNotifications()
            }
        default:
            break
        }
    }

    func didRegister(deviceToken data: Data) {
        let hex = data.map { String(format: "%02x", $0) }.joined()
        guard !hex.isEmpty else { return }
        currentToken = hex
        Task {
            await uploadIfPossible(force: false)
        }
    }

    func sync(with client: LandlineClient) async {
        await ensureRegistered(promptIfNotDetermined: true)
        await upload(with: client, force: false)
    }

    private func uploadIfPossible(force: Bool) async {
        guard let client = try? LandlineClient.fromKeychain() else { return }
        await upload(with: client, force: force)
    }

    private func upload(with client: LandlineClient, force: Bool) async {
        guard let token = currentToken, !token.isEmpty else { return }
        let env = Self.apnsEnvironment
        let bundleID = Bundle.main.bundleIdentifier ?? "app.landline.voice"
        let key = "\(client.baseURL.absoluteString)|\(token)|\(env)"
        if !force, lastUploadedKey == key { return }
        do {
            try await client.registerPushToken(token, environment: env, bundleID: bundleID)
            lastUploadedKey = key
        } catch {
            // Will retry on next refresh.
        }
    }
}
