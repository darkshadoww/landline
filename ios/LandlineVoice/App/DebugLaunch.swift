#if DEBUG
import Foundation

/// Launch arguments for Simulator checks in Debug builds. Release builds do not contain this code.
///
///     xcrun simctl launch booted app.landline.voice -LLEntry "landline://listen"
///     xcrun simctl launch booted app.landline.voice -LLRoute settings
///     xcrun simctl launch booted app.landline.voice -LLSheet targets
///
/// `-LLEntry` takes the same URLs as the `landline://` scheme and goes through `AppRouter`,
/// without the system "Open in Landline?" dialog. `-LLRoute` opens `settings`, `history`, `threads`, `corrections`, `terms`, `dispatch:<id>` or `guide:<kind>`.
@MainActor
enum DebugLaunch {
    /// `-LLSheet targets` opens the target picker when Home appears.
    static var opensTargets: Bool { UserDefaults.standard.string(forKey: "LLSheet") == "targets" }

    static func apply(to state: AppState) {
        let defaults = UserDefaults.standard
        if defaults.bool(forKey: "LLUnpair") {
            state.unpair()
        }
        if let entry = defaults.string(forKey: "LLEntry"), let url = URL(string: entry) {
            AppRouter.shared.handle(url: url)
        }
        guard state.session != nil, let route = defaults.string(forKey: "LLRoute") else { return }
        switch route {
        case "settings":
            state.path.append(AppRoute.settings)
        case "history":
            state.path.append(AppRoute.history)
        case "threads":
            state.path.append(AppRoute.threads)
        case "corrections":
            state.path.append(AppRoute.settings)
            state.path.append(SettingsRoute.corrections)
        case "terms":
            state.path.append(AppRoute.settings)
            state.path.append(SettingsRoute.terms)
        default:
            // `dispatch:<id>` opens one dispatch. `guide:<kind>` opens one shortcut guide.
            if route.hasPrefix("dispatch:") {
                state.path.append(AppRoute.dispatch(String(route.dropFirst("dispatch:".count))))
            } else if route.hasPrefix("guide:"), let kind = ShortcutKind(rawValue: String(route.dropFirst("guide:".count))) {
                state.path.append(AppRoute.settings)
                state.path.append(SettingsRoute.guide(kind))
            }
        }
    }
}
#endif
