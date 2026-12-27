import Foundation
import Security

struct Pairing: Equatable, Sendable {
    var serverURL: URL
    var token: String
    var agentId: String
    var deviceName: String

    var host: String {
        guard let host = serverURL.host() else { return serverURL.absoluteString }
        if let port = serverURL.port { return "\(host):\(port)" }
        return host
    }
}

/// Token and server URL in the Keychain. Uses a shared Keychain access group so the main app,
/// controls, and Share Extension read the same pairing without extra portal App Group setup.
/// Items are readable after the first unlock, so Siri and Quick Record work while locked.
enum KeychainStore {
    private static let service = "app.landline.voice"
    private enum Account: String, CaseIterable {
        case token, serverURL = "server_url", agentId = "agent_id", deviceName = "device_name"
    }

    /// Resolved `$(DEVELOPMENT_TEAM).$(LL_BUNDLE_ID).shared` from Info.plist when signed.
    private static var sharedGroup: String? {
        guard let raw = Bundle.main.object(forInfoDictionaryKey: "LLKeychainAccessGroup") as? String else { return nil }
        let trimmed = raw.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty, !trimmed.hasPrefix("."), !trimmed.contains("$(") else { return nil }
        return trimmed
    }

    static func save(_ pairing: Pairing) {
        set(pairing.token, for: .token)
        set(pairing.serverURL.absoluteString, for: .serverURL)
        set(pairing.agentId, for: .agentId)
        set(pairing.deviceName, for: .deviceName)
    }

    static func load() -> Pairing? {
        if let shared = sharedGroup, let pairing = load(group: shared) {
            return pairing
        }
        // Backward compatibility: migrate any pairing saved before the shared Keychain group was added.
        if let legacy = load(group: nil) {
            if sharedGroup != nil {
                save(legacy)
            }
            return legacy
        }
        #if DEBUG && targetEnvironment(simulator)
        if let sim = loadSimulatorFixture() {
            return sim
        }
        #endif
        return nil
    }

    static func clear() {
        for account in Account.allCases {
            if let shared = sharedGroup {
                SecItemDelete(query(account, group: shared) as CFDictionary)
            }
            SecItemDelete(query(account, group: nil) as CFDictionary)
            #if targetEnvironment(simulator)
            UserDefaults.standard.removeObject(forKey: fallbackKey(account))
            #endif
        }
    }

    private static func load(group: String?) -> Pairing? {
        guard let token = get(.token, group: group), !token.isEmpty,
              let raw = get(.serverURL, group: group), let url = URL(string: raw) else { return nil }
        return Pairing(
            serverURL: url,
            token: token,
            agentId: get(.agentId, group: group) ?? "",
            deviceName: get(.deviceName, group: group) ?? ""
        )
    }

    private static func query(_ account: Account, group: String?) -> [String: Any] {
        var q: [String: Any] = [
            kSecClass as String: kSecClassGenericPassword,
            kSecAttrService as String: service,
            kSecAttrAccount as String: account.rawValue,
        ]
        if let group {
            q[kSecAttrAccessGroup as String] = group
        }
        return q
    }

    private static func set(_ value: String, for account: Account) {
        var wrote = false
        if let shared = sharedGroup {
            SecItemDelete(query(account, group: shared) as CFDictionary)
            var item = query(account, group: shared)
            item[kSecValueData as String] = Data(value.utf8)
            item[kSecAttrAccessible as String] = kSecAttrAccessibleAfterFirstUnlock
            wrote = SecItemAdd(item as CFDictionary, nil) == errSecSuccess
        }
        if !wrote {
            SecItemDelete(query(account, group: nil) as CFDictionary)
            var item = query(account, group: nil)
            item[kSecValueData as String] = Data(value.utf8)
            item[kSecAttrAccessible as String] = kSecAttrAccessibleAfterFirstUnlock
            let status = SecItemAdd(item as CFDictionary, nil)
            #if targetEnvironment(simulator)
            if status != errSecSuccess { UserDefaults.standard.set(value, forKey: fallbackKey(account)) }
            #else
            _ = status
            #endif
        }
    }

    private static func get(_ account: Account, group: String?) -> String? {
        var q = query(account, group: group)
        q[kSecReturnData as String] = true
        q[kSecMatchLimit as String] = kSecMatchLimitOne
        var out: CFTypeRef?
        if SecItemCopyMatching(q as CFDictionary, &out) == errSecSuccess, let data = out as? Data {
            return String(data: data, encoding: .utf8)
        }
        #if targetEnvironment(simulator)
        if group == nil {
            return UserDefaults.standard.string(forKey: fallbackKey(account))
        }
        #endif
        return nil
    }

    #if targetEnvironment(simulator)
    private static func fallbackKey(_ account: Account) -> String { "sim.keychain." + account.rawValue }
    #endif

    #if DEBUG && targetEnvironment(simulator)
    private static func loadSimulatorFixture() -> Pairing? {
        let url = URL(fileURLWithPath: "/tmp/landline-sim-pairing.json")
        guard let data = try? Data(contentsOf: url),
              let raw = try? JSONSerialization.jsonObject(with: data) as? [String: String],
              let token = raw["token"], !token.isEmpty,
              let serverStr = raw["server_url"], let serverURL = URL(string: serverStr) else {
            return nil
        }
        return Pairing(
            serverURL: serverURL,
            token: token,
            agentId: raw["agent_id"] ?? "sim-agent",
            deviceName: raw["device_name"] ?? "Simulator"
        )
    }
    #endif
}
