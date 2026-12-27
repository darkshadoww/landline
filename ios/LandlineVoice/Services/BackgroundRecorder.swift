#if LANDLINE_APP
import ActivityKit
import AppIntents
import Foundation
import os
import UIKit

/// Voice capture that starts from `RecordVoiceIntent` with no screen of the app in front:
/// Action Button, Lock Screen control, Control Center or Siri, also on a locked iPhone.
///
/// ```
/// idle ──toggle──▶ recording          Live Activity first, then capture and stream
/// recording ──toggle | Route | 10 min──▶ routing
/// recording ──Cancel──▶ idle (discard)
/// routing ──routed | queued | failed──▶ idle, the Live Activity shows the result for 2 s
/// ```
@MainActor
final class BackgroundRecorder {
    static let shared = BackgroundRecorder()

    enum ToggleOutcome: Equatable {
        case started
        case routed
        case busy
        case openForeground
    }

    private static let log = Logger(subsystem: "app.landline.voice", category: "quickrecord")

    /// The intent cannot show a Live Activity, so the system would stop the audio.
    enum StartError: Error, CustomLocalizedStringResourceConvertible {
        case liveActivitiesOff

        var localizedStringResource: LocalizedStringResource {
            "Live Activities are off for Landline. Turn them on in Settings."
        }
    }

    private enum State { case idle, recording, routing }
    private enum StreamOutcome { case routed(Dispatch), empty, failed }
    private typealias Content = RecordingActivityAttributes.ContentState

    static let limit: TimeInterval = 600
    private static let previewInterval: TimeInterval = 0.6
    private static let previewLength = 140
    private static let resultSeconds: Double = 2

    /// True while the Home screen records. The two recorders do not run at the same time.
    var foregroundCaptureActive = false
    var isActive: Bool { state != .idle }

    private var state: State = .idle
    private let audio = AudioCapture()
    private var ownStore: PendingDispatchStore?
    private var activity: Activity<RecordingActivityAttributes>?
    private var content = Content(startedAt: Date(), phase: .recording, preview: "", targetTitle: "")

    private var session: PairedSession?
    private var client: LandlineClient?
    private var store: PendingDispatchStore?
    private var target: TargetSelection = .inbox
    private var recording: (id: String, url: URL)?
    private var stream: VoiceStream?
    private var streamAlive = false
    private var finalText = ""
    private var partialText = ""
    private var startedAt = Date()
    private var frozenElapsed: TimeInterval?
    private var generation = 0
    private var outcome: CheckedContinuation<StreamOutcome, Never>?
    private var waitToken = 0
    private var lastPush = Date.distantPast
    private var pushTask: Task<Void, Never>?
    private var limitTask: Task<Void, Never>?

    private init() {}

    private var elapsed: TimeInterval { frozenElapsed ?? Date().timeIntervalSince(startedAt) }

    // MARK: Entry points

    /// One press starts a recording. The next press routes it.
    /// Returns `.openForeground` when background capture cannot start (unpaired, no mic permission,
    /// Live Activities off, or background visibility blocked) so the intent can open the hot mic instead of doing nothing.
    func toggle() async -> ToggleOutcome {
        switch state {
        case .idle:
            return await start()
        case .recording:
            await commitAndRoute()
            return .routed
        case .routing:
            return .busy
        }
    }

