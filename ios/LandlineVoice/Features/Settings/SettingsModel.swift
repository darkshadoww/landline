import SwiftUI
import Observation
import UserNotifications
import WidgetKit

/// Vocabulary, speech settings and shortcut status for the Settings screens.
@MainActor
@Observable
final class SettingsModel {
    @ObservationIgnored unowned let session: PairedSession

    private(set) var vocab = Vocab()
    private(set) var loaded = false
    private(set) var controlInstalled = false
    private(set) var notificationStatus: UNAuthorizationStatus = .notDetermined
    private(set) var dismissedUpdateSig: String = UserDefaults.standard.string(forKey: "landline.dismissed_ios_update") ?? ""
    var error: LandlineError?

    var notificationsGranted: Bool {
        switch notificationStatus {
        case .authorized, .provisional, .ephemeral: return true
        default: return false
        }
    }

    var notificationsDenied: Bool {
        notificationStatus == .denied
    }

    init(session: PairedSession) {
        self.session = session
    }

    // MARK: Derived

    var corrections: [Correction] {
        vocab.corrections.sorted { ($0.hits ?? 0, $0.updatedAt ?? "") > ($1.hits ?? 0, $1.updatedAt ?? "") }
    }

    var terms: [VocabTerm] {
        vocab.terms.sorted { ($0.hits ?? 0, $0.updatedAt ?? "") > ($1.hits ?? 0, $1.updatedAt ?? "") }
    }

    var providers: [ProviderInfo] { session.status?.providers ?? [] }

    /// `auto` or a provider id.
    var selectedProvider: String {
        let value = (session.status?.config.provider ?? "").lowercased()
        return value.isEmpty ? "auto" : value
    }

    /// The label of the engine in use. With `auto`, this is the effective provider.
    var modelLabel: String {
        let id = selectedProvider == "auto" ? (session.status?.effectiveProvider ?? "") : selectedProvider
        return providers.first { $0.id == id }?.label ?? (id.isEmpty ? "Auto" : id)
    }

    var autoLearn: Bool { session.status?.config.autoLearn ?? true }
    var browserGateEnabled: Bool { session.browserGateEnabled }
    var activeGateSessions: [BrowserGateSessionInfo] { session.activeGateSessions }

    func setBrowserGateEnabled(_ enabled: Bool) async {
        do {
            _ = try await session.client.setBrowserGateEnabled(enabled)
            await session.refresh()
            if enabled {
                await requestNotificationsIfNotDetermined()
            }
            error = nil
        } catch {
            fail(error)
        }
    }

    func refreshNotificationsPermission() async {
        let s = await UNUserNotificationCenter.current().notificationSettings()
        notificationStatus = s.authorizationStatus
    }

    func requestNotificationsPermission() async {
        let granted = (try? await UNUserNotificationCenter.current().requestAuthorization(options: [.alert, .sound, .badge])) ?? false
        await refreshNotificationsPermission()
        if granted || notificationsGranted {
            PushRegistrar.shared.registerForRemoteNotifications()
        }
    }

    func requestNotificationsIfNotDetermined() async {
        await refreshNotificationsPermission()
        guard notificationStatus == .notDetermined else { return }
        await requestNotificationsPermission()
    }

    var appVersion: String {
        (Bundle.main.infoDictionary?["CFBundleShortVersionString"] as? String) ?? "0.1.0"
    }

    var appBuild: String {
        (Bundle.main.infoDictionary?["CFBundleVersion"] as? String) ?? "1"
    }

    var iosUpdate: IOSUpdateInfo? { session.status?.iosUpdate }

    var updateAvailable: Bool {
        guard let info = iosUpdate else { return false }
        if let latest = info.latestVersion, !latest.isEmpty {
            let cmp = latest.compare(appVersion, options: .numeric)
            if cmp == .orderedDescending { return true }
            if cmp == .orderedAscending { return false }
        }
        if let latestBuild = info.latestBuild.flatMap(Int.init),
           let curBuild = Int(appBuild),
           latestBuild > curBuild {
            return true
        }
        return false
    }

