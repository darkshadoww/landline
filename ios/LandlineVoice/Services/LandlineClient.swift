import Foundation

/// REST client for the Landline voice API. All calls use the bearer token of this device.
struct LandlineClient: Sendable {
    let baseURL: URL
    let token: String

    private static let session: URLSession = {
        let config = URLSessionConfiguration.ephemeral
        config.timeoutIntervalForRequest = 20
        config.waitsForConnectivity = false
        return URLSession(configuration: config)
    }()

    private static let decoder: JSONDecoder = {
        let d = JSONDecoder()
        d.keyDecodingStrategy = .convertFromSnakeCase
        return d
    }()

    static func decode<T: Decodable>(_ type: T.Type, from data: Data) throws -> T {
        try decoder.decode(type, from: data)
    }

    static func fromKeychain() throws -> LandlineClient {
        guard let pairing = KeychainStore.load() else { throw LandlineError.notPaired }
        return LandlineClient(baseURL: pairing.serverURL, token: pairing.token)
    }

    // MARK: Pairing (no token)

    /// Accepts `https://` addresses, and `http://` for loopback, private LAN (RFC1918 / Tailscale CGNAT / .local).
    static func normalize(_ text: String) -> Result<URL, LandlineError> {
        var raw = text.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !raw.isEmpty, raw != "https://", raw != "http://" else { return .failure(.notReachable) }
        if !raw.contains("://") { raw = "https://" + raw }
        guard var parts = URLComponents(string: raw), let host = parts.host, !host.isEmpty else { return .failure(.notReachable) }
        let scheme = (parts.scheme ?? "").lowercased()
        guard scheme == "https" || (scheme == "http" && isPrivateOrLocalHost(host)) else { return .failure(.notSecure) }
        parts.scheme = scheme
        parts.query = nil
        parts.fragment = nil
        while parts.path.hasSuffix("/") { parts.path.removeLast() }
        guard let url = parts.url else { return .failure(.notReachable) }
        return .success(url)
    }

    private static func isPrivateOrLocalHost(_ host: String) -> Bool {
        let h = host.lowercased()
        if ["127.0.0.1", "localhost", "::1"].contains(h) || h.hasSuffix(".local") {
            return true
        }
        let octets = h.split(separator: ".").compactMap { Int($0) }
        guard octets.count == 4 else { return false }
        if octets[0] == 10 { return true }
        if octets[0] == 192 && octets[1] == 168 { return true }
        if octets[0] == 172 && (16...31).contains(octets[1]) { return true }
        if octets[0] == 100 && (64...127).contains(octets[1]) { return true }
        return false
    }

    /// True when a Landline server answers: `/healthz` with `service: landline`,
    /// or `/v1/voice/status` without a token with `landline: true`.
    static func probe(_ url: URL) async -> Bool {
        if let (data, response) = try? await raw(url: url.appending(path: "healthz"), timeout: 6),
           response.statusCode == 200,
           let body = try? decode(APIErrorBody.self, from: data), body.service == "landline" {
            return true
        }
        if let (data, response) = try? await raw(url: url.appending(path: "v1/voice/status"), timeout: 6),
           let body = try? decode(APIErrorBody.self, from: data) {
            return body.landline == true || (response.statusCode == 200 && body.ok == true)
        }
        return false
    }

    static func pair(server: URL, code: String, deviceName: String) async throws -> PairResponse {
        var request = URLRequest(url: server.appending(path: "v1/voice/pair/complete"), timeoutInterval: 15)
        request.httpMethod = "POST"
        request.setValue("application/json", forHTTPHeaderField: "Content-Type")
        request.httpBody = try JSONSerialization.data(withJSONObject: ["code": code, "device_name": deviceName])
        return try await perform(request)
    }

    private static func raw(url: URL, timeout: TimeInterval) async throws -> (Data, HTTPURLResponse) {
        var request = URLRequest(url: url, timeoutInterval: timeout)
        request.cachePolicy = .reloadIgnoringLocalCacheData
        let (data, response) = try await session.data(for: request)
        guard let http = response as? HTTPURLResponse else { throw LandlineError.notReachable }
        return (data, http)
    }

    // MARK: Status and config

    func status() async throws -> VoiceStatus { try await get("v1/voice/status") }

    func registerPushToken(_ token: String, environment: String, bundleID: String) async throws {
        let _: EmptyOK = try await send("POST", "v1/voice/push-token", json: [
            "token": token,
            "environment": environment,
            "bundle_id": bundleID,
        ])
    }

    func updateConfig(
        provider: String? = nil,
        autoLearn: Bool? = nil,
        keyProvider: String? = nil,
        apiKey: String? = nil
    ) async throws -> ConfigResponse {
        var body: [String: Any] = [:]
        if let provider { body["provider"] = provider }
        if let autoLearn { body["auto_learn"] = autoLearn }
        if let keyProvider, let apiKey, !apiKey.isEmpty {
            body["key_provider"] = keyProvider
            body["api_key"] = apiKey
        }
        return try await send("PUT", "v1/voice/config", json: body)
    }

