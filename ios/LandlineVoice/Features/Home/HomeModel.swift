import SwiftUI
import Observation
import UIKit

/// The recording state machine.
///
/// ```
/// idle ──touch down──▶ arming            capture starts at once
/// arming ──release < 350 ms──▶ latched   dock becomes Cancel + Route
/// arming ──held ≥ 350 ms────▶ holding    release sends, Cancel zone at the leading edge
/// holding ──release on mic──▶ committing
/// holding ──release in Cancel zone──▶ idle (discard)
/// latched ──Route──▶ committing
/// latched ──Cancel──▶ idle (discard)
/// committing ──routed | queued | failed──▶ idle + receipt card
/// ```
@MainActor
@Observable
final class HomeModel {
    enum Phase: Equatable { case idle, arming, holding, latched, typing, committing }

    private enum StreamOutcome { case routed(Dispatch), empty, failed }

    static let holdThreshold: TimeInterval = 0.35
    static let cancelDistance: CGFloat = 72
    static let warnAt: TimeInterval = 570
    static let limit: TimeInterval = 600

    private(set) var phase: Phase = .idle {
        didSet { BackgroundRecorder.shared.foregroundCaptureActive = isRecording }
    }
    private(set) var finalText = ""
    private(set) var partialText = ""
    private(set) var levels: [Float] = []
    private(set) var elapsedSeconds = 0
    private(set) var inCancelZone = false
    var typedText = ""
    private(set) var isSendingTyped = false
    var typeError: LandlineError?
    var receiptID: String?
    var micError: LandlineError?
    var confirmDiscard = false

    @ObservationIgnored private let session: PairedSession
    @ObservationIgnored private var stream: VoiceStream?
    @ObservationIgnored private var streamAlive = false
    @ObservationIgnored private var recording: (id: String, url: URL)?
    @ObservationIgnored private var startedAt = Date()
    @ObservationIgnored private var frozenElapsed: TimeInterval?
    @ObservationIgnored private var ticker: Task<Void, Never>?
    @ObservationIgnored private var holdTimer: Task<Void, Never>?
    @ObservationIgnored private var outcome: CheckedContinuation<StreamOutcome, Never>?
    @ObservationIgnored private var waitToken = 0
    @ObservationIgnored private var generation = 0
    @ObservationIgnored private var lastAnnounce = Date.distantPast
    @ObservationIgnored private var announcedCount = 0

    init(session: PairedSession) {
        self.session = session
    }

    var isRecording: Bool { phase == .arming || phase == .holding || phase == .latched }
    var canSendTyped: Bool { !isSendingTyped && !typedText.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty }
    var timerIsRed: Bool { TimeInterval(elapsedSeconds) >= Self.warnAt }
    var receipt: Dispatch? { receiptID.flatMap { session.dispatch(id: $0) } }

    private var elapsed: TimeInterval { frozenElapsed ?? Date().timeIntervalSince(startedAt) }
    private var dockAnimation: Animation { LLMotion.resolve(LLMotion.dock, reduceMotion: UIAccessibility.isReduceMotionEnabled) }
    private var cardAnimation: Animation { LLMotion.resolve(LLMotion.card, reduceMotion: UIAccessibility.isReduceMotionEnabled) }

    // MARK: Mic gestures

    func micDown() {
        guard phase == .idle, !BackgroundRecorder.shared.isActive else { return }
        switch AudioCapture.permission {
        case .granted:
            begin(.arming)
        case .undetermined:
            requestPermissionThenStart()
        default:
            micError = .micDenied
            Haptics.shared.failed()
        }
    }

    func micDrag(_ translation: CGSize) {
        guard phase == .holding else { return }
        let inside = translation.width <= -Self.cancelDistance
        if inside != inCancelZone {
            inCancelZone = inside
            if inside { Haptics.shared.cancelZone() }
        }
    }

