import SwiftUI

/// One scrolling screen: Corrections, Terms, reset buttons, Speech, Shortcuts, Connection.
struct SettingsView: View {
    enum SheetKind: Identifiable {
        case addCorrection
        case editCorrection(Correction)
        case addTerm
        case apiKey

        var id: String {
            switch self {
            case .addCorrection: return "add-correction"
            case .editCorrection(let item): return "edit-" + item.id
            case .addTerm: return "add-term"
            case .apiKey: return "api-key"
            }
        }
    }

    enum ResetKind: String, Identifiable {
        case learned, all
        var id: String { rawValue }
    }

    @Environment(AppState.self) private var appState
    @Environment(\.llMetrics) private var metrics
    @Environment(\.scenePhase) private var scenePhase
    @Environment(\.openURL) private var openURL
    private let model: SettingsModel
    @State private var sheet: SheetKind?
    @State private var reset: ResetKind?
    @State private var confirmUnpair = false
    @State private var openTerm: VocabTerm?

    init(session: PairedSession) {
        model = session.settings
    }

    var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 0) {
                if let error = model.error {
                    ErrorNote(error: error).padding(.vertical, 8)
                }
                correctionsSection
                termsSection
                resetButtons.padding(.top, 10)
                speechSection
                browserGateSection
                shortcutsSection
                connectionSection
            }
            .padding(.horizontal, metrics.settingsMargin)
            .padding(.bottom, 32)
        }
        .llScreen("Settings")
        .navigationDestination(for: SettingsRoute.self) { route in
            switch route {
            case .corrections: CorrectionsListView(model: model)
            case .terms: TermsListView(model: model)
            case .guide(let kind): ShortcutGuideView(kind: kind, isReady: isReady(kind))
            }
        }
        .sheet(item: $sheet) { kind in
            switch kind {
            case .addCorrection:
                AddCorrectionSheet(model: model, editing: nil)
            case .editCorrection(let item):
                AddCorrectionSheet(model: model, editing: item)
            case .addTerm:
                AddTermSheet(model: model)
            case .apiKey:
                AddAPIKeySheet(model: model)
            }
        }
        .confirmationDialog(resetTitle, isPresented: resetBinding, titleVisibility: .visible, presenting: reset) { kind in
            Button("Remove", role: .destructive) { Task { await model.reset(scope: kind.rawValue) } }
            Button("Cancel", role: .cancel) {}
        }
        .confirmationDialog("Unpair this device?", isPresented: $confirmUnpair, titleVisibility: .visible) {
            Button("Unpair", role: .destructive) {
                Haptics.shared.destructive()
                appState.unpair()
            }
            Button("Cancel", role: .cancel) {}
        }
        .task(id: scenePhase) {
            guard scenePhase == .active else { return }
            await model.load()
        }
    }

    // MARK: Corrections

    private var correctionsSection: some View {
        VStack(spacing: 0) {
            GroupHeader(title: "Corrections") {
                ChevronLink(title: "All \(model.vocab.corrections.count)") {
                    appState.path.append(SettingsRoute.corrections)
                }
                addButton("Add correction") { sheet = .addCorrection }
            }
            let top = Array(model.corrections.prefix(3))
            if !top.isEmpty {
                DashedRows(data: top) { item in
                    SwipeRow(onDelete: { Task { await model.deleteCorrection(item) } }, onTap: { sheet = .editCorrection(item) }) {
                        RuleRow(correction: item)
                    }
                }
                .llGroup()
            }
        }
    }

    // MARK: Terms

    private var termsSection: some View {
        VStack(spacing: 0) {
            GroupHeader(title: "Terms") {
                ChevronLink(title: "All \(model.vocab.terms.count)") {
                    appState.path.append(SettingsRoute.terms)
                }
                addButton("Add term") { sheet = .addTerm }
            }
            .padding(.top, 8)
            let top = Array(model.terms.prefix(6))
            if !top.isEmpty {
                FlowLayout(spacing: 6, lineSpacing: 8) {
                    ForEach(top) { term in
                        TermChip(term: term) { openTerm = term }
                            .popover(isPresented: termBinding(term)) {
                                TermPopover(term: term) {
                                    openTerm = nil
                                    Haptics.shared.destructive()
                                    Task { await model.deleteTerm(term) }
                                }
                                .presentationCompactAdaptation(.popover)
                            }
                    }
                }
                .padding(.horizontal, 10)
                .padding(.vertical, 9)
                .frame(maxWidth: .infinity, alignment: .leading)
                .llGroup()
            }
        }
    }

    private func termBinding(_ term: VocabTerm) -> Binding<Bool> {
        Binding(get: { openTerm?.id == term.id }, set: { if !$0, openTerm?.id == term.id { openTerm = nil } })
    }

    // MARK: Reset

    private var resetButtons: some View {
        HStack(spacing: 10) {
            resetButton("Reset Learned", color: LLColor.ink, border: LLColor.rule2) { reset = .learned }
                .disabled(model.vocab.learnedCount == 0)
            resetButton("Reset All", color: LLColor.red, border: LLColor.red.opacity(0.45)) { reset = .all }
                .disabled(model.vocab.totalCount == 0)
        }
    }

    private func resetButton(_ title: String, color: Color, border: Color, action: @escaping () -> Void) -> some View {
        Button(action: action) {
            Text(title)
                .llFont(.pill)
                .foregroundStyle(color)
                .frame(maxWidth: .infinity)
                .frame(height: 44)
                .background(RoundedRectangle(cornerRadius: 12, style: .continuous).fill(LLColor.panel))
                .overlay(RoundedRectangle(cornerRadius: 12, style: .continuous).strokeBorder(border, lineWidth: 1))
        }
        .buttonStyle(PressScaleStyle(scale: 0.98))
    }

    private var resetTitle: String {
        switch reset {
        case .learned: return "Remove \(model.vocab.learnedCount) learned entries?"
        case .all: return "Remove all \(model.vocab.totalCount) entries?"
        case nil: return ""
        }
    }

    private var resetBinding: Binding<Bool> {
        Binding(get: { reset != nil }, set: { if !$0 { reset = nil } })
    }

    // MARK: Speech

    private var speechSection: some View {
        VStack(spacing: 0) {
            GroupHeader("Speech").padding(.top, 8)
            VStack(spacing: 0) {
                SettingsRow(title: "Model") {
                    Menu {
                        Picker("Model", selection: providerBinding) {
                            Text("Auto").tag("auto")
                            ForEach(model.providers.filter { $0.configured || $0.id == model.selectedProvider }) { provider in
                                Text(provider.label).tag(provider.id)
                            }
                        }
                    } label: {
                        HStack(spacing: 5) {
                            Text(model.modelLabel)
                                .font(.system(size: 15))
                                .lineLimit(1)
                            Image(systemName: "chevron.up.chevron.down")
                                .font(.system(size: 11, weight: .semibold))
                        }
                        .foregroundStyle(LLColor.dim)
                        .frame(minHeight: LLSpace.hitTarget)
                    }
                }
                DashedDivider()
                Button {
                    sheet = .apiKey
                } label: {
                    SettingsRow(title: "API key") {
                        HStack(spacing: 5) {
                            Text(model.keyStatusSummary)
                                .font(.system(size: 15))
                            Image(systemName: "chevron.right")
                                .font(.system(size: 11, weight: .bold))
                        }
                        .foregroundStyle(model.keyStatusSummary == "Set up" ? LLColor.amberText : LLColor.greenText)
                    }
                }
                .buttonStyle(RowPressStyle())
                DashedDivider()
                SettingsRow(title: "Learn from corrections") {
                    Toggle("Learn from corrections", isOn: autoLearnBinding)
                        .labelsHidden()
                        .tint(LLColor.green)
                }
            }
            .llGroup()
        }
    }

    private var providerBinding: Binding<String> {
        Binding(get: { model.selectedProvider }, set: { id in Task { await model.setProvider(id) } })
    }

    private var autoLearnBinding: Binding<Bool> {
        Binding(get: { model.autoLearn }, set: { on in Task { await model.setAutoLearn(on) } })
    }

    private var browserGateBinding: Binding<Bool> {
        Binding(get: { model.browserGateEnabled }, set: { on in Task { await model.setBrowserGateEnabled(on) } })
    }

    // MARK: Browser Gate

    private var browserGateSection: some View {
        VStack(spacing: 0) {
            GroupHeader("Browser Gate").padding(.top, 8)
            VStack(spacing: 0) {
                SettingsRow(title: "Remote verification") {
                    Toggle("Remote verification", isOn: browserGateBinding)
                        .labelsHidden()
                        .tint(LLColor.green)
                }
                DashedDivider()
                Button {
                    if model.notificationsDenied {
                        if let url = URL(string: UIApplication.openSettingsURLString) { openURL(url) }
                    } else if !model.notificationsGranted {
                        Task { await model.requestNotificationsPermission() }
                    }
                } label: {
                    SettingsRow(title: "App notifications") {
                        Text(model.notificationsGranted ? "On" : (model.notificationsDenied ? "Open Settings" : "Enable"))
                            .font(.system(size: 15))
                            .foregroundStyle(model.notificationsGranted ? LLColor.greenText : LLColor.amberText)
                    }
                }
                .buttonStyle(RowPressStyle())
                .accessibilityIdentifier("settingsNotificationsButton")
                if let active = model.activeGateSessions.first {
                    DashedDivider()
                    Button {
                        appState.path.append(AppRoute.gate(id: active.id))
                    } label: {
                        SettingsRow(title: active.title) {
                            HStack(spacing: 5) {
                                Text("Open")
                                    .font(.system(size: 15, weight: .semibold))
                                Image(systemName: "chevron.right")
                                    .font(.system(size: 11, weight: .bold))
                            }
                            .foregroundStyle(LLColor.greenText)
                        }
                    }
                    .buttonStyle(RowPressStyle())
                }
            }
            .llGroup()
        }
    }

    // MARK: Shortcuts

    private var shortcutKinds: [ShortcutKind] {
        ShortcutKind.allCases.filter { kind in
            switch kind {
            case .actionButton: return DeviceInfo.hasActionButton && DeviceInfo.hasControls
            case .controlCenter: return DeviceInfo.hasControls
            default: return true
            }
        }
    }

    private func isReady(_ kind: ShortcutKind) -> Bool {
        switch kind {
        case .shareSheet: return UserDefaults.standard.bool(forKey: AppState.shareSetupDoneKey)
        case .siri, .appIcon: return true
        case .actionButton, .lockScreen, .homeWidget, .backTap: return false
        case .controlCenter: return model.controlInstalled
        }
    }

    private var shortcutsSection: some View {
        VStack(spacing: 0) {
            GroupHeader("Shortcuts").padding(.top, 8)
            VStack(spacing: 0) {
                ForEach(Array(shortcutKinds.enumerated()), id: \.element) { index, kind in
                    if index > 0 { DashedDivider() }
                    Button {
                        appState.path.append(SettingsRoute.guide(kind))
                    } label: {
                        SettingsRow(title: kind.title) {
                            if isReady(kind) {
                                HStack(spacing: 5) {
                                    Image(systemName: "checkmark").font(.system(size: 11, weight: .bold))
                                    Text("Ready").font(.system(size: 15))
                                }
                                .foregroundStyle(LLColor.greenText)
                            } else {
                                HStack(spacing: 5) {
                                    Text("Set up").font(.system(size: 15))
                                    Image(systemName: "chevron.right").font(.system(size: 11, weight: .bold))
                                }
                                .foregroundStyle(LLColor.dim)
                            }
                        }
                    }
                    .buttonStyle(RowPressStyle())
                }
            }
            .llGroup()
        }
    }

    // MARK: Connection

    private var connectionSection: some View {
        VStack(spacing: 0) {
            GroupHeader("Connection").padding(.top, 8)
            VStack(spacing: 0) {
                SettingsRow(title: "Server") {
                    Text(model.session.pairing.host)
                        .font(.system(size: 13, design: .monospaced))
                        .foregroundStyle(LLColor.dim)
                        .lineLimit(1)
                        .truncationMode(.middle)
                }
                DashedDivider()
                SettingsRow(title: "This device") {
                    Text(model.session.pairing.deviceName)
                        .font(.system(size: 15))
                        .foregroundStyle(LLColor.dim)
                        .lineLimit(1)
                }
                DashedDivider()
                if model.updateAvailable {
                    Button {
                        openURL(model.testFlightURL)
                    } label: {
                        SettingsRow(title: "Update") {
                            HStack(spacing: 6) {
                                Circle()
                                    .fill(LLColor.red)
                                    .frame(width: 7, height: 7)
                                Text(model.latestBuildLabel ?? "Available")
                                    .font(.system(size: 15, weight: .semibold))
                                Image(systemName: "arrow.up.right")
                                    .font(.system(size: 11, weight: .bold))
                            }
                            .foregroundStyle(LLColor.amberText)
                        }
                    }
                    .buttonStyle(RowPressStyle())
                } else {
                    SettingsRow(title: "Version") {
                        Text("\(model.appVersion) (\(model.appBuild))")
                            .font(.system(size: 13, design: .monospaced))
                            .foregroundStyle(LLColor.dim)
                            .lineLimit(1)
                    }
                }
                DashedDivider()
                Button {
                    openURL(model.testFlightURL)
                } label: {
                    SettingsRow(title: "Automatic updates") {
                        HStack(spacing: 5) {
                            Text("TestFlight")
                                .font(.system(size: 15))
                            Image(systemName: "arrow.up.right")
                                .font(.system(size: 11, weight: .bold))
                        }
                        .foregroundStyle(LLColor.dim)
                    }
                }
                .buttonStyle(RowPressStyle())
                DashedDivider()
                Button {
                    confirmUnpair = true
                } label: {
                    SettingsRow(title: "Unpair", titleColor: LLColor.red)
                }
                .buttonStyle(RowPressStyle())
            }
            .llGroup()
        }
    }

    private func addButton(_ label: String, action: @escaping () -> Void) -> some View {
        Button(action: action) {
            Image(systemName: "plus")
                .font(.system(size: 16, weight: .semibold))
                .foregroundStyle(LLColor.amberText)
                .frame(width: 34, height: LLSpace.hitTarget)
                .contentShape(Rectangle())
        }
        .buttonStyle(PressScaleStyle())
        .accessibilityLabel(label)
    }
}

