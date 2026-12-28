import SwiftUI
import Observation
import UserNotifications

/// Services and shared data for one pairing: the client, the offline queue, the audio capture,
/// the connection lamp and the dispatch list. Injected through the environment.
@MainActor
@Observable
final class PairedSession {
    static let targetKey = "voice.target"

    enum UploadOutcome { case routed(Dispatch), queued, failed, dropped }

    let pairing: Pairing
    let client: LandlineClient
    let pending: PendingDispatchStore
    @ObservationIgnored let audio = AudioCapture()
    /// One vocabulary and settings model for Settings and the screens below it.
    @ObservationIgnored lazy var settings = SettingsModel(session: self)
    /// One list of threads and agents for the target picker and the active threads screen.
    @ObservationIgnored let targets = TargetsModel()

    var lamp: LampState = .connecting
    var status: VoiceStatus?
    @ObservationIgnored private var statusAt: Date?
    /// Dispatches from the server, newest first.
    private(set) var server: [Dispatch] = []
    /// Corrections learned from edits in this session, by dispatch id. They become the Learned chips.
    var learned: [String: [Correction]] = [:]
    /// The pill selection. Defaults to Landline inbox; one-shot thread selections never persist across launches.
    var target: TargetSelection {
        didSet {
            let persisted: TargetSelection = target.isOneShotTarget ? .inbox : target
            if let data = try? JSONEncoder().encode(persisted) {
                UserDefaults.standard.set(data, forKey: Self.targetKey)
            }
        }
    }

    /// Resets any one-shot thread or new-thread target back to Landline inbox.
    func resetThreadTargetIfNeeded() {
        if target.isOneShotTarget {
            target = .inbox
        }
    }

    @ObservationIgnored var onUnauthorized: (() -> Void)?
    @ObservationIgnored private var aliases: [String: String] = [:]
    @ObservationIgnored private var uploading: Set<String> = []
    @ObservationIgnored private var notifiedGateIDs: Set<String> = []

    var activeGateSessions: [BrowserGateSessionInfo] {
        status?.browserGate?.activeSessions ?? []
    }

    var browserGateEnabled: Bool {
        status?.browserGate?.enabled ?? false
    }

    init(pairing: Pairing) {
        self.pairing = pairing
        client = LandlineClient(baseURL: pairing.serverURL, token: pairing.token)
        pending = PendingDispatchStore()
        if let data = UserDefaults.standard.data(forKey: Self.targetKey),
           let saved = try? JSONDecoder().decode(TargetSelection.self, from: data),
           !saved.isOneShotTarget {
            target = saved
        } else {
            target = .inbox
            if let data = try? JSONEncoder().encode(TargetSelection.inbox) {
                UserDefaults.standard.set(data, forKey: Self.targetKey)
            }
        }
    }

    /// The agent that hosts the Landline inbox, from the newest answer of the server.
    var inboxAgent: InboxAgentInfo? {
        if targets.isNewer(than: statusAt) { return targets.targets.inboxAgent }
        return status?.inboxAgent ?? targets.targets.inboxAgent
    }

    // MARK: Dispatch list

    /// Local recordings and server dispatches, newest first.
    var all: [Dispatch] {
        (pending.items.map(\.asDispatch) + server).sorted { ($0.date ?? .distantPast) > ($1.date ?? .distantPast) }
    }

    func dispatch(id: String) -> Dispatch? {
        if let local = pending.items.first(where: { $0.id == id }) { return local.asDispatch }
        let resolved = aliases[id] ?? id
        return server.first { $0.id == resolved }
    }

    func upsert(_ list: [Dispatch]) {
        guard !list.isEmpty else { return }
        var byID = Dictionary(server.map { ($0.id, $0) }, uniquingKeysWith: { first, _ in first })
        for item in list { byID[item.id] = item }
        server = byID.values.sorted { ($0.date ?? .distantPast) > ($1.date ?? .distantPast) }
    }

    // MARK: Server state

