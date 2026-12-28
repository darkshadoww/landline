import SwiftUI
import UIKit

/// Main-app share composer launched via `landline://share?...` from the iOS Share Extension.
/// Running inside the foreground app gives reliable microphone access (`AudioCapture`) so the
/// mic starts recording automatically the moment the user shares a link or text to Landline.
struct ShareComposerView: View {
    let session: PairedSession
    let payload: SharePayload
    let onDismiss: () -> Void

    @State private var note = ""
    @State private var urls: [String]
    @State private var textContent: String?
    @State private var showTargetPicker = false
    @State private var isSending = false
    @State private var errorMessage: String?
    @State private var sentTargetTitle: String?
    @State private var dictationState: DictationState = .idle
    @State private var audioLevel: Float = 0

    @State private var notePrefix = ""
    @State private var stream: VoiceStream?
    @State private var streamAlive = false
    @State private var latestTranscript = ""
    @State private var currentRecordingURL: URL?
    @State private var fallbackAudioURL: URL?
    @State private var startedAt: Date?
    @State private var levelTask: Task<Void, Never>?
    @State private var transcribeContinuation: CheckedContinuation<String?, Never>?
    @State private var generation = 0
    @State private var didAutoStart = false

    @FocusState private var noteFocused: Bool

    enum DictationState: Equatable {
        case idle
        case connecting
        case listening
        case recordingFallback
        case permissionDenied
        case failed(String)
    }

    init(session: PairedSession, payload: SharePayload, onDismiss: @escaping () -> Void) {
        self.session = session
        self.payload = payload
        self.onDismiss = onDismiss
        _urls = State(initialValue: payload.urls)
        _textContent = State(initialValue: payload.text)
    }

    private var isListening: Bool {
        switch dictationState {
        case .connecting, .listening, .recordingFallback:
            return true
        default:
            return false
        }
    }

    private var hasSharedContent: Bool {
        !urls.isEmpty || !(textContent ?? "").trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
    }

    private var canSend: Bool {
        guard !isSending, sentTargetTitle == nil else { return false }
        return hasSharedContent
            || !note.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
            || isListening
            || fallbackAudioURL != nil
    }

    var body: some View {
        ZStack {
            LLColor.paper.ignoresSafeArea()

            VStack(spacing: 0) {
                headerBar
                Divider().overlay(LLColor.rule)

                if let sentTitle = sentTargetTitle {
                    sentView(sentTitle)
                } else {
                    composerBody
                }
            }
        }
        .sheet(isPresented: $showTargetPicker) {
            TargetPickerSheet(session: session, model: session.targets)
                .presentationDetents([.medium, .large])
                .presentationDragIndicator(.visible)
                .presentationBackground(LLColor.paper)
        }
        .onChange(of: noteFocused) { _, focused in
            if focused && isListening {
                Task { await stopListening(finalize: false) }
            }
        }
        .task {
            guard !didAutoStart else { return }
            didAutoStart = true
            session.resetThreadTargetIfNeeded()
            await startListening()
        }
        .onDisappear {
            cancelAll()
        }
        .interactiveDismissDisabled(isSending)
    }

    private var headerBar: some View {
        HStack {
            Button("Cancel") {
                cancelAll()
                onDismiss()
            }
            .font(.system(size: 16, weight: .regular))
            .foregroundStyle(LLColor.ink2)
            .disabled(isSending)

            Spacer()

            HStack(spacing: 0) {
                Text("Landline")
                    .font(.system(size: 21, weight: .semibold, design: .serif))
                    .italic()
                    .foregroundStyle(LLColor.ink)
                Text(".")
                    .font(.system(size: 21, weight: .semibold, design: .serif))
                    .italic()
                    .foregroundStyle(LLColor.amber)
            }

            Spacer()

            Button {
                noteFocused = false
                sendShare()
            } label: {
                Group {
                    if isSending {
                        ProgressView()
                            .tint(LLColor.paper)
                            .scaleEffect(0.85)
                    } else {
                        Text("Send")
                            .font(.system(size: 15, weight: .semibold))
                    }
                }
                .frame(minWidth: 64, minHeight: 32)
                .foregroundStyle(LLColor.paper)
                .background(
                    Capsule().fill(canSend ? LLColor.amber : LLColor.dim.opacity(0.45))
                )
            }
            .disabled(!canSend)
        }
        .padding(.horizontal, 16)
        .padding(.vertical, 12)
    }

