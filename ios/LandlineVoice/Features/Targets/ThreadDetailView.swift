import SwiftUI

/// Inspect a local thread on the Mac (Antigravity, Codex, Claude Code) and reply directly to it.
/// Opened via `landline://thread?harness=...&thread_id=...` from alerts or from Active Threads.
struct ThreadDetailView: View {
    @Environment(AppState.self) private var appState

    let session: PairedSession
    let harness: String
    let threadID: String

    @State private var detail: ThreadDetail?
    @State private var isLoading = false
    @State private var error: LandlineError?
    @State private var replyText = ""
    @State private var isSending = false
    @State private var sendError: LandlineError?
    @FocusState private var replyFocused: Bool

    private var resolvedHarness: String {
        if let h = detail?.harness, !h.isEmpty { return h }
        return harness
    }

    private var displayTitle: String {
        if let t = detail?.displayTitle, !t.isEmpty { return t }
        return threadID
    }

    private var selection: TargetSelection {
        .thread(harness: resolvedHarness, id: threadID, title: displayTitle)
    }

    var body: some View {
        VStack(spacing: 0) {
            ScrollViewReader { proxy in
                ScrollView {
                    VStack(alignment: .leading, spacing: 12) {
                        headerCard

                        if let error {
                            ErrorNote(error: error)
                        } else if isLoading && detail == nil {
                            HStack(spacing: 10) {
                                ProgressView().controlSize(.small)
                                Text("Loading thread")
                                    .llFont(.meta)
                                    .foregroundStyle(LLColor.dim)
                            }
                            .frame(maxWidth: .infinity, alignment: .center)
                            .padding(.vertical, 28)
                        } else if let detail {
                            if detail.turns.isEmpty {
                                Text("No recent messages")
                                    .llFont(.row)
                                    .foregroundStyle(LLColor.dim)
                                    .frame(maxWidth: .infinity, alignment: .center)
                                    .padding(.vertical, 24)
                            } else {
                                ForEach(Array(detail.turns.enumerated()), id: \.offset) { idx, turn in
                                    turnBubble(turn)
                                        .id(idx)
                                }
                            }
                        }

                        Color.clear.frame(height: 4).id("bottom")
                    }
                    .padding(.horizontal, 16)
                    .padding(.top, 12)
                    .padding(.bottom, 16)
                }
                .scrollDismissesKeyboard(.interactively)
                .refreshable { await load() }
                .onChange(of: detail?.turns.count ?? 0) { _, _ in
                    withAnimation(LLMotion.fade) {
                        proxy.scrollTo("bottom", anchor: .bottom)
                    }
                }
            }

            replyBar
        }
        .llScreen(HarnessLabel.name(resolvedHarness))
        .toolbar {
            ToolbarItem(placement: .topBarTrailing) {
                Button {
                    Task { await load() }
                } label: {
                    Image(systemName: "arrow.clockwise")
                        .font(.system(size: 14, weight: .semibold))
                        .foregroundStyle(LLColor.ink)
                }
                .disabled(isLoading)
                .accessibilityLabel("Refresh thread")
            }
        }
        .task(id: "\(harness):\(threadID)") {
            await load()
        }
    }

    private var headerCard: some View {
        VStack(alignment: .leading, spacing: 8) {
            Text(displayTitle)
                .llFont(.row)
                .foregroundStyle(LLColor.ink)
                .lineLimit(2)

            HStack(spacing: 8) {
                HarnessBadge(HarnessLabel.name(resolvedHarness))
                if let folder = detail?.folder, !folder.isEmpty {
                    Text(folder)
                        .llFont(.meta)
                        .foregroundStyle(LLColor.dim)
                        .lineLimit(1)
                        .truncationMode(.middle)
                }
                Spacer(minLength: 4)
                if let date = detail?.date {
                    Text(LLDate.relative(date))
                        .llFont(.meta)
                        .foregroundStyle(LLColor.dim)
                }
            }
        }
        .padding(.horizontal, 14)
        .padding(.vertical, 12)
        .frame(maxWidth: .infinity, alignment: .leading)
        .llGroup()
    }

