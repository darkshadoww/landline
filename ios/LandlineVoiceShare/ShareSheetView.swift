import SwiftUI
import UIKit

enum SharePalette {
    private static func dynamic(light: UInt32, dark: UInt32) -> Color {
        Color(UIColor { traits in
            let hex = traits.userInterfaceStyle == .dark ? dark : light
            let r = CGFloat((hex >> 16) & 0xFF) / 255.0
            let g = CGFloat((hex >> 8) & 0xFF) / 255.0
            let b = CGFloat(hex & 0xFF) / 255.0
            return UIColor(red: r, green: g, blue: b, alpha: 1.0)
        })
    }

    static let paper = dynamic(light: 0xF3EFE6, dark: 0x141311)
    static let panel = dynamic(light: 0xFAF7F0, dark: 0x1E1C18)
    static let ink = dynamic(light: 0x15140F, dark: 0xF2EDE2)
    static let ink2 = dynamic(light: 0x555046, dark: 0xB9B09F)
    static let dim = dynamic(light: 0x827B6E, dark: 0x887F70)
    static let rule = dynamic(light: 0xE2DACB, dark: 0x2E2A23)
    static let amber = dynamic(light: 0xC9741A, dark: 0xDC882C)
    static let amberSoft = dynamic(light: 0xF5E7D3, dark: 0x2E2316)
    static let onAmber = dynamic(light: 0xFAF7F0, dark: 0x141311)
    static let green = dynamic(light: 0x2D6A4F, dark: 0x53A57E)
    static let greenSoft = dynamic(light: 0xE2F0E8, dark: 0x172A21)
    static let red = dynamic(light: 0xB83B2A, dark: 0xE06250)
    static let redSoft = dynamic(light: 0xF7DFDB, dark: 0x361B17)
}

@MainActor
final class ShareSheetModel: ObservableObject {
    @Published var pairing: Pairing?
    @Published var items: [SharedAttachment] = []
    @Published var pageTitle: String?
    @Published var warnings: [String] = []
    @Published var note: String = ""
    @Published var targets: [ShareTarget] = [.inbox(label: "Landline inbox")]
    @Published var selectedTarget: ShareTarget = .inbox(label: "Landline inbox")
    @Published var isExtracting = true
    @Published var isSending = false
    @Published var errorMessage: String?
    @Published var receipt: ShareReceipt?

    @Published var dictationState: ShareVoiceDictation.State = .idle
    @Published var audioLevel: Float = 0

    private let dictation = ShareVoiceDictation()
    private var extraction: ShareExtractionResult?
    private var notePrefixBeforeDictation = ""
    private var fallbackAudioURL: URL?
    private var autoStartedMic = false
    var onExtractionFinished: (() -> Void)?

    /// Builds `landline://share?...` when the shared payload is links and/or text (no binary files).
    /// Opening this in the foreground Landline app gives full iOS microphone access without Share Extension sandbox limits.
    var handoffURL: URL? {
        guard pairing != nil, !isExtracting, !items.isEmpty else { return nil }
        guard items.allSatisfy({ $0.fileURL == nil && ($0.kind == .link || $0.kind == .text) }) else {
            return nil
        }
        var comps = URLComponents()
        comps.scheme = "landline"
        comps.host = "share"
        var query: [URLQueryItem] = []
        for item in items where item.kind == .link {
            if let u = item.urlString, !u.isEmpty {
                query.append(URLQueryItem(name: "url", value: u))
            }
        }
        if let title = pageTitle?.trimmingCharacters(in: .whitespacesAndNewlines), !title.isEmpty {
            query.append(URLQueryItem(name: "title", value: String(title.prefix(300))))
        }
        let texts = items.compactMap { $0.kind == .text ? $0.textContent : nil }
            .map { $0.trimmingCharacters(in: .whitespacesAndNewlines) }
            .filter { !$0.isEmpty }
        if !texts.isEmpty {
            let joined = texts.joined(separator: "\n\n")
            guard joined.count <= 3000 else { return nil }
            query.append(URLQueryItem(name: "text", value: joined))
        }
        guard !query.isEmpty else { return nil }
        comps.queryItems = query
        guard let url = comps.url, url.absoluteString.count <= 4096 else { return nil }
        return url
    }

