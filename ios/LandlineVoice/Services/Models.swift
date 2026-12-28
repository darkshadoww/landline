import Foundation

// Codable types for the Landline voice contract. The decoder uses `.convertFromSnakeCase`.

extension KeyedDecodingContainer {
    /// Go encodes a nil slice as `null`. Read it as an empty list.
    func list<T: Decodable>(_ key: Key) -> [T] {
        ((try? decodeIfPresent([T].self, forKey: key)) ?? nil) ?? []
    }
}

enum LLDate {
    private static let plain: ISO8601DateFormatter = {
        let f = ISO8601DateFormatter()
        f.formatOptions = [.withInternetDateTime]
        return f
    }()

    /// Server stamps look like `2026-01-02T15:04:05.000000000Z`. The fraction is kept, so that
    /// dispatches made in the same second keep their order.
    static func parse(_ stamp: String?) -> Date? {
        guard let stamp, !stamp.isEmpty else { return nil }
        guard let dot = stamp.firstIndex(of: ".") else { return plain.date(from: stamp) }
        let digits = stamp[stamp.index(after: dot)...].prefix { $0.isNumber }
        let zone = stamp[stamp.index(after: dot)...].dropFirst(digits.count)
        guard let base = plain.date(from: String(stamp[..<dot]) + (zone.isEmpty ? "Z" : String(zone))) else { return nil }
        return base.addingTimeInterval(Double("0." + digits) ?? 0)
    }

    static func stamp(_ date: Date) -> String { plain.string(from: date) }

    /// `now`, `2m`, `48m`, `3h`, `2d`.
    static func relative(_ date: Date?, now: Date = Date()) -> String {
        guard let date else { return "" }
        let seconds = max(0, Int(now.timeIntervalSince(date)))
        if seconds < 60 { return "now" }
        if seconds < 3600 { return "\(seconds / 60)m" }
        if seconds < 86400 { return "\(seconds / 3600)h" }
        return "\(seconds / 86400)d"
    }

    static func clock(_ seconds: TimeInterval) -> String {
        let total = max(0, Int(seconds))
        return "\(total / 60):" + String(format: "%02d", total % 60)
    }
}

enum DispatchStatus: String, Codable, Hashable {
    case routed, queued, failed, transcribed

    init(from decoder: Decoder) throws {
        let raw = try decoder.singleValueContainer().decode(String.self)
        self = DispatchStatus(rawValue: raw) ?? .routed
    }

    var word: String {
        switch self {
        case .routed, .transcribed: return "Routed"
        case .queued: return "Queued"
        case .failed: return "Not sent"
        }
    }
}

struct AppliedCorrection: Codable, Hashable {
    var heard: String
    var intended: String
    var ruleId: String?
}

struct DispatchTarget: Codable, Hashable {
    var kind: String
    var harness: String?
    var threadId: String?
    var agentId: String?
    var title: String?
    var reason: String?

    var displayTitle: String {
        if let title, !title.isEmpty { return title }
        switch kind {
        case "new_thread": return "New thread"
        case "thread": return threadId ?? "Thread"
        case "agent": return agentId ?? "Landline inbox"
        default: return "Landline inbox"
        }
    }
}

struct DispatchLatency: Codable, Hashable {
    var sttMs: Int?
    var correctMs: Int?
    var routeMs: Int?
    var totalMs: Int?
}

struct Dispatch: Codable, Identifiable, Hashable {
    var id: String
    var rawTranscript: String?
    var transcript: String
    var appliedCorrections: [AppliedCorrection]?
    var provider: String?
    var durationMs: Int?
    var status: DispatchStatus
    var error: String?
    var target: DispatchTarget
    var latency: DispatchLatency?
    var source: String?
    var createdAt: String?
    var correctedAt: String?

    /// A recording that is still on this device (queued or not sent).
    var isLocal: Bool { id.hasPrefix(PendingDispatch.idPrefix) }
    var date: Date? { LLDate.parse(createdAt) }
}

struct VocabTerm: Codable, Identifiable, Hashable {
    var id: String
    var term: String
    var category: String?
    var hits: Int?
    var source: String?
    var createdAt: String?
    var updatedAt: String?
}

struct Correction: Codable, Identifiable, Hashable {
    var id: String
    var heard: String
    var intended: String
    var hits: Int?
    var confidence: Double?
    var source: String?
    var createdAt: String?
    var updatedAt: String?
}

struct VocabStats: Codable, Hashable {
    var totalDispatches: Int?
    var totalCorrectionsApplied: Int?
    var totalLearned: Int?
    var learnedCount: Int?
    var manualCount: Int?
}