    func micUp(_ translation: CGSize) {
        holdTimer?.cancel()
        switch phase {
        case .arming:
            withAnimation(dockAnimation) { phase = .latched }
            Haptics.shared.latched()
        case .holding:
            if translation.width <= -Self.cancelDistance {
                discard(haptic: true)
            } else if elapsed < 0.4, finalText.isEmpty, partialText.isEmpty {
                // A hold shorter than 400 ms with no speech is discarded silently.
                discard(haptic: false)
            } else {
                commit()
            }
        default:
            break
        }
    }

    func route() {
        guard phase == .latched else { return }
        commit()
    }

    func cancel() {
        if phase == .typing {
            guard !isSendingTyped else { return }
            typedText = ""
            typeError = nil
            Haptics.shared.cancel()
            withAnimation(dockAnimation) { phase = .idle }
            return
        }
        guard phase == .latched else { return }
        if elapsed > 30 {
            confirmDiscard = true
        } else {
            discard(haptic: true)
        }
    }

    func discardConfirmed() {
        guard phase == .latched else { return }
        discard(haptic: true)
    }

    /// Direct typing entry (`landline://type`, Type widget/control, quick action, or keyboard button).
    /// Stops any active voice capture and opens the typing composer with no microphone activation.
    func startTyping() {
        guard phase != .committing else { return }
        if isRecording {
            stopAndDiscardVoiceCapture()
        }
        micError = nil
        typeError = nil
        receiptID = nil
        typedText = ""
        isSendingTyped = false
        withAnimation(dockAnimation) { phase = .typing }
    }

    /// Typing while in Listen mode immediately stops and discards the voice capture so only typed text is sent.
    func handleTypedTextChanged() {
        guard phase == .latched, !typedText.isEmpty else { return }
        stopAndDiscardVoiceCapture()
        typeError = nil
        withAnimation(dockAnimation) { phase = .typing }
    }

    /// Dispatches ONLY the typed prompt (never mixes or appends discarded voice audio/transcript).
    func sendTyped() {
        guard phase == .typing, !isSendingTyped else { return }
        let trimmed = typedText.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty else { return }
        isSendingTyped = true
        typeError = nil
        Haptics.shared.route()
        let target = session.target
        Task {
            do {
                let dispatch = try await session.client.dispatch(text: trimmed, target: target, source: "ios-text")
                session.upsert([dispatch])
                session.lamp = .connected
                session.resetThreadTargetIfNeeded()
                typedText = ""
                isSendingTyped = false
                finish(receipt: dispatch.id)
                if dispatch.status == .failed { Haptics.shared.failed() } else { Haptics.shared.routed() }
            } catch {
                isSendingTyped = false
                session.handle(error)
                typeError = (error as? LandlineError) ?? .server(message: error.localizedDescription, fix: "Try sending again.")
                Haptics.shared.failed()
            }
        }
    }

    /// Hot mic entry (`landline://listen`, Siri, quick action, control, widget).
    /// The finger is not on the button, so the mic starts latched with no animation from idle.
    func startLatched() {
        if phase == .typing {
            typedText = ""
            typeError = nil
            phase = .idle
        }
        guard phase == .idle, !BackgroundRecorder.shared.isActive else { return }
        switch AudioCapture.permission {
        case .granted:
            var transaction = Transaction()
            transaction.disablesAnimations = true
            withTransaction(transaction) { begin(.latched) }
        case .undetermined:
            requestPermissionThenStart()
        default:
            micError = .micDenied
            Haptics.shared.failed()
        }
    }

    func dismissReceipt() {
        withAnimation(cardAnimation) { receiptID = nil }
    }

    // MARK: Capture

    private func requestPermissionThenStart() {
        Task {
            if await AudioCapture.requestPermission() {
                session.audio.prewarm()
                if phase == .idle { withAnimation(dockAnimation) { begin(.latched) } }
            } else {
                micError = .micDenied
                Haptics.shared.failed()
            }
        }
    }