    var updateURL: URL? {
        guard let info = iosUpdate else { return nil }
        for raw in [info.testflightUrl, info.releaseUrl] {
            if let raw, !raw.isEmpty, let url = URL(string: raw) { return url }
        }
        return nil
    }

    var testFlightURL: URL {
        updateURL ?? URL(string: "https://testflight.apple.com/join/DXfap1Ku")!
    }

    /// Deep-link variant (`itms-beta://`) so tapping Update jumps straight into the TestFlight app
    /// instead of bouncing through Safari.
    var directTestFlightURL: URL? {
        let web = testFlightURL
        guard var comps = URLComponents(url: web, resolvingAgainstBaseURL: false),
              comps.host?.lowercased() == "testflight.apple.com" else {
            return nil
        }
        comps.scheme = "itms-beta"
        return comps.url
    }

    var currentUpdateSignature: String? {
        guard updateAvailable, let info = iosUpdate else { return nil }
        return "\(info.latestVersion ?? appVersion):\(info.latestBuild ?? "")"
    }

    var showHomeUpdateBanner: Bool {
        guard updateAvailable, let sig = currentUpdateSignature else { return false }
        return dismissedUpdateSig != sig
    }

    func dismissHomeUpdateBanner() {
        guard let sig = currentUpdateSignature else { return }
        dismissedUpdateSig = sig
        UserDefaults.standard.set(sig, forKey: "landline.dismissed_ios_update")
    }

    /// Opens TestFlight directly (`itms-beta://`), falling back to the HTTPS TestFlight page if needed.
    func openTestFlightUpdate() {
        let fallback = testFlightURL
        guard let direct = directTestFlightURL else {
            UIApplication.shared.open(fallback)
            return
        }
        UIApplication.shared.open(direct, options: [:]) { opened in
            if !opened {
                Task { @MainActor in
                    UIApplication.shared.open(fallback)
                }
            }
        }
    }

    var latestBuildLabel: String? {
        guard let b = iosUpdate?.latestBuild?.trimmingCharacters(in: .whitespacesAndNewlines), !b.isEmpty else {
            return nil
        }
        return "Build \(b)"
    }

    /// Posts at most one local notification per new TestFlight build if the user already granted notification permission.
    func notifyUpdateIfNeeded() {
        guard updateAvailable, let info = iosUpdate else { return }
        let sig = "\(info.latestVersion ?? appVersion):\(info.latestBuild ?? "")"
        let key = "landline.notified_ios_update"
        guard UserDefaults.standard.string(forKey: key) != sig else { return }
        let label = latestBuildLabel ?? "A new build"
        Task {
            let center = UNUserNotificationCenter.current()
            let settings = await center.notificationSettings()
            guard settings.authorizationStatus == .authorized || settings.authorizationStatus == .provisional else {
                return
            }
            let content = UNMutableNotificationContent()
            content.title = "Landline update available"
            content.body = "\(label) is ready in TestFlight."
            content.sound = .default
            let req = UNNotificationRequest(identifier: "landline.ios.update.\(sig)", content: content, trigger: nil)
            if (try? await center.add(req)) != nil {
                UserDefaults.standard.set(sig, forKey: key)
            }
        }
    }

    var keyStatusSummary: String {
        if providers.contains(where: { $0.id.hasPrefix("deepgram") && $0.configured }) {
            return "Deepgram ready"
        }
        if providers.contains(where: { $0.id.hasPrefix("openai") && $0.configured }) {
            return "OpenAI ready"
        }
        if providers.contains(where: { $0.id.hasPrefix("gemini") && $0.configured }) {
            return "Gemini ready"
        }
        return "Set up"
    }

    // MARK: Load

    func load() async {
        // The control query can take some seconds. It must not delay the vocabulary.
        Task { await refreshControl() }
        Task { await refreshNotificationsPermission() }
        do {
            vocab = try await session.client.vocab()
            loaded = true
            error = nil
            if session.status == nil { await session.refresh() }
        } catch {
            fail(error)
        }
    }