/// A vocabulary term with its hit count.
struct TermChip: View {
    let term: VocabTerm
    let action: () -> Void

    var body: some View {
        Button(action: action) {
            HStack(spacing: 7) {
                Text(term.term)
                    .font(.system(size: 13, weight: .medium, design: .monospaced))
                    .foregroundStyle(LLColor.ink)
                    .lineLimit(1)
                Text("\(term.hits ?? 0)×")
                    .font(.system(size: 11, weight: .medium, design: .monospaced))
                    .foregroundStyle(LLColor.dim)
            }
            .padding(.horizontal, 9)
            .frame(height: 30)
            .background(Capsule().fill(LLColor.paper))
            .overlay(Capsule().strokeBorder(LLColor.rule2, lineWidth: 1))
            .contentShape(Capsule())
        }
        .buttonStyle(PressScaleStyle())
        .accessibilityLabel("\(term.term), used \(term.hits ?? 0) times")
    }
}

/// Category, source badge and Delete for one term.
struct TermPopover: View {
    let term: VocabTerm
    let onDelete: () -> Void

    var body: some View {
        VStack(alignment: .leading, spacing: 12) {
            Text(term.term)
                .font(.system(size: 15, weight: .semibold, design: .monospaced))
                .foregroundStyle(LLColor.ink)
            HStack(spacing: 8) {
                if let category = term.category, !category.isEmpty {
                    Text(category.capitalized)
                        .llFont(.meta)
                        .foregroundStyle(LLColor.dim)
                }
                SourceBadge(VocabSource(term.source))
            }
            Button(role: .destructive, action: onDelete) {
                Text("Delete")
                    .llFont(.pill)
                    .foregroundStyle(LLColor.red)
                    .frame(minHeight: LLSpace.hitTarget)
            }
        }
        .padding(.horizontal, 16)
        .padding(.top, 14)
        .padding(.bottom, 4)
        .frame(minWidth: 180, alignment: .leading)
        .background(LLColor.panel)
    }
}

