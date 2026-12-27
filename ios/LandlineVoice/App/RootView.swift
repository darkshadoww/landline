import SwiftUI

/// Switches between Pairing and the paired stack.
struct RootView: View {
    @Environment(AppState.self) private var appState

    var body: some View {
        @Bindable var appState = appState
        GeometryReader { geo in
            ZStack {
                LLColor.paper.ignoresSafeArea()
                if let session = appState.session {
                    NavigationStack(path: $appState.path) {
                        HomeView(session: session)
                            .navigationDestination(for: AppRoute.self) { route in
                                destination(route, session: session)
                            }
                    }
                    .environment(session)
                    .id(session.pairing.token)
                    .transition(.opacity)
                } else {
                    PairingView()
                        .transition(.opacity)
                }
            }
            .environment(\.llMetrics, LLMetrics.resolve(CGSize(width: geo.size.width,
                                                               height: geo.size.height + geo.safeAreaInsets.top + geo.safeAreaInsets.bottom)))
        }
        .animation(LLMotion.fade, value: appState.session == nil)
        .tint(LLColor.amberText)
        .onAppear { AppRouter.shared.rootDidAppear() }
        .confirmationDialog("Replace the current pairing?", isPresented: replaceBinding, titleVisibility: .visible) {
            Button("Replace", role: .destructive) { appState.confirmReplace() }
            Button("Cancel", role: .cancel) { appState.replaceRequest = nil }
        }
        .sheet(isPresented: $appState.showShareSetup, onDismiss: { appState.finishShareSetup() }) {
            NavigationStack {
                ShortcutGuideView(kind: .shareSheet) {
                    appState.finishShareSetup()
                }
            }
        }
        .sheet(item: $appState.pendingShare) { payload in
            if let session = appState.session {
                ShareComposerView(session: session, payload: payload) {
                    appState.pendingShare = nil
                }
            }
        }
    }

    private var replaceBinding: Binding<Bool> {
        Binding(get: { appState.replaceRequest != nil }, set: { if !$0 { appState.replaceRequest = nil } })
    }

    @ViewBuilder
    private func destination(_ route: AppRoute, session: PairedSession) -> some View {
        switch route {
        case .history: HistoryView()
        case .settings: SettingsView(session: session)
        case .threads: ActiveThreadsView(session: session)
        case .thread(let harness, let threadID): ThreadDetailView(session: session, harness: harness, threadID: threadID)
        case .gate(let id): BrowserGateView(session: session, sessionID: id)
        case .dispatch(let id): DispatchDetailView(dispatchID: id)
        }
    }
}

extension View {
    /// Paper background and a serif inline title for pushed screens.
    func llScreen(_ title: String) -> some View {
        self
            .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .top)
            .background(LLColor.paper.ignoresSafeArea())
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .principal) {
                    Text(title)
                        .llFont(.navTitle)
                        .foregroundStyle(LLColor.ink)
                        .accessibilityAddTraits(.isHeader)
                }
            }
            .toolbarBackground(LLColor.paper, for: .navigationBar)
    }
}
