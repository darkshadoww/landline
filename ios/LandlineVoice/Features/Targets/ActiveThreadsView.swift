import SwiftUI

/// Recent and active threads across the apps on the Mac. Opened from the Home top bar.
/// A tap makes the thread the voice target and goes back to Home.
struct ActiveThreadsView: View {
    @Environment(AppState.self) private var appState

    let session: PairedSession

    @State private var query = ""
    @State private var filter: String?

    private var model: TargetsModel { session.targets }
    private var all: [ThreadCandidate] { model.targets.threads }

    /// The apps that have threads in the list.
    private var harnesses: [String] { HarnessLabel.sorted(Set(all.map(\.harnessLabel))) }

    /// A filter for an app that has no more threads does not apply.
    private var activeFilter: String? {
        guard let filter, harnesses.count > 1, harnesses.contains(filter) else { return nil }
        return filter
    }

    private var threads: [ThreadCandidate] {
        let needle = query.trimmingCharacters(in: .whitespaces).lowercased()
        return all.filter { thread in
            (activeFilter == nil || thread.harnessLabel == activeFilter) && (needle.isEmpty || thread.matches(needle))
        }
    }

    var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 0) {
                inboxRow.llGroup()

                GroupHeader(title: "Threads") {
                    if model.isLoading { ProgressView().controlSize(.small) }
                }
                .padding(.top, 8)

                if harnesses.count > 1 {
                    filters.padding(.bottom, 6)
                }
                if all.count > 6 {
                    SearchField(text: $query).padding(.bottom, 10)
                }

                if !threads.isEmpty {
                    TimelineView(.periodic(from: .now, by: 30)) { timeline in
                        DashedRows(data: threads) { thread in
                            threadRow(thread, now: timeline.date)
                        }
                        .llGroup()
                    }
                } else if model.loadedAt != nil {
                    Text(all.isEmpty ? "No active threads" : "No matches")
                        .llFont(.row)
                        .foregroundStyle(LLColor.dim)
                        .frame(maxWidth: .infinity)
                        .padding(.top, 24)
                }
            }
            .padding(.horizontal, 16)
            .padding(.top, 12)
            .padding(.bottom, 24)
        }
        .scrollDismissesKeyboard(.interactively)
        .refreshable { await model.load(session: session, force: true) }
        .llScreen("Active threads")
        .task { await model.load(session: session) }
    }

    private var inboxRow: some View {
        let selected = session.target == .inbox
        return Button {
            select(.inbox)
        } label: {
            TargetRow(title: TargetSelection.inbox.title, symbol: "tray.full",
                      trailing: session.inboxAgent?.displayName ?? "", selected: selected)
        }
        .buttonStyle(RowPressStyle())
        .accessibilityAddTraits(selected ? .isSelected : [])
    }

    private var filters: some View {
        ScrollView(.horizontal, showsIndicators: false) {
            HStack(spacing: 8) {
                FilterPill(title: "All", selected: activeFilter == nil) { filter = nil }
                ForEach(harnesses, id: \.self) { harness in
                    FilterPill(title: harness, selected: activeFilter == harness) { filter = harness }
                }
            }
            .padding(.horizontal, 16)
        }
        .padding(.horizontal, -16)
    }

    private func threadRow(_ thread: ThreadCandidate, now: Date) -> some View {
        let selected = thread.selection.isSameTarget(as: session.target)
        let time = LLDate.relative(thread.date, now: now)
        return HStack(spacing: 0) {
            Button {
                select(thread.selection)
            } label: {
                HStack(spacing: 10) {
                    VStack(alignment: .leading, spacing: 5) {
                        Text(thread.displayTitle)
                            .llFont(.row)
                            .foregroundStyle(LLColor.ink)
                            .lineLimit(1)
                        HStack(spacing: 8) {
                            HarnessBadge(thread.harnessLabel)
                            if !thread.folder.isEmpty {
                                Text(thread.folder)
                                    .llFont(.meta)
                                    .foregroundStyle(LLColor.dim)
                                    .lineLimit(1)
                                    .truncationMode(.middle)
                            }
                        }
                    }
                    .frame(maxWidth: .infinity, alignment: .leading)
                    if !time.isEmpty {
                        Text(time).llFont(.meta).foregroundStyle(LLColor.dim)
                    }
                    if selected { TargetCheck() }
                }
                .padding(.leading, 14)
                .padding(.trailing, 8)
                .padding(.vertical, 9)
                .frame(minHeight: 44)
                .contentShape(Rectangle())
            }
            .buttonStyle(RowPressStyle())
            .accessibilityLabel([thread.displayTitle, thread.harnessLabel, thread.folder, time].filter { !$0.isEmpty }.joined(separator: ", "))
            .accessibilityAddTraits(selected ? .isSelected : [])

            Button {
                appState.path.append(AppRoute.thread(harness: thread.harness, threadID: thread.threadId))
            } label: {
                Image(systemName: "chevron.right")
                    .font(.system(size: 12, weight: .semibold))
                    .foregroundStyle(LLColor.dim)
                    .frame(width: 36, height: 44)
                    .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            .accessibilityLabel("Open \(thread.displayTitle)")
        }
    }

    /// Sets the voice target and goes back to Home, so that the next prompt goes to it.
    private func select(_ selection: TargetSelection) {
        session.target = selection
        Haptics.shared.cancelZone()
        appState.path = NavigationPath()
    }
}