struct Vocab: Codable, Hashable {
    var version: Int
    var terms: [VocabTerm]
    var corrections: [Correction]
    var stats: VocabStats?

    enum CodingKeys: String, CodingKey { case version, terms, corrections, stats }

    init(version: Int = 0, terms: [VocabTerm] = [], corrections: [Correction] = [], stats: VocabStats? = nil) {
        self.version = version
        self.terms = terms
        self.corrections = corrections
        self.stats = stats
    }

    init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        version = (try? c.decodeIfPresent(Int.self, forKey: .version)) ?? 0
        terms = c.list(.terms)
        corrections = c.list(.corrections)
        stats = try? c.decodeIfPresent(VocabStats.self, forKey: .stats)
    }

    /// Entries that `Reset Learned` removes: each entry whose source is not `manual`.
    var learnedCount: Int {
        terms.filter { VocabSource($0.source) != .manual }.count + corrections.filter { VocabSource($0.source) != .manual }.count
    }
    var totalCount: Int { terms.count + corrections.count }
}

/// Source badge. `manual` is Manual, `agent:*` is Agent, all other values (`user_edit`, `learned`) are Learned.
enum VocabSource: Hashable {
    case learned, agent, manual

    init(_ api: String?) {
        let value = (api ?? "").lowercased()
        if value == "manual" || value.isEmpty {
            self = .manual
        } else if value.hasPrefix("agent") {
            self = .agent
        } else {
            self = .learned
        }
    }

    var label: String {
        switch self {
        case .learned: return "Learned"
        case .agent: return "Agent"
        case .manual: return "Manual"
        }
    }
}

struct VoiceConfig: Codable, Hashable {
    var provider: String?
    /// `inbox` (default) or `direct`.
    var routingMode: String?
    var autoRoute: Bool?
    var autoLearn: Bool?
    var defaultAgent: String?
    var defaultHarness: String?
}

struct ProviderInfo: Codable, Identifiable, Hashable {
    var id: String
    var label: String
    var configured: Bool
    var supportsBias: Bool?
    var supportsStream: Bool?
    var recommended: Bool?
}

struct PairedDevice: Codable, Identifiable, Hashable {
    var id: String
    var agentId: String?
    var name: String?
    var createdAt: String?
    var lastSeen: String?
}

/// The agent that hosts the Landline inbox. Voice prompts in `inbox` mode go to it.
struct InboxAgentInfo: Codable, Hashable {
    var id: String
    var name: String
    var kind: String?
    var wakeChannel: String?

    var displayName: String {
        if !name.isEmpty { return name }
        if let kind, !kind.isEmpty { return HarnessLabel.name(kind) }
        return id
    }
}

/// Display names for the apps that host threads.
enum HarnessLabel {
    /// `antigravity-app` and `antigravity-cli` are Antigravity, `codex` is Codex, `claude-code` is Claude Code.
    static func name(_ harness: String) -> String {
        let value = harness.lowercased()
        if value.hasPrefix("antigravity") { return "Antigravity" }
        if value.hasPrefix("codex") { return "Codex" }
        if value.hasPrefix("claude") { return "Claude Code" }
        return harness
    }

    /// Known apps first, then the others by name.
    static func sorted(_ names: Set<String>) -> [String] {
        let known = ["Antigravity", "Codex", "Claude Code"]
        return known.filter(names.contains) + names.subtracting(known).sorted()
    }
}

struct IOSUpdateInfo: Decodable, Equatable {
    var latestVersion: String?
    var latestBuild: String?
    var latestCommit: String?
    var testflightUrl: String?
    var releaseUrl: String?
}

struct EmptyOK: Decodable {
    var ok: Bool?
}

struct BrowserGatePermissions: Decodable, Equatable {
    var driverFound: Bool?
    var screenRecording: Bool?
    var accessibility: Bool?
}

struct BrowserGateSessionInfo: Decodable, Identifiable, Equatable, Hashable {
    var id: String
    var pageId: Int?
    var title: String
    var status: String
    var keyboardMode: String?
    var createdAt: String?
    var expiresAt: String?

    var expiresDate: Date? { LLDate.parse(expiresAt) }
}

struct BrowserGateSummary: Decodable, Equatable {
    var enabled: Bool
    var defaultTtlSec: Int?
    var activeSessions: [BrowserGateSessionInfo]
    var activeCount: Int?
    var permissions: BrowserGatePermissions?