    private var composerBody: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 14) {
                targetRow

                ForEach(urls, id: \.self) { urlStr in
                    linkCard(urlStr)
                }

                if let text = textContent, !text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty {
                    textCard(text)
                }

                instructionsCard

                if let errorMessage {
                    Label(errorMessage, systemImage: "exclamationmark.circle")
                        .font(.system(size: 13, weight: .medium))
                        .foregroundStyle(LLColor.red)
                        .padding(.horizontal, 4)
                }
            }
            .padding(16)
        }
        .scrollDismissesKeyboard(.interactively)
    }

    private var targetRow: some View {
        Button {
            showTargetPicker = true
        } label: {
            HStack(spacing: 8) {
                Text("TO")
                    .font(.system(size: 11, weight: .semibold, design: .monospaced))
                    .foregroundStyle(LLColor.dim)

                Text(session.target.pillTitle)
                    .font(.system(size: 15, weight: .medium))
                    .foregroundStyle(LLColor.ink)
                    .lineLimit(1)

                Spacer()

                Image(systemName: "chevron.up.chevron.down")
                    .font(.system(size: 12, weight: .semibold))
                    .foregroundStyle(LLColor.dim)
            }
            .padding(.horizontal, 14)
            .padding(.vertical, 11)
            .background(cardBackground)
        }
        .buttonStyle(.plain)
    }

    private func linkCard(_ urlStr: String) -> some View {
        let host: String = {
            guard let u = URL(string: urlStr), let h = u.host() else { return urlStr }
            return h.hasPrefix("www.") ? String(h.dropFirst(4)) : h
        }()
        let heading = (urls.count == 1 ? payload.title : nil) ?? host

        return HStack(spacing: 12) {
            ZStack {
                RoundedRectangle(cornerRadius: 10, style: .continuous)
                    .fill(LLColor.amberSoft)
                    .frame(width: 40, height: 40)
                Image(systemName: "link")
                    .font(.system(size: 17, weight: .medium))
                    .foregroundStyle(LLColor.amber)
            }

            VStack(alignment: .leading, spacing: 2) {
                Text(heading)
                    .font(.system(size: 15, weight: .medium))
                    .foregroundStyle(LLColor.ink)
                    .lineLimit(1)

                Text(urlStr)
                    .font(.system(size: 12, design: .monospaced))
                    .foregroundStyle(LLColor.dim)
                    .lineLimit(1)
            }

            Spacer(minLength: 4)

            if urls.count > 1 {
                Button {
                    urls.removeAll { $0 == urlStr }
                } label: {
                    Image(systemName: "xmark")
                        .font(.system(size: 12, weight: .semibold))
                        .foregroundStyle(LLColor.dim)
                        .padding(6)
                }
                .buttonStyle(.plain)
            }
        }
        .padding(12)
        .background(cardBackground)
    }

    private func textCard(_ text: String) -> some View {
        HStack(spacing: 12) {
            ZStack {
                RoundedRectangle(cornerRadius: 10, style: .continuous)
                    .fill(LLColor.paper)
                    .frame(width: 40, height: 40)
                Image(systemName: "text.quote")
                    .font(.system(size: 17, weight: .medium))
                    .foregroundStyle(LLColor.ink2)
            }

            Text(text)
                .font(.system(size: 15, weight: .medium))
                .foregroundStyle(LLColor.ink)
                .lineLimit(3)

            Spacer(minLength: 4)
        }
        .padding(12)
        .background(cardBackground)
    }

    private var instructionsCard: some View {
        VStack(alignment: .leading, spacing: 12) {
            TextField(notePlaceholder, text: $note, axis: .vertical)
                .lineLimit(3...8)
                .font(.system(size: 16))
                .foregroundStyle(LLColor.ink)
                .focused($noteFocused)
                .submitLabel(.done)

            Divider().overlay(LLColor.rule)

            HStack(spacing: 10) {
                Button {
                    if isListening {
                        Task { await stopListening(finalize: true) }
                    } else {
                        noteFocused = false
                        Task { await startListening() }
                    }
                } label: {
                    HStack(spacing: 7) {
                        Image(systemName: isListening ? "stop.fill" : "mic.fill")
                            .font(.system(size: 13, weight: .semibold))
                        Text(micButtonTitle)
                            .font(.system(size: 14, weight: .semibold))
                        if isListening {
                            ComposerLevelBars(level: audioLevel)
                        }
                    }
                    .padding(.horizontal, 14)
                    .padding(.vertical, 8)
                    .foregroundStyle(isListening ? LLColor.red : LLColor.paper)
                    .background(
                        Capsule().fill(isListening ? LLColor.red.opacity(0.14) : LLColor.amber)
                    )
                }
                .buttonStyle(.plain)
                .disabled(isSending)
                .accessibilityIdentifier("shareMicButton")
                .accessibilityLabel(micButtonTitle)

                if let status = micStatusLabel {
                    Text(status)
                        .font(.system(size: 12, design: .monospaced))
                        .foregroundStyle(LLColor.dim)
                        .lineLimit(1)
                }

                Spacer(minLength: 4)

                if !note.isEmpty && !isListening {
                    Button {
                        note = ""
                    } label: {
                        Image(systemName: "xmark.circle.fill")
                            .font(.system(size: 17))
                            .foregroundStyle(LLColor.dim)
                            .padding(4)
                    }
                    .buttonStyle(.plain)
                    .accessibilityLabel("Clear")
                }

                Button {
                    if noteFocused {
                        noteFocused = false
                    } else {
                        noteFocused = true
                    }
                } label: {
                    HStack(spacing: 5) {
                        Image(systemName: noteFocused ? "keyboard.chevron.compact.down" : "keyboard")
                            .font(.system(size: 14, weight: .medium))
                        if !noteFocused {
                            Text("Type")
                                .font(.system(size: 13, weight: .medium))
                        }
                    }
                    .padding(.horizontal, 12)
                    .padding(.vertical, 8)
                    .foregroundStyle(LLColor.ink2)
                    .background(
                        Capsule()
                            .fill(LLColor.paper)
                            .overlay(Capsule().stroke(LLColor.rule, lineWidth: 1))
                    )
                }
                .buttonStyle(.plain)
                .disabled(isSending)
                .accessibilityIdentifier("shareTypeButton")
                .accessibilityLabel(noteFocused ? "Hide keyboard" : "Type")
            }
        }
        .padding(14)
        .background(
            RoundedRectangle(cornerRadius: 14, style: .continuous)
                .fill(LLColor.panel)
                .overlay(
                    RoundedRectangle(cornerRadius: 14, style: .continuous)
                        .stroke(isListening ? LLColor.amber : LLColor.rule, lineWidth: isListening ? 1.5 : 1)
                )
        )
    }

    private func sentView(_ title: String) -> some View {
        VStack(spacing: 12) {
            Spacer()
            ZStack {
                Circle()
                    .fill(LLColor.green.opacity(0.14))
                    .frame(width: 60, height: 60)
                Image(systemName: "checkmark")
                    .font(.system(size: 24, weight: .semibold))
                    .foregroundStyle(LLColor.green)
            }
            Text("Sent to \(title)")
                .font(.system(size: 19, weight: .semibold, design: .serif))
                .foregroundStyle(LLColor.ink)
            Spacer()
        }
        .frame(maxWidth: .infinity)
    }

    private var notePlaceholder: String {
        switch dictationState {
        case .listening, .connecting:
            return "Listening..."
        case .recordingFallback:
            return "Recording voice note..."
        default:
            return "Speak or type instructions..."
        }
    }

    private var micButtonTitle: String {
        switch dictationState {
        case .connecting: return "Starting"
        case .listening: return "Listening"
        case .recordingFallback: return "Recording"
        default: return "Mic"
        }
    }

    private var micStatusLabel: String? {
        switch dictationState {
        case .permissionDenied:
            return "Mic off in Settings"
        case .failed:
            return "Mic unavailable"
        default:
            return nil
        }
    }

    private var cardBackground: some View {
        RoundedRectangle(cornerRadius: 14, style: .continuous)
            .fill(LLColor.panel)
            .overlay(
                RoundedRectangle(cornerRadius: 14, style: .continuous)
                    .stroke(LLColor.rule, lineWidth: 1)
            )
    }

    // MARK: - Voice capture (foreground app AudioCapture + VoiceStream)

    @MainActor
    private func startListening() async {
        guard !isListening, !isSending, sentTargetTitle == nil else { return }

        switch AudioCapture.permission {
        case .denied:
            dictationState = .permissionDenied
            return
        case .undetermined:
            let granted = await AudioCapture.requestPermission()
            guard granted else {
                dictationState = .permissionDenied
                return
            }
        default:
            break
        }

        clearFallbackAudio()
        generation += 1
        let gen = generation
        notePrefix = note.trimmingCharacters(in: .whitespacesAndNewlines)
        latestTranscript = ""
        dictationState = .connecting
        Haptics.shared.micDown()

        let tempURL = FileManager.default.temporaryDirectory
            .appendingPathComponent("landline-share-note-\(UUID().uuidString).m4a")
        currentRecordingURL = tempURL

        let live = VoiceStream(baseURL: session.client.baseURL, token: session.client.token)
        live.onEvent = { event in
            handleStreamEvent(event, generation: gen)
        }
        stream = live
        streamAlive = true
        live.connect()

        do {
            try await session.audio.start(
                recordingTo: tempURL,
                onPCM: { [weak live] pcm in live?.send(pcm: pcm) },
                onInterruption: {
                    Task { @MainActor in
                        if generation == gen && isListening {
                            await stopListening(finalize: false)
                        }
                    }
                }
            )
        } catch {
            live.cancel()
            stream = nil
            streamAlive = false
            try? FileManager.default.removeItem(at: tempURL)
            currentRecordingURL = nil
            dictationState = .failed(error.localizedDescription)
            return
        }

        startedAt = Date()
        dictationState = streamAlive ? .listening : .recordingFallback
        startLevelPolling(generation: gen)
    }

    @MainActor
    private func stopListening(finalize: Bool) async {
        guard isListening else { return }
        let gen = generation
        dictationState = .idle
        levelTask?.cancel()
        levelTask = nil
        audioLevel = 0

        let recordedURL = currentRecordingURL
        let elapsedMs = startedAt.map { Int(Date().timeIntervalSince($0) * 1000) } ?? 0
        currentRecordingURL = nil
        startedAt = nil

        await session.audio.stop()

        let finalText: String?
        if finalize, streamAlive, let live = stream {
            finalText = await waitForTranscription(live: live, generation: gen)
        } else {
            stream?.cancel()
            finalText = latestTranscript.isEmpty ? nil : latestTranscript
        }
        stream = nil
        streamAlive = false

        if let finalText, !finalText.isEmpty {
            applyDictatedText(finalText)
        }

        let cleanText = (finalText ?? latestTranscript).trimmingCharacters(in: .whitespacesAndNewlines)
        if cleanText.isEmpty && elapsedMs >= 450,
           let recordedURL,
           FileManager.default.fileExists(atPath: recordedURL.path) {
            fallbackAudioURL = recordedURL
        } else if let recordedURL {
            try? FileManager.default.removeItem(at: recordedURL)
        }
        notePrefix = note.trimmingCharacters(in: .whitespacesAndNewlines)
    }

    @MainActor
    private func handleStreamEvent(_ event: VoiceStream.Event, generation gen: Int) {
        guard gen == generation else { return }
        switch event {
        case .opened:
            if dictationState == .connecting || dictationState == .recordingFallback {
                dictationState = .listening
            }
        case .transcript(let fullFinal, let partial):
            let joined = [fullFinal, partial]
                .map { $0.trimmingCharacters(in: .whitespacesAndNewlines) }
                .filter { !$0.isEmpty }
                .joined(separator: " ")
            if !joined.isEmpty {
                latestTranscript = joined
                applyDictatedText(joined)
            }
        case .transcribed(let text):
            let clean = text.trimmingCharacters(in: .whitespacesAndNewlines)
            if !clean.isEmpty {
                latestTranscript = clean
                applyDictatedText(clean)
            }
            resolveTranscribe(with: latestTranscript.isEmpty ? nil : latestTranscript)
        case .routed:
            break
        case .failed:
            streamAlive = false
            if dictationState == .listening || dictationState == .connecting {
                dictationState = .recordingFallback
            }
            resolveTranscribe(with: latestTranscript.isEmpty ? nil : latestTranscript)
        }
    }

    @MainActor
    private func waitForTranscription(live: VoiceStream, generation gen: Int) async -> String? {
        await withCheckedContinuation { (cont: CheckedContinuation<String?, Never>) in
            transcribeContinuation = cont
            live.transcribe()
            Task { @MainActor in
                try? await Task.sleep(for: .milliseconds(900))
                if generation == gen, transcribeContinuation != nil {
                    live.cancel()
                    resolveTranscribe(with: latestTranscript.isEmpty ? nil : latestTranscript)
                }
            }
        }
    }

    @MainActor
    private func resolveTranscribe(with text: String?) {
        guard let cont = transcribeContinuation else { return }
        transcribeContinuation = nil
        cont.resume(returning: text)
    }

    @MainActor
    private func startLevelPolling(generation gen: Int) {
        levelTask?.cancel()
        levelTask = Task { @MainActor in
            while !Task.isCancelled {
                try? await Task.sleep(for: .milliseconds(80))
                guard !Task.isCancelled, generation == gen, isListening else { return }
                audioLevel = session.audio.takeLevel()
            }
        }
    }

    @MainActor
    private func applyDictatedText(_ segment: String) {
        let clean = segment.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !clean.isEmpty else { return }
        if notePrefix.isEmpty {
            note = clean
        } else {
            note = notePrefix + " " + clean
        }
    }

    @MainActor
    private func sendShare() {
        guard canSend else { return }
        isSending = true
        errorMessage = nil
        Haptics.shared.route()

        Task { @MainActor in
            if isListening {
                await stopListening(finalize: true)
            }
            let audioFile = fallbackAudioURL
            let target = session.target
            do {
                let dispatch = try await session.client.share(
                    urls: urls,
                    title: payload.title,
                    text: textContent,
                    note: note,
                    audioFile: audioFile,
                    target: target
                )
                session.upsert([dispatch])
                session.lamp = .connected
                session.resetThreadTargetIfNeeded()
                clearFallbackAudio()
                isSending = false
                sentTargetTitle = dispatch.target.displayTitle.isEmpty ? target.pillTitle : dispatch.target.displayTitle
                Haptics.shared.routed()
                try? await Task.sleep(for: .milliseconds(700))
                onDismiss()
            } catch {
                isSending = false
                session.handle(error)
                errorMessage = (error as? LandlineError)?.message ?? error.localizedDescription
                Haptics.shared.failed()
            }
        }
    }

    @MainActor
    private func clearFallbackAudio() {
        if let url = fallbackAudioURL {
            try? FileManager.default.removeItem(at: url)
            fallbackAudioURL = nil
        }
    }

    @MainActor
    private func cancelAll() {
        generation += 1
        levelTask?.cancel()
        levelTask = nil
        resolveTranscribe(with: nil)
        stream?.cancel()
        stream = nil
        streamAlive = false
        let recURL = currentRecordingURL
        currentRecordingURL = nil
        clearFallbackAudio()
        dictationState = .idle
        audioLevel = 0
        Task {
            await session.audio.stop()
            if let recURL { try? FileManager.default.removeItem(at: recURL) }
        }
    }
}

private struct ComposerLevelBars: View {
    let level: Float

    var body: some View {
        HStack(spacing: 2) {
            ForEach(0..<3, id: \.self) { idx in
                let scale: CGFloat = idx == 1 ? 1.0 : 0.65
                let h = max(4, min(14, 4 + CGFloat(level) * 12 * scale))
                Capsule()
                    .fill(LLColor.red)
                    .frame(width: 2.5, height: h)
            }
        }
        .frame(height: 14)
        .animation(.easeOut(duration: 0.08), value: level)
    }
}