    func start() async -> ToggleOutcome {
        guard state == .idle, !foregroundCaptureActive else {
            Self.log.notice("start ignored: state=\(String(describing: self.state), privacy: .public) fg=\(self.foregroundCaptureActive)")
            return .busy
        }
        await endOrphans()
        guard let pairing = KeychainStore.load() else {
            Self.log.notice("start: not paired, falling back to foreground")
            return .openForeground
        }
        guard AudioCapture.permission == .granted else {
            Self.log.notice("start: mic permission not granted, falling back to foreground")
            return .openForeground
        }

        generation += 1
        let gen = generation
        target = Self.savedTarget()
        startedAt = Date()
        frozenElapsed = nil
        finalText = ""
        partialText = ""
        lastPush = .distantPast

        // The Live Activity comes first. Without it the system stops background audio.
        content = Content(startedAt: startedAt, phase: .recording, preview: "", targetTitle: target.title)
        do {
            try request(staleAfter: Self.limit + 120)
        } catch {
            Self.log.error("start: Live Activity request failed: \(error.localizedDescription, privacy: .public); falling back to foreground")
            return .openForeground
        }
        state = .recording
        Haptics.shared.micDown()

        let session = AppRouter.shared.session
        let store = session?.pending ?? fallbackStore()
        let record = store.newRecording()
        self.session = session
        self.store = store
        client = LandlineClient(baseURL: pairing.serverURL, token: pairing.token)
        recording = record

        let live = VoiceStream(baseURL: pairing.serverURL, token: pairing.token)
        live.onEvent = { [weak self] event in self?.handle(event, generation: gen) }
        stream = live
        streamAlive = true
        live.connect()

        do {
            try await audio.start(
                recordingTo: record.url,
                onPCM: { [weak live] data in live?.send(pcm: data) },
                onInterruption: { [weak self] in
                    Task { @MainActor in self?.interrupted(generation: gen) }
                })
        } catch {
            Self.log.error("start: audio capture failed: \(error.localizedDescription, privacy: .public)")
            guard gen == generation else { return .busy }
            live.cancel()
            store.discardFile(id: record.id)
            await finish(.failed, preview: "The microphone did not start. Close other audio apps, then try again.")
            return .busy
        }
        guard gen == generation, state == .recording else { return .busy }

        limitTask?.cancel()
        limitTask = Task { [weak self] in
            try? await Task.sleep(for: .seconds(Self.limit))
            guard let self, !Task.isCancelled, self.generation == gen else { return }
            await self.commitAndRoute()
        }
        Self.log.notice("start: background recording active")
        return .started
    }

    /// Ends the audio and sends the prompt. The work continues after this function returns.
    func commitAndRoute() async {
        guard state == .recording, let record = recording, let store, let client else {
            if state == .idle { await endOrphans() }
            return
        }
        state = .routing
        Haptics.shared.route()
        limitTask?.cancel()
        pushTask?.cancel()
        pushTask = nil
        let durationMs = Int(elapsed * 1000)
        let gen = generation
        content.phase = .routing
        content.stoppedAt = content.stoppedAt ?? Date()
        content.preview = previewText()
        await push()

        var background = UIBackgroundTaskIdentifier.invalid
        background = UIApplication.shared.beginBackgroundTask(withName: "landline.route") {
            UIApplication.shared.endBackgroundTask(background)
            background = .invalid
        }
        Task {
            await self.route(record: record, store: store, client: client, durationMs: durationMs, generation: gen)
            if background != .invalid { UIApplication.shared.endBackgroundTask(background) }
        }
    }

    /// Discards the recording. The server makes no dispatch.
    func cancel() async {
        guard state == .recording else {
            if state == .idle { await endOrphans() }
            return
        }
        Haptics.shared.cancel()
        generation += 1
        limitTask?.cancel()
        pushTask?.cancel()
        pushTask = nil
        stream?.cancel()
        let record = recording
        let store = store
        let finished = activity
        reset()
        await audio.stop()
        if let record { store?.discardFile(id: record.id) }
        await finished?.end(nil, dismissalPolicy: .immediate)
    }

    /// Removes Live Activities that a stopped process left on the Lock Screen.
    func endOrphans() async {
        for old in Activity<RecordingActivityAttributes>.activities where old.id != activity?.id {
            await old.end(nil, dismissalPolicy: .immediate)
        }
    }

    // MARK: Stream events

