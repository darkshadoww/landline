import Foundation
import UIKit

/// Authenticated bidirectional WebSocket client for `/v1/voice/gate/stream?id=<sessionID>`.
/// Uses the paired iPhone Bearer token; receives binary JPEG frames and JSON control events.
final class BrowserGateStream: NSObject, URLSessionWebSocketDelegate, @unchecked Sendable {
    enum Event {
        case connected
        case frame(UIImage)
        case meta(title: String, keyboardMode: String, viewMode: String, expiresAt: Date?, solved: Bool)
        case sheet(active: Bool, app: String?)
        case inputHint(mode: String, autoOpen: Bool)
        case crop(viewMode: String)
        case solved
        case done
        case closed(reason: String)
        case error(String)
        case disconnected
    }

    var onEvent: (@MainActor (Event) -> Void)?

    private let queue = DispatchQueue(label: "app.landline.browsergate.stream")
    private var session: URLSession?
    private var task: URLSessionWebSocketTask?
    private var isClosed = false

    init(baseURL: URL, token: String, sessionID: String) {
        super.init()
        var parts = URLComponents(url: baseURL.appending(path: "v1/voice/gate/stream"), resolvingAgainstBaseURL: false)
        parts?.scheme = baseURL.scheme?.lowercased() == "http" ? "ws" : "wss"
        parts?.queryItems = [URLQueryItem(name: "id", value: sessionID)]
        guard let url = parts?.url else {
            isClosed = true
            return
        }
        var request = URLRequest(url: url, timeoutInterval: 10)
        request.setValue("Bearer " + token, forHTTPHeaderField: "Authorization")
        let delegateQueue = OperationQueue()
        delegateQueue.underlyingQueue = queue
        delegateQueue.maxConcurrentOperationCount = 1
        let config = URLSessionConfiguration.ephemeral
        config.waitsForConnectivity = false
        let urlSession = URLSession(configuration: config, delegate: self, delegateQueue: delegateQueue)
        self.session = urlSession
        let wsTask = urlSession.webSocketTask(with: request)
        wsTask.maximumMessageSize = 4 << 20
        self.task = wsTask
    }

    func connect() {
        queue.async {
            guard !self.isClosed, let task = self.task else {
                self.emit(.error("Invalid server address"))
                return
            }
            task.resume()
            self.listen()
        }
    }

    func send(_ payload: [String: Any]) {
        guard let data = try? JSONSerialization.data(withJSONObject: payload),
              let text = String(data: data, encoding: .utf8) else { return }
        queue.async {
            guard !self.isClosed, let task = self.task else { return }
            task.send(.string(text)) { _ in }
        }
    }

    func disconnect() {
        queue.async {
            guard !self.isClosed else { return }
            self.isClosed = true
            self.task?.cancel(with: .normalClosure, reason: nil)
            self.task = nil
            self.session?.invalidateAndCancel()
            self.session = nil
        }
    }

    private func listen() {
        guard !isClosed, let task else { return }
        task.receive { [weak self] result in
            guard let self, !self.isClosed else { return }
            switch result {
            case .success(let message):
                switch message {
                case .data(let data):
                    if let img = UIImage(data: data) {
                        self.emit(.frame(img))
                    }
                case .string(let text):
                    self.handleJSON(text)
                @unknown default:
                    break
                }
                self.listen()
            case .failure:
                if !self.isClosed {
                    self.isClosed = true
                    self.emit(.disconnected)
                }
            }
        }
    }

    private func handleJSON(_ text: String) {
        guard let data = text.data(using: .utf8),
              let obj = (try? JSONSerialization.jsonObject(with: data)) as? [String: Any],
              let ev = obj["event"] as? String else { return }
        switch ev {
        case "ready":
            emit(.connected)
        case "meta":
            let title = obj["title"] as? String ?? "Verification"
            let kbd = obj["keyboard_mode"] as? String ?? "text"
            let vm = obj["view_mode"] as? String ?? "fit"
            let exp = LLDate.parse(obj["expires_at"] as? String)
            let solved = obj["solved"] as? Bool ?? false
            emit(.meta(title: title, keyboardMode: kbd, viewMode: vm, expiresAt: exp, solved: solved))
        case "sheet":
            let active = obj["active"] as? Bool ?? false
            let app = obj["app"] as? String
            emit(.sheet(active: active, app: app))
        case "inputHint":
            let mode = obj["mode"] as? String ?? "text"
            let autoOpen = obj["auto_open"] as? Bool ?? false
            emit(.inputHint(mode: mode, autoOpen: autoOpen))
        case "crop":
            let vm = obj["view_mode"] as? String ?? "fit"
            emit(.crop(viewMode: vm))
        case "solved":
            emit(.solved)
        case "done":
            emit(.done)
        case "closed", "superseded":
            let reason = obj["reason"] as? String ?? ev
            emit(.closed(reason: reason))
        case "error":
            let msg = obj["message"] as? String ?? "Connection error"
            emit(.error(msg))
        default:
            break
        }
    }

    func urlSession(_ session: URLSession, webSocketTask: URLSessionWebSocketTask, didOpenWithProtocol protocol: String?) {
        emit(.connected)
    }

    func urlSession(_ session: URLSession, task: URLSessionTask, didCompleteWithError error: Error?) {
        if let http = task.response as? HTTPURLResponse {
            if http.statusCode == 410 || http.statusCode == 404 {
                isClosed = true
                emit(.closed(reason: "expired"))
                return
            }
            if http.statusCode == 401 {
                isClosed = true
                emit(.error("Unauthorized — pair this iPhone again"))
                return
            }
            if http.statusCode == 403 {
                isClosed = true
                emit(.error("Browser Gate is disabled in Landline Settings"))
                return
            }
        }
        if !isClosed, let error {
            isClosed = true
            emit(.error(error.localizedDescription))
        }
    }

    private func emit(_ event: Event) {
        let handler = onEvent
        Task { @MainActor in
            handler?(event)
        }
    }
}
