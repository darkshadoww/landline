import SwiftUI

/// Voice home: idle, recording and receipt. The dock transforms; it does not stack.
struct HomeView: View {
    @Environment(AppState.self) private var appState
    @Environment(\.scenePhase) private var scenePhase
    @Environment(\.llMetrics) private var metrics
    @Environment(\.openURL) private var openURL

    let session: PairedSession
    @State private var model: HomeModel
    @State private var showTargets = false
    @FocusState private var composerFocused: Bool
    @Namespace private var dockSpace

    init(session: PairedSession) {
        self.session = session
        _model = State(initialValue: HomeModel(session: session))
        #if DEBUG
        _showTargets = State(initialValue: DebugLaunch.opensTargets)
        #endif
    }

    var body: some View {
        @Bindable var model = model
        VStack(spacing: 0) {
            topBar
            if model.phase == .idle, let gate = session.activeGateSessions.first {
                Button {
                    appState.path.append(AppRoute.gate(id: gate.id))
                } label: {
                    HStack(spacing: 8) {
                        Circle()
                            .fill(LLColor.green)
                            .frame(width: 8, height: 8)
                        Text(gate.title)
                            .font(.system(size: 13.5, weight: .semibold))
                            .foregroundStyle(LLColor.ink)
                            .lineLimit(1)
                        Spacer(minLength: 4)
                        Text("Verify")
                            .font(.system(size: 12, weight: .bold))
                            .foregroundStyle(LLColor.paper)
                            .padding(.horizontal, 11)
                            .padding(.vertical, 5)
                            .background(Capsule().fill(LLColor.ink))
                    }
                    .padding(.leading, 12)
                    .padding(.trailing, 8)
                    .padding(.vertical, 8)
                    .background(RoundedRectangle(cornerRadius: 12, style: .continuous).fill(LLColor.green.opacity(0.14)))
                    .overlay(RoundedRectangle(cornerRadius: 12, style: .continuous).strokeBorder(LLColor.green.opacity(0.45), lineWidth: 1.25))
                }
                .buttonStyle(PressScaleStyle(scale: 0.98))
                .padding(.horizontal, metrics.canvasMargin)
                .padding(.top, 4)
                .accessibilityLabel("Open browser verification")
            }
            if model.phase == .idle, session.settings.showHomeUpdateBanner {
                HStack(spacing: 8) {
                    Button {
                        session.settings.openTestFlightUpdate()
                    } label: {
                        HStack(spacing: 8) {
                            Circle()
                                .fill(LLColor.red)
                                .frame(width: 8, height: 8)
                            Text(session.settings.latestBuildLabel.map { "Update available · \($0)" } ?? "Update available")
                                .font(.system(size: 13.5, weight: .semibold))
                                .foregroundStyle(LLColor.ink)
                                .lineLimit(1)
                            Spacer(minLength: 4)
                            Text("Update")
                                .font(.system(size: 12, weight: .bold))
                                .foregroundStyle(LLColor.paper)
                                .padding(.horizontal, 11)
                                .padding(.vertical, 5)
                                .background(Capsule().fill(LLColor.amber))
                        }
                        .contentShape(Rectangle())
                    }
                    .buttonStyle(PressScaleStyle(scale: 0.98))
                    .accessibilityLabel("Update available in TestFlight")
                    .accessibilityIdentifier("homeUpdateButton")

                    Button {
                        session.settings.dismissHomeUpdateBanner()
                    } label: {
                        Image(systemName: "xmark")
                            .font(.system(size: 11, weight: .bold))
                            .foregroundStyle(LLColor.dim)
                            .frame(width: 26, height: 26)
                            .contentShape(Rectangle())
                    }
                    .buttonStyle(PressScaleStyle(scale: 0.92))
                    .accessibilityLabel("Dismiss update banner")
                    .accessibilityIdentifier("homeUpdateDismissButton")
                }
                .padding(.leading, 12)
                .padding(.trailing, 6)
                .padding(.vertical, 7)
                .background(RoundedRectangle(cornerRadius: 12, style: .continuous).fill(LLColor.amber.opacity(0.16)))
                .overlay(RoundedRectangle(cornerRadius: 12, style: .continuous).strokeBorder(LLColor.amber.opacity(0.55), lineWidth: 1.25))
                .padding(.horizontal, metrics.canvasMargin)
                .padding(.top, 4)
                .accessibilityElement(children: .contain)
                .accessibilityIdentifier("homeUpdateBanner")
            }
            if let receipt = model.receipt, model.phase == .idle {
                ReceiptCard(
                    dispatch: receipt,
                    learned: session.learned[receipt.id] ?? [],
                    maxTextHeight: metrics.receiptTextMaxHeight,
                    onCorrect: { text in await correct(receipt, text: text) },
                    onRetry: { Task { await session.retry(receipt) } },
                    onResend: { Task { _ = try? await session.correct(receipt, text: receipt.transcript, reRoute: true) } },
                    onDismiss: { model.dismissReceipt() }
                )
                .id(receipt.id)
                .transition(.asymmetric(insertion: .offset(y: 16).combined(with: .opacity), removal: .opacity))
                Spacer(minLength: 0)
            } else {
                VStack(alignment: .leading, spacing: 12) {
                    if let error = model.micError, model.phase == .idle {
                        ErrorNote(error: error, actionTitle: error == .micDenied ? "Open Settings" : nil) {
                            if let url = URL(string: UIApplication.openSettingsURLString) { openURL(url) }
                        }
                        .padding(.top, 10)
                        Spacer(minLength: 0)
                    } else if model.phase == .typing {
                        if let error = model.typeError {
                            ErrorNote(error: error, actionTitle: nil) {}
                                .padding(.top, 10)
                        }
                        Spacer(minLength: 0)
                    } else {
                        TranscriptCanvas(final: model.finalText, partial: model.partialText, isLive: model.isRecording)
                    }
                }
                .padding(.horizontal, metrics.canvasMargin)
                .padding(.top, 8)
                .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .topLeading)
            }

            if model.phase == .idle {
                RecentList(
                    dispatches: recent,
                    limit: model.receipt == nil ? metrics.recentRows : 2,
                    onAll: { appState.path.append(AppRoute.history) },
                    onOpen: { appState.path.append(AppRoute.dispatch($0.id)) }
                )
                .transition(.opacity)
            }

            RecordingDock(model: model, namespace: dockSpace, composerFocused: $composerFocused)
        }
        .background(LLColor.paper.ignoresSafeArea())
        .ignoresSafeArea(.keyboard, edges: model.phase == .idle ? .bottom : [])
        .toolbar(.hidden, for: .navigationBar)
        .animation(LLMotion.fade, value: model.phase == .idle)
        .sheet(isPresented: $showTargets) {
            TargetPickerSheet(session: session, model: session.targets)
                .presentationDetents([.medium, .large])
                .presentationDragIndicator(.visible)
                .presentationBackground(LLColor.paper)
        }
        .confirmationDialog("Discard recording?", isPresented: $model.confirmDiscard, titleVisibility: .visible) {
            Button("Discard", role: .destructive) { model.discardConfirmed() }
            Button("Keep Recording", role: .cancel) {}
        }
        .task(id: scenePhase) {
            // Refresh on foreground and each 10 s while visible.
            guard scenePhase == .active else { return }
            Haptics.shared.prepare()
            session.audio.prewarm()
            consumeEntryActions()
            if shouldPromptNotifications {
                await session.settings.requestNotificationsIfNotDetermined()
            }
            while !Task.isCancelled {
                await session.refresh()
                session.settings.notifyUpdateIfNeeded()
                try? await Task.sleep(for: .seconds(10))
            }
        }
        .onChange(of: appState.showShareSetup) { _, shown in
            guard !shown, scenePhase == .active, shouldPromptNotifications else { return }
            Task { await session.settings.requestNotificationsIfNotDetermined() }
        }
        .onChange(of: scenePhase) { _, phase in
            if phase == .background && model.phase == .idle {
                session.resetTargetToInbox()
            }
        }
        .onChange(of: appState.pendingListen) { _, _ in consumeEntryActions() }
        .onChange(of: appState.pendingType) { _, _ in consumeEntryActions() }
    }

    private var shouldPromptNotifications: Bool {
        model.phase == .idle
            && !appState.pendingListen
            && !appState.pendingType
            && appState.pendingShare == nil
            && !appState.showShareSetup
            && appState.path.isEmpty
    }

    private var topBar: some View {
        HStack(spacing: 8) {
            TargetPill(title: session.target.pillTitle, lamp: session.lamp) { showTargets = true }
            Spacer(minLength: 8)
            if model.phase == .idle {
                HStack(spacing: 0) {
                    barButton("bubble.left.and.bubble.right", size: 17, label: "Active threads", route: .threads)
                    barButton("slider.horizontal.3", size: 20, label: "Settings", route: .settings, badge: session.settings.updateAvailable)
                }
                .transition(.opacity)
            }
        }
        .padding(.leading, metrics.screenMargin)
        .padding(.trailing, 12)
        .frame(height: metrics.topBarHeight)
    }

    private func barButton(_ symbol: String, size: CGFloat, label: String, route: AppRoute, badge: Bool = false) -> some View {
        Button {
            appState.path.append(route)
        } label: {
            ZStack(alignment: .topTrailing) {
                Image(systemName: symbol)
                    .font(.system(size: size, weight: .medium))
                    .foregroundStyle(LLColor.ink2)
                    .frame(width: LLSpace.hitTarget, height: LLSpace.hitTarget)
                    .contentShape(Rectangle())
                if badge {
                    Circle()
                        .fill(LLColor.red)
                        .frame(width: 8, height: 8)
                        .offset(x: -10, y: 11)
                }
            }
        }
        .buttonStyle(PressScaleStyle())
        .accessibilityLabel(badge ? "\(label), update available" : label)
    }

    /// The dispatch on the receipt card is not in Recent until the card goes away.
    private var recent: [Dispatch] {
        let shown = model.receipt?.id
        return session.all.filter { $0.id != shown }
    }

    private func consumeEntryActions() {
        guard scenePhase == .active else { return }
        if appState.pendingType {
            appState.pendingType = false
            showTargets = false
            model.startTyping()
            Task { @MainActor in
                try? await Task.sleep(for: .milliseconds(60))
                composerFocused = true
            }
            return
        }
        if appState.pendingListen {
            appState.pendingListen = false
            showTargets = false
            composerFocused = false
            model.startLatched()
        }
    }

    private func correct(_ dispatch: Dispatch, text: String) async -> Bool {
        do {
            let response = try await session.correct(dispatch, text: text, reRoute: false)
            if let first = response.learnedCorrections.first {
                Haptics.shared.learned()
                UIAccessibility.post(notification: .announcement, argument: "Learned \(first.intended)")
            }
            return true
        } catch {
            Haptics.shared.failed()
            return false
        }
    }
}