    private func handle(_ event: VoiceStream.Event, generation gen: Int) {
        guard gen == generation else { return }
        switch event {
        case .opened:
            break
        case .transcript(let fullFinal, let partial):
            guard state == .recording else { return }
            finalText = fullFinal
            partialText = partial
            schedulePreview()
        case .transcribed:
            break
        case .routed(let dispatch):
            resolve(.routed(dispatch))
        case .failed(let code):
            streamAlive = false
            resolve(code == "empty_transcript" ? .empty : .failed)
        }
    }

    /// A call or a route change stopped the capture. The text so far stays, so the user can Route or Cancel.
    private func interrupted(generation gen: Int) {
        guard gen == generation, state == .recording, frozenElapsed == nil else { return }
        let now = Date()
        frozenElapsed = now.timeIntervalSince(startedAt)
        content.stoppedAt = now
        content.preview = previewText()
        Task { await push() }
    }

    // MARK: Route

    private func route(record: (id: String, url: URL), store: PendingDispatchStore, client: LandlineClient,
                       durationMs: Int, generation gen: Int) async {
        await audio.stop()
        guard gen == generation else { return }
        if streamAlive, let live = stream {
            live.commit(target: target, durationMs: durationMs)
            let result = await waitForStream(seconds: 20)
            guard gen == generation else { return }
            switch result {
            case .routed(let dispatch):
                store.discardFile(id: record.id)
                session?.upsert([dispatch])
                session?.lamp = .connected
                await finish(dispatch)
            case .empty:
                store.discardFile(id: record.id)
                await finish(.failed, preview: LandlineError.noSpeech.message)
            case .failed:
                live.cancel()
                await upload(record.id, store: store, client: client, durationMs: durationMs, generation: gen)
            }
        } else {
            stream?.cancel()
            await upload(record.id, store: store, client: client, durationMs: durationMs, generation: gen)
        }
    }

    /// Fallback: the local m4a goes to `POST /v1/voice/dispatch`. An offline server leaves it in the queue.
    private func upload(_ id: String, store: PendingDispatchStore, client: LandlineClient, durationMs: Int, generation gen: Int) async {
        let text = [finalText, partialText].filter { !$0.isEmpty }.joined(separator: " ")
        store.add(id: id, durationMs: durationMs, target: target, previewText: text)
        if let session {
            let result = await session.upload(id)
            guard gen == generation else { return }
            switch result {
            case .routed(let dispatch): await finish(dispatch)
            case .queued: await finish(.queued)
            case .failed: await finish(.failed, preview: LandlineError.dispatchFailed.message)
            case .dropped: await finish(.failed, preview: LandlineError.noSpeech.message)
            }
            return
        }
        do {
            let sent = try await client.dispatch(audio: store.fileURL(for: id), durationMs: durationMs, target: target)
            store.remove(id)
            guard gen == generation else { return }
            await finish(sent)
        } catch LandlineError.offline {
            guard gen == generation else { return }
            await finish(.queued)
        } catch LandlineError.noSpeech {
            store.remove(id)
            guard gen == generation else { return }
            await finish(.failed, preview: LandlineError.noSpeech.message)
        } catch {
            store.setState(.failed, for: id, countAttempt: true)
            guard gen == generation else { return }
            await finish(.failed, preview: LandlineError.dispatchFailed.message)
        }
    }

    private func finish(_ dispatch: Dispatch) async {
        if dispatch.status == .failed {
            await finish(.failed, preview: LandlineError.dispatchFailed.message)
        } else {
            await finish(.routed, preview: Self.tail(dispatch.transcript), targetTitle: dispatch.target.displayTitle)
        }
    }

    /// Shows the result for 2 s, then ends the Live Activity.
    private func finish(_ phase: RecordingActivityAttributes.Phase, preview: String? = nil, targetTitle: String? = nil) async {
        switch phase {
        case .routed: Haptics.shared.routed()
        case .queued: Haptics.shared.queued()
        case .failed: Haptics.shared.failed()
        default: break
        }
        content.phase = phase
        content.stoppedAt = content.stoppedAt ?? Date()
        if let preview { content.preview = preview }
        if let targetTitle { content.targetTitle = targetTitle }
        let last = content
        let finished = activity
        reset()
        await finished?.update(ActivityContent(state: last, staleDate: nil))
        try? await Task.sleep(for: .seconds(Self.resultSeconds))
        await finished?.end(ActivityContent(state: last, staleDate: nil), dismissalPolicy: .immediate)
    }