    enum CodingKeys: String, CodingKey { case enabled, defaultTtlSec, activeSessions, activeCount, permissions }

    init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        enabled = (try? c.decodeIfPresent(Bool.self, forKey: .enabled)) ?? false
        defaultTtlSec = try? c.decodeIfPresent(Int.self, forKey: .defaultTtlSec)
        activeSessions = c.list(.activeSessions)
        activeCount = try? c.decodeIfPresent(Int.self, forKey: .activeCount)
        permissions = try? c.decodeIfPresent(BrowserGatePermissions.self, forKey: .permissions)
    }
}

struct BrowserGateConfigEnvelope: Decodable {
    var ok: Bool?
    var permissions: BrowserGatePermissions?
    var sessions: [BrowserGateSessionInfo]

    enum CodingKeys: String, CodingKey { case ok, permissions, sessions }

    init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        ok = try? c.decodeIfPresent(Bool.self, forKey: .ok)
        permissions = try? c.decodeIfPresent(BrowserGatePermissions.self, forKey: .permissions)
        sessions = c.list(.sessions)
    }
}

struct VoiceStatus: Decodable {
    var config: VoiceConfig
    var inboxAgent: InboxAgentInfo?
    var effectiveProvider: String?
    var providers: [ProviderInfo]
    var pairedDevices: [PairedDevice]
    var recentDispatches: [Dispatch]
    var iosUpdate: IOSUpdateInfo?
    var browserGate: BrowserGateSummary?

    enum CodingKeys: String, CodingKey { case config, inboxAgent, effectiveProvider, providers, pairedDevices, recentDispatches, iosUpdate, browserGate }

    init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        config = ((try? c.decodeIfPresent(VoiceConfig.self, forKey: .config)) ?? nil) ?? VoiceConfig()
        inboxAgent = try? c.decodeIfPresent(InboxAgentInfo.self, forKey: .inboxAgent)
        effectiveProvider = try? c.decodeIfPresent(String.self, forKey: .effectiveProvider)
        providers = c.list(.providers)
        pairedDevices = c.list(.pairedDevices)
        recentDispatches = c.list(.recentDispatches)
        iosUpdate = try? c.decodeIfPresent(IOSUpdateInfo.self, forKey: .iosUpdate)
        browserGate = try? c.decodeIfPresent(BrowserGateSummary.self, forKey: .browserGate)
    }
}

struct ConfigResponse: Decodable {
    var config: VoiceConfig
    var effectiveProvider: String?
    var providers: [ProviderInfo]
    var iosUpdate: IOSUpdateInfo?

    enum CodingKeys: String, CodingKey { case config, effectiveProvider, providers, iosUpdate }

    init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        config = try c.decode(VoiceConfig.self, forKey: .config)
        effectiveProvider = try? c.decodeIfPresent(String.self, forKey: .effectiveProvider)
        providers = c.list(.providers)
        iosUpdate = try? c.decodeIfPresent(IOSUpdateInfo.self, forKey: .iosUpdate)
    }
}

struct ThreadCandidate: Codable, Identifiable, Hashable {
    var harness: String
    var threadId: String
    var title: String
    var workspace: String?
    var updatedAt: String?
    var lastMessageAt: String?

    enum CodingKeys: String, CodingKey { case harness, threadId = "id", title, workspace, updatedAt, lastMessageAt }

    var id: String { harness + ":" + threadId }
    var date: Date? { LLDate.parse(lastMessageAt) ?? LLDate.parse(updatedAt) }
    var displayTitle: String { title.isEmpty ? threadId : title }
    var harnessLabel: String { HarnessLabel.name(harness) }
    /// The last path component of the workspace.
    var folder: String { (workspace ?? "").split(separator: "/").last.map(String.init) ?? "" }
    /// The workspace folder, then the app.
    var meta: String { [folder, harnessLabel].filter { !$0.isEmpty }.joined(separator: " · ") }
    var selection: TargetSelection { .thread(harness: harness, id: threadId, title: displayTitle) }

    func matches(_ needle: String) -> Bool {
        displayTitle.lowercased().contains(needle) || meta.lowercased().contains(needle)
    }
}

struct ThreadTurn: Codable, Hashable, Identifiable {
    var role: String
    var at: String?
    var text: String

    var id: String { "\(role)-\(at ?? "")-\(text.prefix(32))" }
    var date: Date? { LLDate.parse(at) }
    var isUser: Bool { role.lowercased() == "user" }
}

