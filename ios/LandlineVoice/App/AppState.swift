import SwiftUI
import Observation

struct PairRequest: Equatable, Identifiable {
    let id = UUID()
    var url: String
    var code: String
}

/// App-level state: the session (unpaired or paired) and the pending entry action.
@MainActor
@Observable
final class AppState {
    /// Nil when the device is not paired.
    private(set) var session: PairedSession?
    /// Navigation path of the paired stack.
    var path = NavigationPath()
    /// A `listen` entry action that Home has not started yet.
    var pendingListen = false
    /// A `type` entry action that Home has not started yet.
    var pendingType = false
    /// A pairing deep link that Pairing has not used yet.
    var pendingPair: PairRequest?
    /// A pairing deep link that arrived while the device is paired. It needs one confirmation.
    var replaceRequest: PairRequest?
    /// Shown on Pairing after the server rejected the token.
    var pairingNotice: LandlineError?
    /// A share handoff from the Share Extension that opens the voice-enabled share composer.
    var pendingShare: SharePayload?
    /// Shown once right after pairing so the user can pin Landline in the iOS Share Sheet.
    var showShareSetup = false

    static let shareSetupDoneKey = "landline.share_setup_done"

    init() {
        if let pairing = KeychainStore.load() {
            session = makeSession(pairing)
        }
    }

    func perform(_ action: EntryAction, preserveTarget: Bool = false) {
        switch action {
        case .listen:
            // Not paired: show Pairing and drop the action.
            guard let session else { return }
            if !preserveTarget { session.target = .inbox }
            path = NavigationPath()
            pendingType = false
            pendingListen = true
        case .type:
            guard let session else { return }
            if !preserveTarget { session.target = .inbox }
            path = NavigationPath()
            pendingListen = false
            pendingType = true
        case .pair(let url, let code):
            let request = PairRequest(url: url, code: code)
            if session != nil {
                replaceRequest = request
            } else {
                pendingPair = request
            }
        case .thread(let harness, let threadID):
            guard session != nil else { return }
            pendingListen = false
            pendingType = false
            pendingShare = nil
            path = NavigationPath()
            path.append(AppRoute.thread(harness: harness, threadID: threadID))
        case .gate(let id):
            guard session != nil else { return }
            pendingListen = false
            pendingType = false
            pendingShare = nil
            path = NavigationPath()
            path.append(AppRoute.gate(id: id))
        case .share(let payload):
            guard let session else { return }
            if !preserveTarget { session.target = .inbox }
            pendingListen = false
            pendingType = false
            pendingShare = payload
        }
    }

    func completePairing(_ pairing: Pairing) {
        KeychainStore.save(pairing)
        pairingNotice = nil
        pendingPair = nil
        path = NavigationPath()
        session = makeSession(pairing)
        if !UserDefaults.standard.bool(forKey: Self.shareSetupDoneKey) {
            showShareSetup = true
        }
    }

    func finishShareSetup() {
        UserDefaults.standard.set(true, forKey: Self.shareSetupDoneKey)
        showShareSetup = false
    }

    func unpair() {
        session?.pending.removeAll()
        KeychainStore.clear()
        UserDefaults.standard.removeObject(forKey: PairedSession.targetKey)
        path = NavigationPath()
        pendingListen = false
        pendingType = false
        pendingShare = nil
        session = nil
    }

    /// The server rejected the token. The device must pair again.
    func sessionExpired() {
        guard session != nil else { return }
        KeychainStore.clear()
        path = NavigationPath()
        pendingListen = false
        pendingType = false
        pendingShare = nil
        session = nil
        pairingNotice = .unauthorized
        Haptics.shared.failed()
    }

    func confirmReplace() {
        guard let request = replaceRequest else { return }
        replaceRequest = nil
        unpair()
        pendingPair = request
    }

    private func makeSession(_ pairing: Pairing) -> PairedSession {
        let session = PairedSession(pairing: pairing)
        session.onUnauthorized = { [weak self] in self?.sessionExpired() }
        return session
    }
}