    func targets() async throws -> VoiceTargets { try await get("v1/voice/targets") }

    func readThread(harness: String, threadID: String, turns: Int = 16) async throws -> ThreadDetail {
        let envelope: ThreadDetailEnvelope = try await get("v1/voice/thread", query: [
            URLQueryItem(name: "harness", value: harness),
            URLQueryItem(name: "thread_id", value: threadID),
            URLQueryItem(name: "turns", value: String(turns)),
        ])
        return envelope.thread
    }

    // MARK: Browser Gate (authenticated)

    func setBrowserGateEnabled(_ enabled: Bool) async throws -> BrowserGateConfigEnvelope {
        try await send("PUT", "v1/voice/gate/config", json: ["enabled": enabled])
    }

    func doneBrowserGateSession(id: String) async throws {
        let _: EmptyOK = try await send("POST", "v1/voice/gate/sessions/\(id)/done", json: [:])
    }

    func closeBrowserGateSession(id: String) async throws {
        let _: EmptyOK = try await send("DELETE", "v1/voice/gate/sessions/\(id)", json: nil)
    }

    // MARK: Dispatch

    func dispatches(limit: Int) async throws -> [Dispatch] {
        let list: DispatchList = try await get("v1/voice/dispatches", query: [URLQueryItem(name: "limit", value: String(limit))])
        return list.dispatches
    }

    /// Text dispatch (Siri). `POST /v1/voice/dispatch {text, mode: "inbox"}`.
    func dispatch(text: String, target: TargetSelection = .inbox, source: String = "siri") async throws -> Dispatch {
        var body: [String: Any] = ["text": text, "auto_route": target.autoRoute, "source": source]
        for (key, value) in target.fields { body[key] = value }
        let envelope: DispatchEnvelope = try await send("POST", "v1/voice/dispatch", json: body, timeout: 60)
        return envelope.dispatch
    }

    /// Audio dispatch: multipart upload of a local m4a recording.
    func dispatch(audio file: URL, durationMs: Int, target: TargetSelection) async throws -> Dispatch {
        let boundary = "landline-" + UUID().uuidString
        var fields = target.fields
        fields["auto_route"] = target.autoRoute ? "true" : "false"
        fields["duration_ms"] = String(durationMs)
        fields["source"] = "ios"
        var body = Data()
        for (key, value) in fields.sorted(by: { $0.key < $1.key }) {
            body.append(Data("--\(boundary)\r\nContent-Disposition: form-data; name=\"\(key)\"\r\n\r\n\(value)\r\n".utf8))
        }
        body.append(Data("--\(boundary)\r\nContent-Disposition: form-data; name=\"audio\"; filename=\"prompt.m4a\"\r\nContent-Type: audio/mp4\r\n\r\n".utf8))
        body.append(try Data(contentsOf: file, options: .mappedIfSafe))
        body.append(Data("\r\n--\(boundary)--\r\n".utf8))

        var request = authorized("POST", "v1/voice/dispatch", timeout: 180)
        request.setValue("multipart/form-data; boundary=\(boundary)", forHTTPHeaderField: "Content-Type")
        request.httpBody = body
        let envelope: DispatchEnvelope = try await Self.perform(request)
        return envelope.dispatch
    }