struct ThreadDetail: Decodable, Hashable {
    var harness: String
    var threadId: String
    var title: String?
    var workspace: String?
    var status: String?
    var lastMessageAt: String?
    var totalTurns: Int?
    var warning: String?
    var turns: [ThreadTurn]

    enum CodingKeys: String, CodingKey {
        case harness, threadId = "id", title, workspace, status, lastMessageAt, totalTurns, warning, turns
    }

    init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        harness = (try? c.decodeIfPresent(String.self, forKey: .harness)) ?? ""
        threadId = (try? c.decodeIfPresent(String.self, forKey: .threadId)) ?? ""
        title = try? c.decodeIfPresent(String.self, forKey: .title)
        workspace = try? c.decodeIfPresent(String.self, forKey: .workspace)
        status = try? c.decodeIfPresent(String.self, forKey: .status)
        lastMessageAt = try? c.decodeIfPresent(String.self, forKey: .lastMessageAt)
        totalTurns = try? c.decodeIfPresent(Int.self, forKey: .totalTurns)
        warning = try? c.decodeIfPresent(String.self, forKey: .warning)
        turns = c.list(.turns)
    }

    var displayTitle: String {
        if let title, !title.isEmpty { return title }
        return threadId
    }
    var harnessLabel: String { HarnessLabel.name(harness) }
    var folder: String { (workspace ?? "").split(separator: "/").last.map(String.init) ?? "" }
    var date: Date? { LLDate.parse(lastMessageAt) }
}

struct ThreadDetailEnvelope: Decodable {
    var ok: Bool?
    var thread: ThreadDetail
}

struct AgentCandidate: Codable, Identifiable, Hashable {
    var id: String
    var name: String
    var kind: String?
    var wakeChannel: String?
    var isInbox: Bool?
}

struct VoiceTargets: Decodable {
    var inboxAgent: InboxAgentInfo?
    var threads: [ThreadCandidate]
    var agents: [AgentCandidate]

    enum CodingKeys: String, CodingKey { case inboxAgent, threads, agents }

    init(inboxAgent: InboxAgentInfo? = nil, threads: [ThreadCandidate] = [], agents: [AgentCandidate] = []) {
        self.inboxAgent = inboxAgent
        self.threads = threads
        self.agents = agents
    }

    init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        inboxAgent = try? c.decodeIfPresent(InboxAgentInfo.self, forKey: .inboxAgent)
        threads = c.list(.threads)
        agents = c.list(.agents)
    }
}

struct PairResponse: Decodable {
    var token: String
    var agentId: String
    var deviceName: String?
    var serverUrl: String?
}

struct DispatchEnvelope: Decodable { var dispatch: Dispatch }

struct DispatchList: Decodable {
    var dispatches: [Dispatch]
    enum CodingKeys: String, CodingKey { case dispatches }
    init(from decoder: Decoder) throws {
        dispatches = try decoder.container(keyedBy: CodingKeys.self).list(.dispatches)
    }
}

struct CorrectResponse: Decodable {
    var dispatch: Dispatch
    var learnedCorrections: [Correction]
    var learnedTerms: [VocabTerm]
    var vocab: Vocab?

    enum CodingKeys: String, CodingKey { case dispatch, learnedCorrections, learnedTerms, vocab }

    init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        dispatch = try c.decode(Dispatch.self, forKey: .dispatch)
        learnedCorrections = c.list(.learnedCorrections)
        learnedTerms = c.list(.learnedTerms)
        vocab = try? c.decodeIfPresent(Vocab.self, forKey: .vocab)
    }
}

struct VocabEnvelope: Decodable { var vocab: Vocab }

struct APIErrorBody: Decodable {
    var ok: Bool?
    var landline: Bool?
    var service: String?
    var code: String?
    var error: String?
    var fix: String?
}

/// One WebSocket event from `GET /v1/voice/stream`.
struct StreamEvent: Decodable {
    var type: String
    var text: String?
    var fullFinal: String?
    var partial: String?
    var code: String?
    var error: String?
    var dispatch: Dispatch?
}

/// The target that the pill shows. It maps to the `mode` and `target_*` fields of the API.
/// The case names are the saved format. Do not rename them.
enum TargetSelection: Codable, Hashable {
    /// Direct fast router: the server matches the prompt to a thread without the inbox agent.
    case auto
    case newThread
    /// Landline inbox: the inbox agent gets the prompt and routes it. This is the default.
    case inbox
    case thread(harness: String, id: String, title: String)
    case agent(id: String, name: String)