    private func reset() {
        state = .idle
        activity = nil
        recording = nil
        stream = nil
        streamAlive = false
        session = nil
        store = nil
        client = nil
        resolve(.failed)
    }

    // MARK: Live Activity

    private func request(staleAfter seconds: TimeInterval?) throws {
        guard ActivityAuthorizationInfo().areActivitiesEnabled else { throw StartError.liveActivitiesOff }
        let stale = seconds.map { Date().addingTimeInterval($0) }
        activity = try Activity.request(attributes: RecordingActivityAttributes(),
                                        content: ActivityContent(state: content, staleDate: stale),
                                        pushType: nil)
    }

    /// A short Live Activity that tells why the recording did not start.
    private func flash(_ message: String) async throws {
        let now = Date()
        content = Content(startedAt: now, phase: .failed, preview: message, targetTitle: "", stoppedAt: now)
        try request(staleAfter: nil)
        let last = content
        let finished = activity
        activity = nil
        Task {
            try? await Task.sleep(for: .seconds(4))
            await finished?.end(ActivityContent(state: last, staleDate: nil), dismissalPolicy: .immediate)
        }
    }

    private func push() async {
        await activity?.update(ActivityContent(state: content, staleDate: nil))
    }

    /// The Live Activity gets new transcript text at most each 0.6 s.
    private func schedulePreview() {
        guard pushTask == nil, previewText() != content.preview else { return }
        let wait = max(0, Self.previewInterval - Date().timeIntervalSince(lastPush))
        let gen = generation
        pushTask = Task { [weak self] in
            if wait > 0 { try? await Task.sleep(for: .seconds(wait)) }
            guard let self, !Task.isCancelled, self.generation == gen, self.state == .recording else { return }
            self.pushTask = nil
            self.content.preview = self.previewText()
            self.lastPush = Date()
            await self.push()
        }
    }

    private func previewText() -> String {
        Self.tail([finalText, partialText].filter { !$0.isEmpty }.joined(separator: " "))
    }

    /// The last words of the transcript. The Lock Screen shows 2 lines.
    private static func tail(_ text: String) -> String {
        let clean = text.trimmingCharacters(in: .whitespacesAndNewlines)
        guard clean.count > previewLength else { return clean }
        let cut = clean.suffix(previewLength)
        let words = cut.drop { !$0.isWhitespace }.drop { $0.isWhitespace }
        return "…" + (words.isEmpty ? cut : words)
    }

    // MARK: Saved state

    /// The target that the pill shows in the app. The default is the Landline inbox.
    private static func savedTarget() -> TargetSelection {
        guard let data = UserDefaults.standard.data(forKey: PairedSession.targetKey),
              let saved = try? JSONDecoder().decode(TargetSelection.self, from: data) else { return .inbox }
        return saved
    }

    /// Used only when the app has no session object. The session store is the owner of the queue.
    private func fallbackStore() -> PendingDispatchStore {
        if let ownStore { return ownStore }
        let fresh = PendingDispatchStore()
        ownStore = fresh
        return fresh
    }

    // MARK: Stream result

    private func waitForStream(seconds: Double) async -> StreamOutcome {
        waitToken += 1
        let token = waitToken
        return await withCheckedContinuation { (continuation: CheckedContinuation<StreamOutcome, Never>) in
            outcome = continuation
            Task { [weak self] in
                try? await Task.sleep(for: .seconds(seconds))
                guard let self, self.waitToken == token else { return }
                self.resolve(.failed)
            }
        }
    }

    private func resolve(_ result: StreamOutcome) {
        guard let continuation = outcome else { return }
        outcome = nil
        waitToken += 1
        continuation.resume(returning: result)
    }
}
#endif
