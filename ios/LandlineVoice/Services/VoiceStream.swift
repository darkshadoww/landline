import Foundation

/// Live transcription over `GET /v1/voice/stream`.
/// Client to server: binary frames of 16 kHz mono PCM16, then one JSON `commit` or `cancel`.
/// Server to client: JSON `partial`, `final`, `routed` and `error` events.
final class VoiceStream: NSObject, URLSessionWebSocketDelegate, @unchecked Sendable {
    enum Event {
        case opened
        case transcript(fullFinal: String, partial: String)
        case transcribed(String)
        case routed(Dispatch)
        /// The stream cannot be used. `code` is the server error code when there is one.
        case failed(code: String?)
    }

    /// Called on the main actor.
    var onEvent: (@MainActor (Event) -> Void)?

    private let queue = DispatchQueue(label: "app.landline.voice.stream")
    private var session: URLSession?
    private var task: URLSessionWebSocketTask?
    private var isOpen = false
    private var isFinished = false
    private var backlog: [Data] = []
    private var backlogBytes = 0
    private var pendingCommit: Data?

    /// Audio that arrives before the socket is open is kept, up to 60 s.
    private static let backlogLimit = 16_000 * 2 * 60

    init(baseURL: URL, token: String) {
        super.init()
        var parts = URLComponents(url: baseURL.appending(path: "v1/voice/stream"), resolvingAgainstBaseURL: false)
        parts?.scheme = baseURL.scheme?.lowercased() == "http" ? "ws" : "wss"
        guard let url = parts?.url else {
            isFinished = true
            return
        }
        var request = URLRequest(url: url, timeoutInterval: 6)
        request.setValue("Bearer " + token, forHTTPHeaderField: "Authorization")
        let delegateQueue = OperationQueue()
        delegateQueue.underlyingQueue = queue
        delegateQueue.maxConcurrentOperationCount = 1
        let config = URLSessionConfiguration.ephemeral
        config.waitsForConnectivity = false
        let session = URLSession(configuration: config, delegate: self, delegateQueue: delegateQueue)
        self.session = session
        let task = session.webSocketTask(with: request)
        task.maximumMessageSize = 4 << 20
        self.task = task
    }

    func connect() {
        queue.async {
            guard !self.isFinished, let task = self.task else {
                self.emit(.failed(code: nil))
                return
            }
            task.resume()
            self.listen()
        }
        // A socket that does not open in 4 s is not used. The local recording is sent in its place.
        queue.asyncAfter(deadline: .now() + 4) {
            if !self.isOpen { self.finish(code: nil) }
        }
    }

    /// Sends one PCM16 chunk. Safe to call from the capture queue.
    func send(pcm: Data) {
        queue.async {
            guard !self.isFinished else { return }
            guard self.isOpen else {
                if self.backlogBytes < Self.backlogLimit {
                    self.backlog.append(pcm)
                    self.backlogBytes += pcm.count
                }
                return
            }
            self.write(.data(pcm))
        }
    }

    /// Ends the audio and asks the server to route. The answer is a `routed` or `failed` event.
    func commit(target: TargetSelection, durationMs: Int) {
        var body: [String: Any] = ["type": "commit", "auto_route": target.autoRoute, "duration_ms": durationMs]
        for (key, value) in target.fields { body[key] = value }
        guard let data = try? JSONSerialization.data(withJSONObject: body) else { return }
        queue.async {
            guard !self.isFinished else {
                self.emit(.failed(code: nil))
                return
            }
            if self.isOpen {
                self.write(.string(String(decoding: data, as: UTF8.self)))
            } else {
                self.pendingCommit = data
            }
        }
    }

    /// Ends the audio and asks the server for final corrected text without routing.
    /// The answer is a `transcribed` or `failed` event.
    func transcribe() {
        let data = Data("{\"type\":\"transcribe\"}".utf8)
        queue.async {
            guard !self.isFinished else {
                self.emit(.failed(code: nil))
                return
            }
            if self.isOpen {
                self.write(.string(String(decoding: data, as: UTF8.self)))
            } else {
                self.pendingCommit = data
            }
        }
    }

    /// Discards the stream. The server makes no dispatch.
    func cancel() {
        queue.async {
            guard !self.isFinished else { return }
            self.isFinished = true
            if self.isOpen {
                self.task?.send(.string("{\"type\":\"cancel\"}")) { _ in }
            }
            self.task?.cancel(with: .normalClosure, reason: nil)
            self.session?.invalidateAndCancel()
            self.backlog = []
        }
    }

    // MARK: Stream queue

    private func write(_ message: URLSessionWebSocketTask.Message) {
        task?.send(message) { [weak self] error in
            guard let self, error != nil else { return }
            self.queue.async { self.finish(code: nil) }
        }
    }

    private func listen() {
        task?.receive { [weak self] result in
            guard let self else { return }
            self.queue.async {
                guard !self.isFinished else { return }
                switch result {
                case .failure:
                    self.finish(code: nil)
                case .success(let message):
                    switch message {
                    case .string(let text): self.handle(Data(text.utf8))
                    case .data(let data): self.handle(data)
                    @unknown default: break
                    }
                    self.listen()
                }
            }
        }
    }

    private func handle(_ data: Data) {
        guard let event = try? LandlineClient.decode(StreamEvent.self, from: data) else { return }
        switch event.type {
        case "partial", "final":
            emit(.transcript(fullFinal: event.fullFinal ?? "", partial: event.partial ?? ""))
        case "transcribed":
            isFinished = true
            emit(.transcribed(event.text ?? ""))
            close()
        case "routed":
            if let dispatch = event.dispatch {
                isFinished = true
                emit(.routed(dispatch))
                close()
            } else {
                finish(code: nil)
            }
        case "error":
            finish(code: event.code ?? "error")
        default:
            break
        }
    }

    private func finish(code: String?) {
        guard !isFinished else { return }
        isFinished = true
        backlog = []
        emit(.failed(code: code))
        close()
    }

    private func close() {
        task?.cancel(with: .normalClosure, reason: nil)
        session?.finishTasksAndInvalidate()
    }

    private func emit(_ event: Event) {
        let handler = onEvent
        Task { @MainActor in handler?(event) }
    }

    // MARK: URLSessionWebSocketDelegate

    func urlSession(_ session: URLSession, webSocketTask: URLSessionWebSocketTask, didOpenWithProtocol protocol: String?) {
        guard !isFinished else { return }
        isOpen = true
        for chunk in backlog { write(.data(chunk)) }
        backlog = []
        backlogBytes = 0
        emit(.opened)
        if let commit = pendingCommit {
            pendingCommit = nil
            write(.string(String(decoding: commit, as: UTF8.self)))
        }
    }

    func urlSession(_ session: URLSession, webSocketTask: URLSessionWebSocketTask, didCloseWith closeCode: URLSessionWebSocketTask.CloseCode, reason: Data?) {
        finish(code: nil)
    }

    func urlSession(_ session: URLSession, task: URLSessionTask, didCompleteWithError error: Error?) {
        finish(code: nil)
    }
}