    private func turnBubble(_ turn: ThreadTurn) -> some View {
        VStack(alignment: .leading, spacing: 5) {
            HStack(spacing: 6) {
                Text(turn.isUser ? "You" : HarnessLabel.name(resolvedHarness))
                    .llFont(.meta)
                    .foregroundStyle(turn.isUser ? LLColor.amberText : LLColor.brass)
                Spacer(minLength: 4)
                if let date = turn.date {
                    Text(LLDate.relative(date))
                        .llFont(.meta)
                        .foregroundStyle(LLColor.dim)
                }
            }
            Text(turn.text)
                .llFont(.receipt)
                .foregroundStyle(LLColor.ink)
                .textSelection(.enabled)
                .frame(maxWidth: .infinity, alignment: .leading)
        }
        .padding(.horizontal, 14)
        .padding(.vertical, 10)
        .background(turn.isUser ? LLColor.amberSoft.opacity(0.45) : LLColor.panel)
        .overlay(
            RoundedRectangle(cornerRadius: LLSpace.s12, style: .continuous)
                .stroke(turn.isUser ? LLColor.amber.opacity(0.45) : LLColor.rule2, lineWidth: 1)
        )
        .clipShape(RoundedRectangle(cornerRadius: LLSpace.s12, style: .continuous))
    }

    private var replyBar: some View {
        VStack(spacing: 8) {
            if let sendError {
                ErrorNote(error: sendError)
                    .padding(.horizontal, 16)
            }
            HStack(alignment: .bottom, spacing: 8) {
                Button {
                    session.target = selection
                    Haptics.shared.cancelZone()
                    appState.perform(.listen)
                } label: {
                    Image(systemName: "mic.fill")
                        .font(.system(size: 16, weight: .semibold))
                        .foregroundStyle(LLColor.onAmber)
                        .frame(width: 40, height: 40)
                        .background(LLColor.amber)
                        .clipShape(Circle())
                }
                .accessibilityLabel("Speak to this thread")

                TextField("Reply to thread", text: $replyText, axis: .vertical)
                    .llFont(.row)
                    .foregroundStyle(LLColor.ink)
                    .lineLimit(1...5)
                    .focused($replyFocused)
                    .padding(.horizontal, 12)
                    .padding(.vertical, 9)
                    .background(LLColor.panel)
                    .overlay(
                        RoundedRectangle(cornerRadius: LLSpace.s12, style: .continuous)
                            .stroke(replyFocused ? LLColor.amber : LLColor.rule2, lineWidth: 1)
                    )
                    .clipShape(RoundedRectangle(cornerRadius: LLSpace.s12, style: .continuous))

                Button {
                    Task { await sendReply() }
                } label: {
                    if isSending {
                        ProgressView()
                            .tint(LLColor.paper)
                            .frame(width: 40, height: 40)
                            .background(LLColor.ink)
                            .clipShape(Circle())
                    } else {
                        Image(systemName: "arrow.up")
                            .font(.system(size: 16, weight: .bold))
                            .foregroundStyle(LLColor.paper)
                            .frame(width: 40, height: 40)
                            .background(canSend ? LLColor.ink : LLColor.dim.opacity(0.4))
                            .clipShape(Circle())
                    }
                }
                .disabled(!canSend || isSending)
                .accessibilityLabel("Send reply")
            }
            .padding(.horizontal, 16)
            .padding(.vertical, 10)
        }
        .background(LLColor.paper)
        .overlay(alignment: .top) {
            Rectangle().fill(LLColor.rule).frame(height: 1)
        }
    }

    private var canSend: Bool {
        !replyText.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
    }

    private func load() async {
        isLoading = true
        error = nil
        do {
            let loaded = try await session.client.readThread(harness: harness, threadID: threadID, turns: 16)
            detail = loaded
            session.target = .thread(harness: loaded.harness.isEmpty ? harness : loaded.harness, id: threadID, title: loaded.displayTitle)
            session.lamp = .connected
        } catch let err as LandlineError {
            error = err
            session.handle(err)
        } catch {
            self.error = .offline
        }
        isLoading = false
    }

    private func sendReply() async {
        let trimmed = replyText.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty, !isSending else { return }
        isSending = true
        sendError = nil
        replyFocused = false
        do {
            let sent = try await session.client.dispatch(text: trimmed, target: selection, source: "ios")
            session.upsert([sent])
            session.target = selection
            replyText = ""
            Haptics.shared.routed()
            try? await Task.sleep(for: .milliseconds(600))
            await load()
        } catch let err as LandlineError {
            sendError = err
            session.handle(err)
            Haptics.shared.failed()
        } catch {
            sendError = .dispatchFailed
            Haptics.shared.failed()
        }
        isSending = false
    }
}