    /// Share dispatch: sends shared URLs/text with optional dictated/typed instructions and optional fallback voice audio.
    func share(
        urls: [String],
        title: String?,
        text: String?,
        note: String,
        audioFile: URL?,
        target: TargetSelection
    ) async throws -> Dispatch {
        let trimmedNote = note.trimmingCharacters(in: .whitespacesAndNewlines)
        let trimmedText = (text ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
        let trimmedTitle = (title ?? "").trimmingCharacters(in: .whitespacesAndNewlines)

        if let audioFile, FileManager.default.fileExists(atPath: audioFile.path) {
            let boundary = "landline-share-" + UUID().uuidString
            var body = Data()
            func appendField(_ name: String, _ value: String) {
                guard !value.isEmpty else { return }
                body.append(Data("--\(boundary)\r\nContent-Disposition: form-data; name=\"\(name)\"\r\n\r\n\(value)\r\n".utf8))
            }
            appendField("source", "ios-share")
            appendField("note", trimmedNote)
            appendField("text", trimmedText)
            appendField("title", trimmedTitle)
            for u in urls { appendField("url", u) }
            for (k, v) in target.fields.sorted(by: { $0.key < $1.key }) { appendField(k, v) }
            body.append(Data("--\(boundary)\r\nContent-Disposition: form-data; name=\"files\"; filename=\"voice-instruction.m4a\"\r\nContent-Type: audio/mp4\r\n\r\n".utf8))
            body.append(try Data(contentsOf: audioFile, options: .mappedIfSafe))
            body.append(Data("\r\n--\(boundary)--\r\n".utf8))

            var request = authorized("POST", "v1/voice/share", timeout: 180)
            request.setValue("multipart/form-data; boundary=\(boundary)", forHTTPHeaderField: "Content-Type")
            request.httpBody = body
            let envelope: DispatchEnvelope = try await Self.perform(request)
            return envelope.dispatch
        }

        var body: [String: Any] = ["source": "ios-share"]
        if !trimmedNote.isEmpty { body["note"] = trimmedNote }
        if !trimmedText.isEmpty { body["text"] = trimmedText }
        if !trimmedTitle.isEmpty { body["title"] = trimmedTitle }
        if !urls.isEmpty { body["urls"] = urls }
        for (key, value) in target.fields { body[key] = value }
        let envelope: DispatchEnvelope = try await send("POST", "v1/voice/share", json: body, timeout: 60)
        return envelope.dispatch
    }

    func correct(id: String, text: String, reRoute: Bool) async throws -> CorrectResponse {
        let safe = id.addingPercentEncoding(withAllowedCharacters: .urlPathAllowed) ?? id
        return try await send("POST", "v1/voice/dispatches/\(safe)/correct", json: ["corrected_text": text, "re_route": reRoute])
    }

    // MARK: Vocabulary

    func vocab() async throws -> Vocab { try await get("v1/voice/vocab") }

    func addTerm(_ term: String, category: String?) async throws -> Vocab {
        var body: [String: Any] = ["term": term, "source": "manual"]
        if let category, !category.isEmpty { body["category"] = category }
        let envelope: VocabEnvelope = try await send("POST", "v1/voice/vocab/term", json: body)
        return envelope.vocab
    }

    func deleteTerm(id: String) async throws -> Vocab {
        let envelope: VocabEnvelope = try await send("DELETE", "v1/voice/vocab/term/" + id)
        return envelope.vocab
    }

    func addCorrection(heard: String, intended: String) async throws -> Vocab {
        let envelope: VocabEnvelope = try await send("POST", "v1/voice/vocab/correction", json: ["heard": heard, "intended": intended, "source": "manual"])
        return envelope.vocab
    }

    func deleteCorrection(id: String) async throws -> Vocab {
        let envelope: VocabEnvelope = try await send("DELETE", "v1/voice/vocab/correction/" + id)
        return envelope.vocab
    }

    func resetVocab(scope: String) async throws -> Vocab {
        let envelope: VocabEnvelope = try await send("POST", "v1/voice/vocab/reset", json: ["scope": scope])
        return envelope.vocab
    }

    // MARK: Transport

    private func authorized(_ method: String, _ path: String, query: [URLQueryItem] = [], timeout: TimeInterval = 20) -> URLRequest {
        var url = baseURL.appending(path: path)
        if !query.isEmpty { url.append(queryItems: query) }
        var request = URLRequest(url: url, timeoutInterval: timeout)
        request.httpMethod = method
        request.cachePolicy = .reloadIgnoringLocalCacheData
        request.setValue("Bearer " + token, forHTTPHeaderField: "Authorization")
        return request
    }

    private func get<T: Decodable>(_ path: String, query: [URLQueryItem] = []) async throws -> T {
        try await Self.perform(authorized("GET", path, query: query))
    }

    private func send<T: Decodable>(_ method: String, _ path: String, json: [String: Any]? = nil, timeout: TimeInterval = 20) async throws -> T {
        var request = authorized(method, path, timeout: timeout)
        if let json {
            request.setValue("application/json", forHTTPHeaderField: "Content-Type")
            request.httpBody = try JSONSerialization.data(withJSONObject: json)
        }
        return try await Self.perform(request)
    }

    private static func perform<T: Decodable>(_ request: URLRequest) async throws -> T {
        let data: Data
        let response: URLResponse
        do {
            (data, response) = try await session.data(for: request)
        } catch let error as URLError where error.code == .cancelled {
            throw CancellationError()
        } catch {
            throw LandlineError.offline
        }
        guard let http = response as? HTTPURLResponse else { throw LandlineError.offline }
        guard (200..<300).contains(http.statusCode) else { throw failure(status: http.statusCode, data: data) }
        do {
            return try decode(T.self, from: data)
        } catch {
            throw LandlineError.server(message: "The server sent an answer that this app cannot read.", fix: "Update Landline on your Mac and this app.")
        }
    }

    private static func failure(status: Int, data: Data) -> LandlineError {
        let body = try? decode(APIErrorBody.self, from: data)
        switch body?.code ?? "" {
        case "code_invalid": return .codeInvalid
        case "code_expired": return .codeExpired
        case "rate_limited": return .rateLimited
        case "unauthorized": return .unauthorized
        default: break
        }
        if status == 401 { return .unauthorized }
        if status == 429 { return .rateLimited }
        if status == 422 { return .noSpeech }
        if status == 502 || status == 503 || status == 504, body?.error == nil { return .offline }
        let message = LandlineError.sentence(body?.error ?? "The server refused the request (\(status))")
        let fix = LandlineError.sentence(body?.fix ?? "")
        return .server(message: message, fix: fix.isEmpty ? "Try again." : fix)
    }
}