    var isListening: Bool {
        switch dictationState {
        case .connecting, .listening, .recordingFallback:
            return true
        default:
            return false
        }
    }

    var canSend: Bool {
        guard pairing != nil, !isExtracting, !isSending, receipt == nil else { return false }
        return !items.isEmpty
            || !note.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
            || isListening
            || fallbackAudioURL != nil
    }

    init() {
        dictation.onStateChange = { [weak self] state in
            self?.dictationState = state
        }
        dictation.onLevel = { [weak self] level in
            self?.audioLevel = level
        }
        dictation.onTranscript = { [weak self] live in
            self?.applyDictatedText(live)
        }
    }

    func start(extensionItems: [NSExtensionItem]) {
        pairing = KeychainStore.load()
        Task {
            let result = await ShareExtractor.extract(from: extensionItems)
            self.extraction = result
            self.items = result.items
            self.pageTitle = result.pageTitle
            self.warnings = result.warnings
            self.isExtracting = false
            self.onExtractionFinished?()
        }
        if let pairing {
            Task {
                let fetched = await ShareClient.fetchTargets(pairing: pairing)
                if !fetched.isEmpty {
                    self.targets = fetched
                }
            }
        }
    }

    func startInExtensionMicIfNeeded() {
        guard pairing != nil, !autoStartedMic else { return }
        autoStartedMic = true
        startListening()
    }

    func startListening() {
        guard let pairing, !isListening, !isSending, receipt == nil else { return }
        clearFallbackAudio()
        notePrefixBeforeDictation = note.trimmingCharacters(in: .whitespacesAndNewlines)
        UIImpactFeedbackGenerator(style: .light).impactOccurred()
        Task {
            await dictation.start(pairing: pairing)
        }
    }

    func stopListening(finalize: Bool = false) async {
        guard isListening else { return }
        let (finalText, audioURL) = await dictation.stop(finalize: finalize)
        if let finalText, !finalText.isEmpty {
            applyDictatedText(finalText)
        }
        if let audioURL {
            fallbackAudioURL = audioURL
        }
        notePrefixBeforeDictation = note.trimmingCharacters(in: .whitespacesAndNewlines)
    }

    func toggleListening() {
        if isListening {
            UIImpactFeedbackGenerator(style: .light).impactOccurred()
            Task { await stopListening(finalize: true) }
        } else {
            startListening()
        }
    }

    private func applyDictatedText(_ segment: String) {
        let clean = segment.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !clean.isEmpty else { return }
        if notePrefixBeforeDictation.isEmpty {
            note = clean
        } else {
            note = notePrefixBeforeDictation + " " + clean
        }
    }

    func removeItem(_ id: UUID) {
        items.removeAll { $0.id == id }
    }

    func send(onComplete: @escaping () -> Void) {
        guard let pairing, canSend else { return }
        isSending = true
        errorMessage = nil

        Task {
            if isListening {
                await stopListening(finalize: true)
            }
            var currentItems = items
            if let audioURL = fallbackAudioURL, FileManager.default.fileExists(atPath: audioURL.path) {
                let size = (try? FileManager.default.attributesOfItem(atPath: audioURL.path)[.size] as? Int64) ?? 0
                currentItems.append(SharedAttachment(
                    kind: .audio,
                    fileURL: audioURL,
                    filename: "voice-instruction.m4a",
                    mimeType: "audio/mp4",
                    sizeBytes: size,
                    thumbnail: nil,
                    urlString: nil,
                    textContent: nil,
                    title: nil
                ))
            }
            let currentTitle = pageTitle
            let currentNote = note
            let currentTarget = selectedTarget

            guard !currentItems.isEmpty || !currentNote.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty else {
                self.isSending = false
                return
            }

            do {
                let sent = try await ShareClient.send(
                    pairing: pairing,
                    items: currentItems,
                    pageTitle: currentTitle,
                    note: currentNote,
                    target: currentTarget
                )
                UINotificationFeedbackGenerator().notificationOccurred(.success)
                self.clearFallbackAudio()
                self.isSending = false
                self.receipt = sent
                try? await Task.sleep(for: .milliseconds(700))
                onComplete()
            } catch {
                UINotificationFeedbackGenerator().notificationOccurred(.error)
                self.isSending = false
                self.errorMessage = error.localizedDescription
            }
        }
    }