/// Save a speech-to-text API key straight into the Mac's Keychain (write-only).
struct AddAPIKeySheet: View {
    let model: SettingsModel

    @Environment(\.dismiss) private var dismiss
    @State private var provider = "deepgram"
    @State private var apiKey = ""
    @State private var isSaving = false
    @FocusState private var focused: Bool

    private var canSave: Bool { !apiKey.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty && !isSaving }

    private var providerLabel: String {
        switch provider {
        case "deepgram": return "Deepgram Nova-3 (Recommended)"
        case "openai": return "OpenAI"
        case "gemini": return "Gemini"
        default: return provider.capitalized
        }
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 12) {
            HStack(spacing: 8) {
                Menu {
                    Picker("Provider", selection: $provider) {
                        Text("Deepgram Nova-3 (Recommended)").tag("deepgram")
                        Text("OpenAI (GPT-4o Transcribe)").tag("openai")
                        Text("Gemini (2.5 Flash)").tag("gemini")
                    }
                } label: {
                    HStack(spacing: 6) {
                        Text(providerLabel)
                            .font(.system(size: 15, weight: .medium))
                            .foregroundStyle(LLColor.ink)
                        Image(systemName: "chevron.up.chevron.down")
                            .font(.system(size: 11, weight: .semibold))
                            .foregroundStyle(LLColor.dim)
                    }
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .frame(minHeight: LLSpace.hitTarget)
                }
            }
            .llField(focused: false)

            SecureField("", text: $apiKey, prompt: Text("Paste API key (saved to Mac Keychain)").foregroundStyle(LLColor.dim))
                .llFont(.fieldMono)
                .foregroundStyle(LLColor.ink)
                .autocorrectionDisabled()
                .textInputAutocapitalization(.never)
                .focused($focused)
                .submitLabel(.done)
                .onSubmit { if canSave { save() } }
                .llField(focused: focused)
                .accessibilityLabel("API Key")

            Spacer(minLength: 0)
            ActionCapsule("Save to Keychain", style: .ink, height: 50, isLoading: isSaving, action: save)
                .disabled(!canSave)
        }
        .padding(.horizontal, 16)
        .padding(.top, 26)
        .padding(.bottom, 12)
        .background(LLColor.paper)
        .presentationDetents([.height(270)])
        .presentationDragIndicator(.visible)
        .presentationBackground(LLColor.paper)
        .onAppear { focused = true }
    }

    private func save() {
        guard canSave else { return }
        isSaving = true
        Task {
            let ok = await model.saveAPIKey(provider: provider, apiKey: apiKey)
            isSaving = false
            if ok { dismiss() }
        }
    }
}