    private func begin(_ initial: Phase) {
        generation += 1
        let gen = generation
        if initial == .arming { Haptics.shared.micDown() }
        micError = nil
        typeError = nil
        typedText = ""
        isSendingTyped = false
        finalText = ""
        partialText = ""
        levels = []
        elapsedSeconds = 0
        inCancelZone = false
        frozenElapsed = nil
        announcedCount = 0
        receiptID = nil
        startedAt = Date()
        phase = initial
        UIApplication.shared.isIdleTimerDisabled = true

        let record = session.pending.newRecording()
        recording = record

        let live = VoiceStream(baseURL: session.client.baseURL, token: session.client.token)
        live.onEvent = { [weak self] event in self?.handle(event, generation: gen) }
        stream = live
        streamAlive = true
        live.connect()

        let audio = session.audio
        Task {
            do {
                try await audio.start(
                    recordingTo: record.url,
                    onPCM: { [weak live] data in live?.send(pcm: data) },
                    onInterruption: { [weak self] in
                        Task { @MainActor in self?.interrupted(generation: gen) }
                    })
            } catch {
                self.captureFailed(generation: gen)
            }
        }

        ticker?.cancel()
        ticker = Task { [weak self] in
            while !Task.isCancelled {
                try? await Task.sleep(for: .milliseconds(83))
                guard let self, !Task.isCancelled, self.generation == gen else { return }
                self.tick()
            }
        }

        holdTimer?.cancel()
        if initial == .arming {
            holdTimer = Task { [weak self] in
                try? await Task.sleep(for: .milliseconds(Int(Self.holdThreshold * 1000)))
                guard let self, !Task.isCancelled, self.generation == gen, self.phase == .arming else { return }
                withAnimation(LLMotion.press) { self.phase = .holding }
            }
        }
    }

    /// 12 Hz: one meter bar for each sample, and the timer.
    private func tick() {
        guard isRecording, frozenElapsed == nil else { return }
        let now = elapsed
        let seconds = Int(now)
        if seconds != elapsedSeconds { elapsedSeconds = seconds }
        levels.append(session.audio.takeLevel())
        if levels.count > 160 { levels.removeFirst(levels.count - 160) }
        // 10 minute cap: the app routes at 10:00.
        if now >= Self.limit, phase == .latched || phase == .holding { commit() }
    }

    private func handle(_ event: VoiceStream.Event, generation gen: Int) {
        guard gen == generation else { return }
        switch event {
        case .opened:
            break
        case .transcript(let fullFinal, let partial):
            guard phase != .idle else { return }
            finalText = fullFinal
            partialText = partial
            announce()
        case .transcribed:
            break
        case .routed(let dispatch):
            resolve(.routed(dispatch))
        case .failed(let code):
            streamAlive = false
            resolve(code == "empty_transcript" ? .empty : .failed)
        }
    }

    /// A call, Siri or a route change stopped the capture. The text so far stays, so the user can Route or Cancel.
    private func interrupted(generation gen: Int) {
        guard gen == generation, isRecording else { return }
        frozenElapsed = Date().timeIntervalSince(startedAt)
        holdTimer?.cancel()
        if phase != .latched {
            withAnimation(dockAnimation) {
                phase = .latched
                inCancelZone = false
            }
        }
    }

    private func captureFailed(generation gen: Int) {
        guard gen == generation, phase != .idle else { return }
        discard(haptic: false)
        micError = .server(message: "The microphone did not start.", fix: "Close other audio apps, then try again.")
        Haptics.shared.failed()
    }

    // MARK: Commit and discard