    private func clearFallbackAudio() {
        if let url = fallbackAudioURL {
            try? FileManager.default.removeItem(at: url)
            fallbackAudioURL = nil
        }
    }

    func cleanup() {
        dictation.cancel()
        clearFallbackAudio()
        extraction?.cleanup()
        extraction = nil
    }
}

struct ShareSheetView: View {
    @ObservedObject var model: ShareSheetModel
    let onCancel: () -> Void
    let onDone: () -> Void
    var onOpenInApp: ((URL) -> Void)? = nil

    @State private var showTargetPicker = false
    @FocusState private var noteFocused: Bool

    var body: some View {
        ZStack {
            SharePalette.paper.ignoresSafeArea()

            VStack(spacing: 0) {
                headerBar
                Divider().overlay(SharePalette.rule)

                if let receipt = model.receipt {
                    sentView(receipt)
                } else if model.pairing == nil {
                    unpairedView
                } else {
                    composerBody
                }
            }
        }
        .sheet(isPresented: $showTargetPicker) {
            targetPickerSheet
                .presentationDetents([.medium, .large])
                .presentationDragIndicator(.visible)
        }
        .onChange(of: noteFocused) { _, focused in
            if focused && model.isListening {
                Task { await model.stopListening(finalize: false) }
            }
        }
    }

    private var headerBar: some View {
        HStack {
            Button("Cancel", action: onCancel)
                .font(.system(size: 16, weight: .regular))
                .foregroundStyle(SharePalette.ink2)
                .disabled(model.isSending)

            Spacer()

            HStack(spacing: 0) {
                Text("Landline")
                    .font(.system(size: 21, weight: .semibold, design: .serif))
                    .italic()
                    .foregroundStyle(SharePalette.ink)
                Text(".")
                    .font(.system(size: 21, weight: .semibold, design: .serif))
                    .italic()
                    .foregroundStyle(SharePalette.amber)
            }

            Spacer()

            Button {
                noteFocused = false
                model.send(onComplete: onDone)
            } label: {
                Group {
                    if model.isSending {
                        ProgressView()
                            .tint(SharePalette.onAmber)
                            .scaleEffect(0.85)
                    } else {
                        Text("Send")
                            .font(.system(size: 15, weight: .semibold))
                    }
                }
                .frame(minWidth: 64, minHeight: 32)
                .foregroundStyle(SharePalette.onAmber)
                .background(
                    Capsule().fill(model.canSend ? SharePalette.amber : SharePalette.dim.opacity(0.45))
                )
            }
            .disabled(!model.canSend)
        }
        .padding(.horizontal, 16)
        .padding(.vertical, 12)
    }

