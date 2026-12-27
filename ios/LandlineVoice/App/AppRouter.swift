import Foundation

/// Payload handed off from the Share Extension (`landline://share?...`) to the main app
/// so the microphone can start recording automatically in foreground audio context.
struct SharePayload: Equatable, Hashable, Identifiable {
    let id = UUID()
    var urls: [String]
    var title: String?
    var text: String?
}

/// One action from a system entry point: deep link, quick action, Siri, control or widget.
enum EntryAction: Equatable {
    case listen
    case type
    case pair(url: String, code: String)
    case thread(harness: String, threadID: String)
    case gate(id: String)
    case share(SharePayload)
}

/// Navigation destinations of the paired stack.
enum AppRoute: Hashable {
    case history
    case settings
    case threads
    case thread(harness: String, threadID: String)
    case gate(id: String)
    case dispatch(String)
}

/// Destinations below Settings. They share the settings model.
enum SettingsRoute: Hashable {
    case corrections
    case terms
    case guide(ShortcutKind)
}

/// The fast entry points, in the order of the Shortcuts group in Settings.
enum ShortcutKind: String, Hashable, CaseIterable {
    case shareSheet, actionButton, lockScreen, homeWidget, controlCenter, backTap, siri, appIcon

    var title: String {
        switch self {
        case .shareSheet: return "Share Sheet"
        case .actionButton: return "Action Button"
        case .lockScreen: return "Lock Screen"
        case .homeWidget: return "Home Screen Widget"
        case .controlCenter: return "Control Center"
        case .backTap: return "Back Tap"
        case .siri: return "Siri"
        case .appIcon: return "App Icon"
        }
    }
}

/// All entry points produce one `EntryAction` and call `handle(_:)`.
/// The router waits until `RootView` is on screen, then acts.
@MainActor
final class AppRouter {
    static let shared = AppRouter()

    static let scheme = "landline"
    static let listenShortcutType = "listen"
    static let typeShortcutType = "type"

    private weak var state: AppState?
    private var ready = false
    private var waiting: [EntryAction] = []

    private init() {}

    func attach(_ state: AppState) {
        self.state = state
    }

    /// The paired session, for work that starts with no screen in front.
    var session: PairedSession? { state?.session }

    func rootDidAppear() {
        ready = true
        let actions = waiting
        waiting = []
        actions.forEach(handle)
    }

    func handle(_ action: EntryAction) {
        guard ready, let state else {
            waiting.append(action)
            return
        }
        state.perform(action)
    }

    func handle(url: URL) {
        if let action = Self.parse(url) { handle(action) }
    }

    func handle(shortcutType: String) {
        switch shortcutType {
        case Self.listenShortcutType: handle(.listen)
        case Self.typeShortcutType: handle(.type)
        default: break
        }
    }

    /// `landline://listen`, `landline://type`, and `landline://pair?url=<url>&code=<6 digits>`.
    /// Other hosts, such as `landline://home` from the Live Activity, open the app with no action.
    static func parse(_ url: URL) -> EntryAction? {
        guard url.scheme?.lowercased() == scheme,
              let parts = URLComponents(url: url, resolvingAgainstBaseURL: false) else { return nil }
        let command = (parts.host ?? parts.path.trimmingCharacters(in: CharacterSet(charactersIn: "/"))).lowercased()
        switch command {
        case "listen":
            return .listen
        case "type":
            return .type
        case "pair":
            let items = parts.queryItems ?? []
            let server = items.first { $0.name == "url" }?.value ?? ""
            let code = (items.first { $0.name == "code" }?.value ?? "").filter(\.isNumber)
            guard !server.isEmpty else { return nil }
            return .pair(url: server, code: String(code.prefix(6)))
        case "thread":
            let items = parts.queryItems ?? []
            let value: (String) -> String = { name in
                items.first { $0.name == name }?.value?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
            }
            let threadID = !value("thread_id").isEmpty ? value("thread_id") : (!value("threadId").isEmpty ? value("threadId") : value("id"))
            guard !threadID.isEmpty else { return nil }
            let rawHarness = value("harness")
            let harness = rawHarness.isEmpty ? "antigravity-app" : rawHarness
            return .thread(harness: harness, threadID: threadID)
        case "gate":
            let items = parts.queryItems ?? []
            let id = items.first { $0.name == "id" }?.value?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
            guard !id.isEmpty else { return nil }
            return .gate(id: id)
        case "share":
            let items = parts.queryItems ?? []
            let urls = items
                .filter { $0.name == "url" }
                .compactMap { $0.value?.trimmingCharacters(in: .whitespacesAndNewlines) }
                .filter { !$0.isEmpty }
            let rawTitle = items.first { $0.name == "title" }?.value?.trimmingCharacters(in: .whitespacesAndNewlines)
            let rawText = items.first { $0.name == "text" }?.value?.trimmingCharacters(in: .whitespacesAndNewlines)
            let title = (rawTitle?.isEmpty == false) ? rawTitle : nil
            let text = (rawText?.isEmpty == false) ? rawText : nil
            guard !urls.isEmpty || text != nil || title != nil else { return nil }
            return .share(SharePayload(urls: urls, title: title, text: text))
        default:
            return nil
        }
    }
}