    /// Reads the status, sets the lamp and sends queued recordings.
    func refresh() async {
        do {
            let fresh = try await client.status()
            status = fresh
            statusAt = Date()
            lamp = .connected
            upsert(fresh.recentDispatches)
            notifyNewGateSessions(fresh.browserGate?.activeSessions ?? [])
            await flushPending()
        } catch {
            handle(error)
        }
    }

    func loadHistory() async {
        do {
            upsert(try await client.dispatches(limit: 100))
            lamp = .connected
        } catch {
            handle(error)
        }
    }

    private func notifyNewGateSessions(_ sessions: [BrowserGateSessionInfo]) {
        for item in sessions where !notifiedGateIDs.contains(item.id) {
            notifiedGateIDs.insert(item.id)
            Task {
                let center = UNUserNotificationCenter.current()
                let settings = await center.notificationSettings()
                guard settings.authorizationStatus == .authorized || settings.authorizationStatus == .provisional else { return }
                let content = UNMutableNotificationContent()
                content.title = "Verification needed"
                content.body = "\(item.title) on your Mac. Tap to solve in Landline."
                content.sound = .default
                content.userInfo = ["gate_id": item.id]
                let req = UNNotificationRequest(identifier: "landline.gate.\(item.id)", content: content, trigger: nil)
                _ = try? await center.add(req)
            }
        }
    }

    /// Unauthorized ends the session. A network error turns the lamp red.
    func handle(_ error: Error) {
        guard let known = error as? LandlineError else { return }
        if known == .unauthorized {
            onUnauthorized?()
        } else if known == .offline {
            lamp = .offline
        }
    }

    // MARK: Offline queue

    /// Sends each queued recording, one at a time. Recordings that the server refused stay until Retry.
    func flushPending() async {
        for item in pending.items.reversed() where item.state == .queued {
            if case .queued = await upload(item.id) { break }
        }
    }

    @discardableResult
    func upload(_ id: String) async -> UploadOutcome {
        guard let item = pending.items.first(where: { $0.id == id }) else { return .dropped }
        guard !uploading.contains(id) else { return .queued }
        uploading.insert(id)
        defer { uploading.remove(id) }
        do {
            let sent = try await client.dispatch(audio: pending.fileURL(for: id), durationMs: item.durationMs, target: item.target)
            aliases[id] = sent.id
            upsert([sent])
            pending.remove(id)
            lamp = .connected
            return .routed(sent)
        } catch LandlineError.offline {
            lamp = .offline
            pending.setState(.queued, for: id, countAttempt: true)
            return .queued
        } catch LandlineError.noSpeech {
            pending.remove(id)
            return .dropped
        } catch LandlineError.unauthorized {
            onUnauthorized?()
            return .queued
        } catch {
            pending.setState(.failed, for: id, countAttempt: true)
            return .failed
        }
    }

    // MARK: Correction

    /// Saves an edited transcript. The server learns from the difference.
    @discardableResult
    func correct(_ dispatch: Dispatch, text: String, reRoute: Bool) async throws -> CorrectResponse {
        do {
            let response = try await client.correct(id: dispatch.id, text: text, reRoute: reRoute)
            upsert([response.dispatch])
            if !response.learnedCorrections.isEmpty {
                var list = learned[dispatch.id] ?? []
                for item in response.learnedCorrections where !list.contains(where: { $0.id == item.id }) { list.append(item) }
                learned[dispatch.id] = list
            }
            return response
        } catch {
            handle(error)
            throw error
        }
    }

    /// Retry for a `Not sent` receipt: upload the saved recording again, or send the text again.
    func retry(_ dispatch: Dispatch) async {
        if dispatch.isLocal {
            pending.setState(.queued, for: dispatch.id)
            let outcome = await upload(dispatch.id)
            switch outcome {
            case .routed: Haptics.shared.routed()
            case .failed: Haptics.shared.failed()
            case .queued: Haptics.shared.queued()
            case .dropped: break
            }
        } else {
            _ = try? await correct(dispatch, text: dispatch.transcript, reRoute: true)
            await refresh()
        }
    }
}