    /// True when the Landline control is in Control Center, on the Lock Screen or on the Action Button.
    func refreshControl() async {
        if #available(iOS 18.0, *) {
            let controls = (try? await ControlCenter.shared.currentControls()) ?? []
            controlInstalled = controls.contains { $0.kind == "landline.listen" || $0.kind == "landline.quickrecord" || $0.kind == "landline.type" }
        }
    }

    // MARK: Vocabulary

    func saveCorrection(heard: String, intended: String, replacing old: Correction?) async -> Bool {
        do {
            if let old, old.heard != heard || old.intended != intended {
                vocab = try await session.client.deleteCorrection(id: old.id)
            }
            vocab = try await session.client.addCorrection(heard: heard, intended: intended)
            error = nil
            return true
        } catch {
            fail(error)
            return false
        }
    }

    func deleteCorrection(_ item: Correction) async {
        let before = vocab
        vocab.corrections.removeAll { $0.id == item.id }
        do {
            vocab = try await session.client.deleteCorrection(id: item.id)
        } catch {
            vocab = before
            fail(error)
        }
    }

    func saveTerm(_ term: String, category: String?) async -> Bool {
        do {
            vocab = try await session.client.addTerm(term, category: category)
            error = nil
            return true
        } catch {
            fail(error)
            return false
        }
    }

    func deleteTerm(_ item: VocabTerm) async {
        let before = vocab
        vocab.terms.removeAll { $0.id == item.id }
        do {
            vocab = try await session.client.deleteTerm(id: item.id)
        } catch {
            vocab = before
            fail(error)
        }
    }

    /// `learned` keeps the manual entries. `all` removes all entries.
    func reset(scope: String) async {
        do {
            vocab = try await session.client.resetVocab(scope: scope)
            Haptics.shared.destructive()
            error = nil
        } catch {
            fail(error)
        }
    }

    // MARK: Speech

    func setProvider(_ id: String) async {
        await updateConfig { try await self.session.client.updateConfig(provider: id) }
    }

    func setAutoLearn(_ on: Bool) async {
        session.status?.config.autoLearn = on
        await updateConfig { try await self.session.client.updateConfig(autoLearn: on) }
    }

    func saveAPIKey(provider: String, apiKey: String) async -> Bool {
        let trimmed = apiKey.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty else { return false }
        do {
            let response = try await session.client.updateConfig(keyProvider: provider, apiKey: trimmed)
            session.status?.config = response.config
            session.status?.effectiveProvider = response.effectiveProvider
            if !response.providers.isEmpty { session.status?.providers = response.providers }
            error = nil
            Haptics.shared.learned()
            return true
        } catch {
            fail(error)
            return false
        }
    }

    private func updateConfig(_ call: () async throws -> ConfigResponse) async {
        do {
            let response = try await call()
            session.status?.config = response.config
            session.status?.effectiveProvider = response.effectiveProvider
            if !response.providers.isEmpty { session.status?.providers = response.providers }
            error = nil
        } catch {
            fail(error)
            await session.refresh()
        }
    }

    private func fail(_ error: Error) {
        session.handle(error)
        self.error = (error as? LandlineError) ?? .offline
        Haptics.shared.failed()
    }
}

enum DeviceInfo {
    /// The Action Button cannot be detected with an API. iPhone 15 Pro and later models have it.
    static var hasActionButton: Bool {
        var identifier = ProcessInfo.processInfo.environment["SIMULATOR_MODEL_IDENTIFIER"] ?? ""
        if identifier.isEmpty {
            var info = utsname()
            uname(&info)
            identifier = withUnsafeBytes(of: &info.machine) { raw in
                String(decoding: raw.prefix { $0 != 0 }, as: UTF8.self)
            }
        }
        guard identifier.hasPrefix("iPhone") else { return false }
        let numbers = identifier.dropFirst("iPhone".count).split(separator: ",").compactMap { Int($0) }
        guard let major = numbers.first else { return false }
        return major >= 17 || (major == 16 && (numbers.last == 1 || numbers.last == 2))
    }

    static var hasControls: Bool {
        if #available(iOS 18.0, *) { return true }
        return false
    }
}