    private func commit() {
        guard phase == .holding || phase == .latched, let record = recording else { return }
        holdTimer?.cancel()
        ticker?.cancel()
        Haptics.shared.route()
        let durationMs = Int(elapsed * 1000)
        let gen = generation
        let target = session.target
        let live = stream
        withAnimation(dockAnimation) {
            phase = .committing
            inCancelZone = false
        }
        Task {
            await session.audio.stop()
            UIApplication.shared.isIdleTimerDisabled = false
            guard gen == generation else { return }
            if streamAlive, let live {
                live.commit(target: target, durationMs: durationMs)
                let result = await waitForStream(seconds: 20)
                guard gen == generation else { return }
                switch result {
                case .routed(let dispatch):
                    session.pending.discardFile(id: record.id)
                    session.upsert([dispatch])
                    session.lamp = .connected
                    session.resetThreadTargetIfNeeded()
                    finish(receipt: dispatch.id)
                    if dispatch.status == .failed { Haptics.shared.failed() } else { Haptics.shared.routed() }
                case .empty:
                    session.pending.discardFile(id: record.id)
                    finish(receipt: nil)
                case .failed:
                    live.cancel()
                    await sendRecording(record.id, durationMs: durationMs, target: target)
                }
            } else {
                live?.cancel()
                await sendRecording(record.id, durationMs: durationMs, target: target)
            }
        }
    }

    /// Fallback: the local m4a goes to `POST /v1/voice/dispatch`. The receipt shows Queued until the server answers.
    private func sendRecording(_ id: String, durationMs: Int, target: TargetSelection) async {
        let preview = [finalText, partialText].filter { !$0.isEmpty }.joined(separator: " ")
        session.pending.add(id: id, durationMs: durationMs, target: target, previewText: preview)
        session.resetThreadTargetIfNeeded()
        finish(receipt: id)
        Haptics.shared.queued()
        switch await session.upload(id) {
        case .routed:
            if receiptID == id { Haptics.shared.routed() }
        case .failed:
            if receiptID == id { Haptics.shared.failed() }
        case .dropped:
            if receiptID == id { dismissReceipt() }
        case .queued:
            break
        }
    }

    private func finish(receipt id: String?) {
        recording = nil
        stream = nil
        streamAlive = false
        withAnimation(dockAnimation) { phase = .idle }
        withAnimation(cardAnimation) { receiptID = id }
        finalText = ""
        partialText = ""
        typedText = ""
        typeError = nil
        isSendingTyped = false
        levels = []
        elapsedSeconds = 0
        Haptics.shared.prepare()
    }

    /// Stops audio capture, cancels live streaming, clears partial/final voice text, and removes the temp file.
    private func stopAndDiscardVoiceCapture() {
        holdTimer?.cancel()
        ticker?.cancel()
        generation += 1
        let record = recording
        recording = nil
        stream?.cancel()
        stream = nil
        streamAlive = false
        resolve(.failed)
        finalText = ""
        partialText = ""
        levels = []
        elapsedSeconds = 0
        inCancelZone = false
        confirmDiscard = false
        UIApplication.shared.isIdleTimerDisabled = false
        let session = session
        Task {
            await session.audio.stop()
            if let record { session.pending.discardFile(id: record.id) }
        }
    }

    private func discard(haptic: Bool) {
        stopAndDiscardVoiceCapture()
        typedText = ""
        typeError = nil
        isSendingTyped = false
        if haptic { Haptics.shared.cancel() }
        withAnimation(dockAnimation) {
            phase = .idle
            inCancelZone = false
        }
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

    // MARK: VoiceOver

    /// New final transcript text is announced at most each 3 s.
    private func announce() {
        guard UIAccessibility.isVoiceOverRunning, finalText.count > announcedCount else { return }
        let now = Date()
        guard now.timeIntervalSince(lastAnnounce) >= 3 else { return }
        let fresh = String(finalText.dropFirst(announcedCount)).trimmingCharacters(in: .whitespaces)
        announcedCount = finalText.count
        lastAnnounce = now
        if !fresh.isEmpty { UIAccessibility.post(notification: .announcement, argument: fresh) }
    }
}