    var title: String {
        switch self {
        case .auto: return "Direct fast router"
        case .newThread: return "New thread"
        case .inbox: return "Landline inbox"
        case .thread(_, let id, let title): return title.isEmpty ? id : title
        case .agent(let id, let name): return name.isEmpty ? id : name
        }
    }

    /// Thread titles are truncated in the middle at 22 characters.
    var pillTitle: String {
        let full = title
        guard full.count > 22 else { return full }
        return String(full.prefix(11)) + "…" + String(full.suffix(10))
    }

    var autoRoute: Bool { self == .auto }

    /// Specific thread and new-thread selections apply to one prompt, then return to Landline inbox
    /// so later voice prompts or Action Button captures never silently route into an old thread.
    var isOneShotTarget: Bool {
        switch self {
        case .thread, .newThread: return true
        case .inbox, .auto, .agent: return false
        }
    }

    var mode: String {
        switch self {
        case .auto: return "direct"
        case .newThread: return "new_thread"
        case .inbox: return "inbox"
        case .thread, .agent: return ""
        }
    }

    /// Form and JSON fields for dispatch and commit.
    var fields: [String: String] {
        switch self {
        case .auto, .newThread, .inbox:
            return ["mode": mode]
        case .thread(let harness, let id, _):
            return ["target_harness": harness, "target_thread_id": id]
        case .agent(let id, _):
            return ["target_agent_id": id]
        }
    }

    /// A saved thread or agent stays the same target when its title changes.
    func isSameTarget(as other: TargetSelection) -> Bool {
        switch (self, other) {
        case (.thread(let h1, let id1, _), .thread(let h2, let id2, _)): return h1 == h2 && id1 == id2
        case (.agent(let id1, _), .agent(let id2, _)): return id1 == id2
        default: return self == other
        }
    }

    var localTarget: DispatchTarget {
        switch self {
        case .auto: return DispatchTarget(kind: "none", title: title)
        case .newThread: return DispatchTarget(kind: "new_thread", title: title)
        case .inbox: return DispatchTarget(kind: "agent", title: title)
        case .thread(let harness, let id, let title): return DispatchTarget(kind: "thread", harness: harness, threadId: id, title: title)
        case .agent(let id, let name): return DispatchTarget(kind: "agent", agentId: id, title: name)
        }
    }
}

/// Typed errors. Each one has a message and one fix line.
enum LandlineError: Error, Equatable {
    case notReachable
    case notSecure
    case codeInvalid
    case codeExpired
    case rateLimited
    case unauthorized
    case notPaired
    case dispatchFailed
    case noSpeech
    case offline
    case micDenied
    case cameraDenied
    case server(message: String, fix: String)

    var message: String {
        switch self {
        case .notReachable, .offline: return "No answer from this server."
        case .notSecure: return "This address is not secure."
        case .codeInvalid: return "That code is not correct."
        case .codeExpired: return "That code has expired."
        case .rateLimited: return "Too many attempts."
        case .unauthorized: return "This device is no longer paired."
        case .notPaired: return "Landline is not paired."
        case .dispatchFailed: return "Not sent."
        case .noSpeech: return "No speech was heard."
        case .micDenied: return "Microphone access is off."
        case .cameraDenied: return "Camera access is off."
        case .server(let message, _): return message
        }
    }

    var fix: String {
        switch self {
        case .notReachable, .offline: return "Check the address and that Landline runs on your Mac."
        case .notSecure: return "Use the https address from Landline on your Mac."
        case .codeInvalid: return "Enter the 6 digits shown on your Mac."
        case .codeExpired: return "Make a new code on your Mac."
        case .rateLimited: return "Wait one minute, then try again."
        case .unauthorized: return "Pair again from Landline on your Mac."
        case .notPaired: return "Open the app to pair."
        case .dispatchFailed: return "Tap Retry. The recording is saved on this device."
        case .noSpeech: return "Speak nearer to the microphone, then try again."
        case .micDenied: return "Turn it on in Settings."
        case .cameraDenied: return "Enter the server and code below."
        case .server(_, let fix): return fix
        }
    }

    /// One line for Siri dialogs.
    var spoken: String { fix.isEmpty ? message : message + " " + fix }

    static func sentence(_ text: String) -> String {
        let trimmed = text.trimmingCharacters(in: .whitespacesAndNewlines).replacingOccurrences(of: "—", with: ", ")
        guard let first = trimmed.first else { return "" }
        let body = first.uppercased() + trimmed.dropFirst()
        return body.hasSuffix(".") || body.hasSuffix("?") || body.hasSuffix("!") ? body : body + "."
    }
}