    private var composerBody: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 14) {
                targetRow

                if model.isExtracting {
                    HStack(spacing: 10) {
                        ProgressView().tint(SharePalette.amber)
                        Text("Loading shared item...")
                            .font(.system(size: 14))
                            .foregroundStyle(SharePalette.ink2)
                    }
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .padding(14)
                    .background(cardBackground)
                } else if !model.items.isEmpty {
                    attachmentsSection
                }

                instructionsCard

                ForEach(model.warnings, id: \.self) { warning in
                    Label(warning, systemImage: "exclamationmark.triangle")
                        .font(.system(size: 13))
                        .foregroundStyle(SharePalette.amber)
                        .padding(.horizontal, 4)
                }

                if let error = model.errorMessage {
                    Label(error, systemImage: "exclamationmark.circle")
                        .font(.system(size: 13, weight: .medium))
                        .foregroundStyle(SharePalette.red)
                        .padding(.horizontal, 4)
                }
            }
            .padding(16)
        }
        .scrollDismissesKeyboard(.interactively)
    }

    private var instructionsCard: some View {
        VStack(alignment: .leading, spacing: 12) {
            TextField(notePlaceholder, text: $model.note, axis: .vertical)
                .lineLimit(3...8)
                .font(.system(size: 16))
                .foregroundStyle(SharePalette.ink)
                .focused($noteFocused)
                .submitLabel(.done)

            Divider().overlay(SharePalette.rule)

            HStack(spacing: 10) {
                Button {
                    if !model.isListening {
                        noteFocused = false
                    }
                    model.toggleListening()
                } label: {
                    HStack(spacing: 7) {
                        Image(systemName: model.isListening ? "stop.fill" : "mic.fill")
                            .font(.system(size: 13, weight: .semibold))
                        Text(micButtonTitle)
                            .font(.system(size: 14, weight: .semibold))
                        if model.isListening {
                            ShareLevelBars(level: model.audioLevel)
                        }
                    }
                    .padding(.horizontal, 14)
                    .padding(.vertical, 8)
                    .foregroundStyle(model.isListening ? SharePalette.red : SharePalette.onAmber)
                    .background(
                        Capsule().fill(model.isListening ? SharePalette.redSoft : SharePalette.amber)
                    )
                }
                .buttonStyle(.plain)
                .disabled(model.isSending)

                if let status = micStatusLabel {
                    if case .failed = model.dictationState, let handoff = model.handoffURL, let onOpenInApp {
                        Button {
                            onOpenInApp(handoff)
                        } label: {
                            Text("Open in Landline")
                                .font(.system(size: 12, weight: .semibold))
                                .foregroundStyle(SharePalette.amber)
                                .lineLimit(1)
                        }
                        .buttonStyle(.plain)
                    } else {
                        Text(status)
                            .font(.system(size: 12, design: .monospaced))
                            .foregroundStyle(SharePalette.dim)
                            .lineLimit(1)
                    }
                }

                Spacer(minLength: 4)

                if !model.note.isEmpty && !model.isListening {
                    Button {
                        model.note = ""
                    } label: {
                        Image(systemName: "xmark.circle.fill")
                            .font(.system(size: 17))
                            .foregroundStyle(SharePalette.dim)
                            .padding(4)
                    }
                    .buttonStyle(.plain)
                    .accessibilityLabel("Clear")
                }

                Button {
                    if noteFocused {
                        noteFocused = false
                    } else {
                        if model.isListening {
                            Task { await model.stopListening(finalize: false) }
                        }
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
                    .foregroundStyle(SharePalette.ink2)
                    .background(
                        Capsule()
                            .fill(SharePalette.paper)
                            .overlay(Capsule().stroke(SharePalette.rule, lineWidth: 1))
                    )
                }
                .buttonStyle(.plain)
                .disabled(model.isSending)
            }
        }
        .padding(14)
        .background(
            RoundedRectangle(cornerRadius: 14, style: .continuous)
                .fill(SharePalette.panel)
                .overlay(
                    RoundedRectangle(cornerRadius: 14, style: .continuous)
                        .stroke(model.isListening ? SharePalette.amber : SharePalette.rule, lineWidth: model.isListening ? 1.5 : 1)
                )
        )
    }

    private var notePlaceholder: String {
        switch model.dictationState {
        case .listening, .connecting:
            return "Listening..."
        case .recordingFallback:
            return "Recording voice note..."
        default:
            return "Speak or type instructions..."
        }
    }

    private var micButtonTitle: String {
        switch model.dictationState {
        case .connecting: return "Starting"
        case .listening: return "Listening"
        case .recordingFallback: return "Recording"
        default: return "Mic"
        }
    }

    private var micStatusLabel: String? {
        switch model.dictationState {
        case .permissionDenied:
            return "Mic off in Settings"
        case .failed:
            return "Mic unavailable"
        default:
            return nil
        }
    }

    private var targetRow: some View {
        Button {
            showTargetPicker = true
        } label: {
            HStack(spacing: 8) {
                Text("TO")
                    .font(.system(size: 11, weight: .semibold, design: .monospaced))
                    .foregroundStyle(SharePalette.dim)

                Text(model.selectedTarget.title)
                    .font(.system(size: 15, weight: .medium))
                    .foregroundStyle(SharePalette.ink)
                    .lineLimit(1)

                Spacer()

                Image(systemName: "chevron.up.chevron.down")
                    .font(.system(size: 12, weight: .semibold))
                    .foregroundStyle(SharePalette.dim)
            }
            .padding(.horizontal, 14)
            .padding(.vertical, 11)
            .background(cardBackground)
        }
        .buttonStyle(.plain)
    }

    @ViewBuilder
    private var attachmentsSection: some View {
        let photos = model.items.filter { $0.kind == .photo }
        let nonPhotos = model.items.filter { $0.kind != .photo }

        VStack(alignment: .leading, spacing: 10) {
            if !photos.isEmpty {
                ScrollView(.horizontal, showsIndicators: false) {
                    HStack(spacing: 10) {
                        ForEach(photos) { photo in
                            photoTile(photo)
                        }
                    }
                    .padding(.vertical, 2)
                }
            }

            ForEach(nonPhotos) { item in
                attachmentRow(item)
            }
        }
    }

    private func photoTile(_ item: SharedAttachment) -> some View {
        ZStack(alignment: .topTrailing) {
            Group {
                if let thumb = item.thumbnail {
                    Image(uiImage: thumb)
                        .resizable()
                        .scaledToFill()
                } else {
                    ZStack {
                        SharePalette.panel
                        Image(systemName: "photo")
                            .font(.system(size: 24))
                            .foregroundStyle(SharePalette.dim)
                    }
                }
            }
            .frame(width: 96, height: 96)
            .clipShape(RoundedRectangle(cornerRadius: 12, style: .continuous))
            .overlay(
                RoundedRectangle(cornerRadius: 12, style: .continuous)
                    .stroke(SharePalette.rule, lineWidth: 1)
            )

            if model.items.count > 1 {
                Button {
                    model.removeItem(item.id)
                } label: {
                    Image(systemName: "xmark.circle.fill")
                        .font(.system(size: 18))
                        .foregroundStyle(SharePalette.paper, SharePalette.ink.opacity(0.75))
                }
                .padding(4)
            }
        }
    }

    private func attachmentRow(_ item: SharedAttachment) -> some View {
        HStack(spacing: 12) {
            ZStack {
                RoundedRectangle(cornerRadius: 10, style: .continuous)
                    .fill(iconBackground(item.kind))
                    .frame(width: 40, height: 40)
                Image(systemName: iconName(item.kind))
                    .font(.system(size: 17, weight: .medium))
                    .foregroundStyle(iconTint(item.kind))
            }

            VStack(alignment: .leading, spacing: 2) {
                Text(primaryText(item))
                    .font(.system(size: 15, weight: .medium))
                    .foregroundStyle(SharePalette.ink)
                    .lineLimit(item.kind == .text ? 3 : 1)

                if let meta = secondaryText(item) {
                    Text(meta)
                        .font(.system(size: 12, design: .monospaced))
                        .foregroundStyle(SharePalette.dim)
                        .lineLimit(1)
                }
            }

            Spacer(minLength: 4)

            if model.items.count > 1 {
                Button {
                    model.removeItem(item.id)
                } label: {
                    Image(systemName: "xmark")
                        .font(.system(size: 12, weight: .semibold))
                        .foregroundStyle(SharePalette.dim)
                        .padding(6)
                }
                .buttonStyle(.plain)
            }
        }
        .padding(12)
        .background(cardBackground)
    }

    private var unpairedView: some View {
        VStack(spacing: 14) {
            Spacer()
            Image(systemName: "iphone.radiowaves.left.and.right")
                .font(.system(size: 36))
                .foregroundStyle(SharePalette.amber)
            Text("Pair Landline first")
                .font(.system(size: 20, weight: .semibold, design: .serif))
                .foregroundStyle(SharePalette.ink)
            Text("Open the Landline app to connect this iPhone.")
                .font(.system(size: 14))
                .foregroundStyle(SharePalette.ink2)
                .multilineTextAlignment(.center)
                .padding(.horizontal, 32)
            Spacer()
        }
        .frame(maxWidth: .infinity)
    }

    private func sentView(_ receipt: ShareReceipt) -> some View {
        VStack(spacing: 12) {
            Spacer()
            ZStack {
                Circle()
                    .fill(SharePalette.greenSoft)
                    .frame(width: 60, height: 60)
                Image(systemName: "checkmark")
                    .font(.system(size: 24, weight: .semibold))
                    .foregroundStyle(SharePalette.green)
            }
            Text("Sent to \(receipt.targetTitle)")
                .font(.system(size: 19, weight: .semibold, design: .serif))
                .foregroundStyle(SharePalette.ink)
            if let tr = receipt.audioTranscript, !tr.isEmpty {
                Text("\"\(tr)\"")
                    .font(.system(size: 14))
                    .foregroundStyle(SharePalette.ink2)
                    .lineLimit(3)
                    .multilineTextAlignment(.center)
                    .padding(.horizontal, 28)
            }
            Spacer()
        }
        .frame(maxWidth: .infinity)
    }

    private var targetPickerSheet: some View {
        NavigationStack {
            List {
                ForEach(model.targets) { target in
                    Button {
                        model.selectedTarget = target
                        showTargetPicker = false
                    } label: {
                        HStack {
                            VStack(alignment: .leading, spacing: 2) {
                                Text(target.title)
                                    .font(.system(size: 15, weight: .medium))
                                    .foregroundStyle(SharePalette.ink)
                                if let sub = target.subtitle {
                                    Text(sub)
                                        .font(.system(size: 12, design: .monospaced))
                                        .foregroundStyle(SharePalette.dim)
                                }
                            }
                            Spacer()
                            if target == model.selectedTarget {
                                Image(systemName: "checkmark")
                                    .foregroundStyle(SharePalette.amber)
                                    .font(.system(size: 14, weight: .semibold))
                            }
                        }
                    }
                    .listRowBackground(SharePalette.panel)
                }
            }
            .scrollContentBackground(.hidden)
            .background(SharePalette.paper)
            .navigationTitle("Send to")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .topBarTrailing) {
                    Button("Done") { showTargetPicker = false }
                        .foregroundStyle(SharePalette.amber)
                }
            }
        }
    }

    private var cardBackground: some View {
        RoundedRectangle(cornerRadius: 14, style: .continuous)
            .fill(SharePalette.panel)
            .overlay(
                RoundedRectangle(cornerRadius: 14, style: .continuous)
                    .stroke(SharePalette.rule, lineWidth: 1)
            )
    }

    private func iconName(_ kind: SharedItemKind) -> String {
        switch kind {
        case .photo: return "photo"
        case .audio: return "waveform"
        case .video: return "film"
        case .pdf: return "doc.richtext"
        case .file: return "doc"
        case .link: return "link"
        case .text: return "text.quote"
        }
    }

    private func iconBackground(_ kind: SharedItemKind) -> Color {
        switch kind {
        case .audio, .link: return SharePalette.amberSoft
        default: return SharePalette.paper
        }
    }

    private func iconTint(_ kind: SharedItemKind) -> Color {
        switch kind {
        case .audio, .link: return SharePalette.amber
        default: return SharePalette.ink2
        }
    }

    private func primaryText(_ item: SharedAttachment) -> String {
        switch item.kind {
        case .link:
            return item.title ?? item.displayHost
        case .text:
            return item.textContent ?? item.filename
        default:
            return item.filename
        }
    }

    private func secondaryText(_ item: SharedAttachment) -> String? {
        switch item.kind {
        case .link:
            return item.urlString
        case .audio:
            let parts = [item.formattedSize, "Auto-transcribed"].filter { !$0.isEmpty }
            return parts.joined(separator: " · ")
        case .text:
            return nil
        default:
            return item.formattedSize.isEmpty ? item.mimeType : item.formattedSize
        }
    }
}

private struct ShareLevelBars: View {
    let level: Float

    var body: some View {
        HStack(spacing: 2) {
            ForEach(0..<3, id: \.self) { idx in
                let scale: CGFloat = idx == 1 ? 1.0 : 0.65
                let h = max(4, min(14, 4 + CGFloat(level) * 12 * scale))
                Capsule()
                    .fill(SharePalette.red)
                    .frame(width: 2.5, height: h)
            }
        }
        .frame(height: 14)
        .animation(.easeOut(duration: 0.08), value: level)
    }
}
