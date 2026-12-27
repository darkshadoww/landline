import AVFoundation
import Foundation
import os

private let shareAudioLog = Logger(subsystem: "app.landline.voice.share", category: "audio")

/// Live voice dictation for the iOS Share Extension.
/// Streams 16 kHz mono PCM16 over Landline's `/v1/voice/stream` WebSocket to populate the
/// instructions text box in real time, and records a lightweight temp `.m4a` fallback when
/// live streaming is unavailable (for example, when the Mac uses Whisper instead of Deepgram).
final class ShareVoiceDictation: NSObject, URLSessionWebSocketDelegate, @unchecked Sendable {
    enum State: Equatable {
        case idle
        case connecting
        case listening
        case recordingFallback
        case permissionDenied
        case failed(String)
    }

    var onStateChange: (@MainActor (State) -> Void)?
    var onTranscript: (@MainActor (String) -> Void)?
    var onLevel: (@MainActor (Float) -> Void)?

    private let audioQueue = DispatchQueue(label: "app.landline.share.audio", qos: .userInteractive)
    private let wsQueue = DispatchQueue(label: "app.landline.share.ws")
    private let stateLock = NSLock()

    private var engine: AVAudioEngine?
    private var converter: AVAudioConverter?
    private var audioFile: AVAudioFile?
    private var audioFileURL: URL?
    private var pcmChunk = Data()
    private var capturing = false
    private var running = false
    private var peak: Float = 0
    private var startedAt: Date?
    private var levelTimer: DispatchSourceTimer?

    private var session: URLSession?
    private var wsTask: URLSessionWebSocketTask?
    private var wsOpen = false
    private var wsFinished = false
    private var wsFailed = false
    private var backlog: [Data] = []
    private var backlogBytes = 0

    private var latestTranscript = ""
    private var finalizeContinuation: CheckedContinuation<String?, Never>?
    private var observers: [NSObjectProtocol] = []

    private static let chunkBytes = 1600 // ~50 ms at 16 kHz PCM16
    private static let backlogLimit = 16_000 * 2 * 30
    private let targetFormat = AVAudioFormat(commonFormat: .pcmFormatFloat32, sampleRate: 16_000, channels: 1, interleaved: false)!

    override init() {
        super.init()
        let center = NotificationCenter.default
        observers.append(center.addObserver(forName: AVAudioSession.interruptionNotification, object: nil, queue: nil) { [weak self] note in
            let raw = note.userInfo?[AVAudioSessionInterruptionTypeKey] as? UInt
            if raw == AVAudioSession.InterruptionType.began.rawValue {
                self?.handleAudioInterruption()
            }
        })
        observers.append(center.addObserver(forName: .AVAudioEngineConfigurationChange, object: nil, queue: nil) { [weak self] _ in
            self?.handleAudioInterruption()
        })
    }

    deinit {
        observers.forEach(NotificationCenter.default.removeObserver)
    }

    func start(pairing: Pairing) async {
        let perm = AVAudioApplication.shared.recordPermission
        if perm == .denied {
            emitState(.permissionDenied)
            return
        }
        if perm == .undetermined {
            let granted = await AVAudioApplication.requestRecordPermission()
            if !granted {
                emitState(.permissionDenied)
                return
            }
        }

        emitState(.connecting)
        resetWebSocketState()
        openWebSocket(pairing: pairing)

        let started: Error? = await withCheckedContinuation { cont in
            audioQueue.async {
                do {
                    try self.startAudioLocked()
                    shareAudioLog.info("startAudioLocked succeeded")
                    cont.resume(returning: nil)
                } catch {
                    let ns = error as NSError
                    shareAudioLog.error("startAudioLocked failed: domain=\(ns.domain, privacy: .public) code=\(ns.code) desc=\(ns.localizedDescription, privacy: .public)")
                    self.teardownAudioLocked(deactivate: true)
                    cont.resume(returning: error)
                }
            }
        }
        if let started {
            cancelWebSocket()
            emitState(.failed(started.localizedDescription))
            return
        }

        startLevelTimer()
        wsQueue.async {
            if self.wsFailed {
                self.emitState(.recordingFallback)
            } else {
                self.emitState(.listening)
            }
        }
    }

    /// Stops microphone capture. When `finalize` is true and the stream is open, flushes the
    /// last segment from Deepgram (applying learned corrections) before closing without routing.
    /// Returns `(finalTranscript, fallbackAudioURL)`.
    func stop(finalize: Bool) async -> (String?, URL?) {
        stopLevelTimer()
        let (recordedURL, elapsedMs): (URL?, Int) = await withCheckedContinuation { cont in
            audioQueue.async {
                let url = self.audioFileURL
                let ms = self.startedAt.map { Int(Date().timeIntervalSince($0) * 1000) } ?? 0
                self.teardownAudioLocked(deactivate: true)
                cont.resume(returning: (url, ms))
            }
        }

        let finalText: String?
        if finalize {
            finalText = await finalizeWebSocket()
        } else {
            cancelWebSocket()
            finalText = wsQueue.sync { self.latestTranscript.isEmpty ? nil : self.latestTranscript }
        }

        emitState(.idle)
        emitLevel(0)

        let shouldUseFallback = wsQueue.sync { self.wsFailed }
            && (finalText ?? "").trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
            && elapsedMs >= 450

        if shouldUseFallback, let recordedURL, FileManager.default.fileExists(atPath: recordedURL.path) {
            return (nil, recordedURL)
        }
        if let recordedURL {
            try? FileManager.default.removeItem(at: recordedURL)
        }
        return (finalText, nil)
    }

    func cancel() {
        stopLevelTimer()
        cancelWebSocket()
        audioQueue.async {
            let url = self.audioFileURL
            self.teardownAudioLocked(deactivate: true)
            if let url { try? FileManager.default.removeItem(at: url) }
            self.audioFileURL = nil
        }
        emitState(.idle)
        emitLevel(0)
    }

    // MARK: - Audio capture

    private func startAudioLocked() throws {
        guard !running else { return }

        let avSession = AVAudioSession.sharedInstance()
        #if compiler(>=6.2)
        let btOption: AVAudioSession.CategoryOptions = .allowBluetoothHFP
        #else
        let btOption: AVAudioSession.CategoryOptions = .allowBluetooth
        #endif
        do {
            try avSession.setCategory(.record, mode: .default, options: [btOption])
            try? avSession.setAllowHapticsAndSystemSoundsDuringRecording(true)
            try avSession.setActive(true, options: [])
        } catch {
            try avSession.setCategory(.playAndRecord, mode: .default, options: [.defaultToSpeaker, btOption, .mixWithOthers])
            try? avSession.setAllowHapticsAndSystemSoundsDuringRecording(true)
            try avSession.setActive(true, options: [])
        }

        let fresh = AVAudioEngine()
        let input = fresh.inputNode
        let format = input.outputFormat(forBus: 0)
        guard format.sampleRate > 0, format.channelCount > 0 else {
            throw NSError(domain: "app.landline.share", code: 1, userInfo: [NSLocalizedDescriptionKey: "Microphone input unavailable."])
        }

        let tempURL = FileManager.default.temporaryDirectory
            .appendingPathComponent("landline-share-voice-\(UUID().uuidString).m4a")
        let settings: [String: Any] = [
            AVFormatIDKey: kAudioFormatMPEG4AAC,
            AVSampleRateKey: 16_000,
            AVNumberOfChannelsKey: 1,
            AVEncoderAudioQualityKey: AVAudioQuality.medium.rawValue,
        ]
        let newFile = try? AVAudioFile(forWriting: tempURL, settings: settings, commonFormat: .pcmFormatFloat32, interleaved: false)

        stateLock.lock()
        audioFile = newFile
        audioFileURL = newFile != nil ? tempURL : nil
        converter = nil
        pcmChunk.removeAll(keepingCapacity: true)
        peak = 0
        capturing = true
        stateLock.unlock()

        input.removeTap(onBus: 0)
        input.installTap(onBus: 0, bufferSize: 1024, format: format) { [weak self] buffer, _ in
            self?.processAudio(buffer)
        }
        fresh.prepare()
        try fresh.start()
        engine = fresh
        startedAt = Date()
        running = true
    }

    private func teardownAudioLocked(deactivate: Bool) {
        var tail = Data()
        stateLock.lock()
        capturing = false
        if !pcmChunk.isEmpty {
            tail = pcmChunk
            pcmChunk.removeAll(keepingCapacity: false)
        }
        audioFile = nil
        converter = nil
        stateLock.unlock()

        if !tail.isEmpty {
            sendPCM(tail)
        }
        if let eng = engine {
            eng.inputNode.removeTap(onBus: 0)
            eng.stop()
            engine = nil
        }
        running = false
        startedAt = nil
        if deactivate {
            try? AVAudioSession.sharedInstance().setActive(false, options: .notifyOthersOnDeactivation)
        }
    }

    private func processAudio(_ buffer: AVAudioPCMBuffer) {
        stateLock.lock()
        defer { stateLock.unlock() }
        guard capturing, buffer.frameLength > 0 else { return }
        if converter == nil || converter?.inputFormat != buffer.format {
            converter = AVAudioConverter(from: buffer.format, to: targetFormat)
        }
        guard let converter else { return }
        let ratio = targetFormat.sampleRate / buffer.format.sampleRate
        let capacity = AVAudioFrameCount(Double(buffer.frameLength) * ratio) + 64
        guard let out = AVAudioPCMBuffer(pcmFormat: targetFormat, frameCapacity: capacity) else { return }

        var consumed = false
        var convError: NSError?
        converter.convert(to: out, error: &convError) { _, status in
            if consumed {
                status.pointee = .noDataNow
                return nil
            }
            consumed = true
            status.pointee = .haveData
            return buffer
        }
        guard convError == nil, out.frameLength > 0, let samples = out.floatChannelData?[0] else { return }
        let count = Int(out.frameLength)
        try? audioFile?.write(from: out)

        var sum: Float = 0
        var pcm = [Int16](repeating: 0, count: count)
        for i in 0..<count {
            let s = max(-1, min(1, samples[i]))
            sum += s * s
            pcm[i] = Int16(s * Float(Int16.max))
        }
        let rms = sqrt(sum / Float(count))
        let level = min(1, max(0, (rms - 0.008) * 6.5))
        if level > peak { peak = level }

        pcm.withUnsafeBytes { bytes in
            pcmChunk.append(contentsOf: bytes)
        }
        while pcmChunk.count >= Self.chunkBytes {
            let slice = Data(pcmChunk.prefix(Self.chunkBytes))
            pcmChunk.removeFirst(Self.chunkBytes)
            sendPCM(slice)
        }
    }

    private func handleAudioInterruption() {
        stopLevelTimer()
        audioQueue.async {
            guard self.running else { return }
            self.teardownAudioLocked(deactivate: false)
            self.cancelWebSocket()
            self.emitState(.idle)
            self.emitLevel(0)
        }
    }

    private func startLevelTimer() {
        stopLevelTimer()
        let timer = DispatchSource.makeTimerSource(queue: audioQueue)
        timer.schedule(deadline: .now() + .milliseconds(80), repeating: .milliseconds(80))
        timer.setEventHandler { [weak self] in
            guard let self else { return }
            self.stateLock.lock()
            let level = self.peak
            self.peak = 0
            self.stateLock.unlock()
            self.emitLevel(level)
        }
        levelTimer = timer
        timer.resume()
    }

    private func stopLevelTimer() {
        levelTimer?.cancel()
        levelTimer = nil
    }

    // MARK: - WebSocket live transcription

    private func resetWebSocketState() {
        wsQueue.sync {
            self.wsOpen = false
            self.wsFinished = false
            self.wsFailed = false
            self.backlog = []
            self.backlogBytes = 0
            self.latestTranscript = ""
            if let cont = self.finalizeContinuation {
                self.finalizeContinuation = nil
                cont.resume(returning: nil)
            }
        }
    }

    private func openWebSocket(pairing: Pairing) {
        var parts = URLComponents(url: pairing.serverURL.appending(path: "v1/voice/stream"), resolvingAgainstBaseURL: false)
        parts?.scheme = pairing.serverURL.scheme?.lowercased() == "http" ? "ws" : "wss"
        guard let url = parts?.url else {
            wsQueue.async { self.markWebSocketFailedLocked() }
            return
        }
        var request = URLRequest(url: url, timeoutInterval: 5)
        request.setValue("Bearer " + pairing.token, forHTTPHeaderField: "Authorization")

        let delegateQueue = OperationQueue()
        delegateQueue.underlyingQueue = wsQueue
        delegateQueue.maxConcurrentOperationCount = 1

        let cfg = URLSessionConfiguration.ephemeral
        cfg.waitsForConnectivity = false
        let sess = URLSession(configuration: cfg, delegate: self, delegateQueue: delegateQueue)
        let task = sess.webSocketTask(with: request)
        task.maximumMessageSize = 2 << 20

        wsQueue.async {
            self.session = sess
            self.wsTask = task
            task.resume()
            self.receiveNextLocked()
        }
        wsQueue.asyncAfter(deadline: .now() + 4) { [weak self] in
            guard let self else { return }
            if !self.wsOpen && !self.wsFinished {
                self.markWebSocketFailedLocked()
            }
        }
    }

    private func sendPCM(_ data: Data) {
        wsQueue.async {
            guard !self.wsFinished else { return }
            guard self.wsOpen else {
                if self.backlogBytes < Self.backlogLimit {
                    self.backlog.append(data)
                    self.backlogBytes += data.count
                }
                return
            }
            self.writeMessageLocked(.data(data))
        }
    }

    private func finalizeWebSocket() async -> String? {
        await withCheckedContinuation { (cont: CheckedContinuation<String?, Never>) in
            wsQueue.async {
                guard !self.wsFinished, self.wsOpen, let task = self.wsTask else {
                    let fallback = self.latestTranscript.isEmpty ? nil : self.latestTranscript
                    self.cancelWebSocketLocked()
                    cont.resume(returning: fallback)
                    return
                }
                self.finalizeContinuation = cont
                task.send(.string("{\"type\":\"transcribe\"}")) { [weak self] err in
                    guard let self, err != nil else { return }
                    self.wsQueue.async {
                        self.resolveFinalizeLocked(with: self.latestTranscript.isEmpty ? nil : self.latestTranscript)
                        self.cancelWebSocketLocked()
                    }
                }
                // Compatibility timeout: if an older daemon does not recognize "transcribe", return
                // the live transcript we already have and cancel cleanly.
                self.wsQueue.asyncAfter(deadline: .now() + .milliseconds(900)) { [weak self] in
                    guard let self, self.finalizeContinuation != nil else { return }
                    let fallback = self.latestTranscript.isEmpty ? nil : self.latestTranscript
                    self.resolveFinalizeLocked(with: fallback)
                    self.cancelWebSocketLocked()
                }
            }
        }
    }

    private func cancelWebSocket() {
        wsQueue.async { self.cancelWebSocketLocked() }
    }

    private func cancelWebSocketLocked() {
        guard !wsFinished else { return }
        wsFinished = true
        if wsOpen {
            wsTask?.send(.string("{\"type\":\"cancel\"}")) { _ in }
        }
        wsTask?.cancel(with: .normalClosure, reason: nil)
        session?.invalidateAndCancel()
        wsTask = nil
        session = nil
        backlog = []
        backlogBytes = 0
        resolveFinalizeLocked(with: latestTranscript.isEmpty ? nil : latestTranscript)
    }

    private func markWebSocketFailedLocked() {
        guard !wsFinished else { return }
        wsFailed = true
        wsFinished = true
        wsTask?.cancel(with: .normalClosure, reason: nil)
        session?.invalidateAndCancel()
        wsTask = nil
        session = nil
        backlog = []
        backlogBytes = 0
        resolveFinalizeLocked(with: latestTranscript.isEmpty ? nil : latestTranscript)
        audioQueue.async {
            if self.running {
                self.emitState(.recordingFallback)
            }
        }
    }

    private func resolveFinalizeLocked(with text: String?) {
        guard let cont = finalizeContinuation else { return }
        finalizeContinuation = nil
        cont.resume(returning: text)
    }

    private func writeMessageLocked(_ message: URLSessionWebSocketTask.Message) {
        wsTask?.send(message) { [weak self] error in
            guard let self, error != nil else { return }
            self.wsQueue.async { self.markWebSocketFailedLocked() }
        }
    }

    private func receiveNextLocked() {
        wsTask?.receive { [weak self] result in
            guard let self else { return }
            self.wsQueue.async {
                guard !self.wsFinished else { return }
                switch result {
                case .failure:
                    self.markWebSocketFailedLocked()
                case .success(let message):
                    switch message {
                    case .string(let s): self.handleServerJSONLocked(Data(s.utf8))
                    case .data(let d): self.handleServerJSONLocked(d)
                    @unknown default: break
                    }
                    if !self.wsFinished {
                        self.receiveNextLocked()
                    }
                }
            }
        }
    }

    private func handleServerJSONLocked(_ data: Data) {
        guard let ev = try? JSONDecoder().decode(ShareStreamEvent.self, from: data) else { return }
        switch ev.type {
        case "partial", "final":
            let parts = [ev.fullFinal ?? "", ev.partial ?? ""]
                .map { $0.trimmingCharacters(in: .whitespacesAndNewlines) }
                .filter { !$0.isEmpty }
            let joined = parts.joined(separator: " ")
            if !joined.isEmpty {
                latestTranscript = joined
                emitTranscript(joined)
            }
        case "transcribed":
            let txt = (ev.text ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
            if !txt.isEmpty {
                latestTranscript = txt
                emitTranscript(txt)
            }
            wsFinished = true
            wsTask?.cancel(with: .normalClosure, reason: nil)
            session?.finishTasksAndInvalidate()
            wsTask = nil
            session = nil
            resolveFinalizeLocked(with: latestTranscript.isEmpty ? nil : latestTranscript)
        case "error":
            markWebSocketFailedLocked()
        default:
            break
        }
    }

    // MARK: - URLSessionWebSocketDelegate

    func urlSession(_ session: URLSession, webSocketTask: URLSessionWebSocketTask, didOpenWithProtocol protocol: String?) {
        guard !wsFinished else { return }
        wsOpen = true
        for chunk in backlog {
            writeMessageLocked(.data(chunk))
        }
        backlog = []
        backlogBytes = 0
        audioQueue.async {
            if self.running {
                self.emitState(.listening)
            }
        }
    }

    func urlSession(_ session: URLSession, webSocketTask: URLSessionWebSocketTask, didCloseWith closeCode: URLSessionWebSocketTask.CloseCode, reason: Data?) {
        if !wsFinished { markWebSocketFailedLocked() }
    }

    func urlSession(_ session: URLSession, task: URLSessionTask, didCompleteWithError error: Error?) {
        if !wsFinished { markWebSocketFailedLocked() }
    }

    // MARK: - Main actor callbacks

    private func emitState(_ state: State) {
        let cb = onStateChange
        Task { @MainActor in cb?(state) }
    }

    private func emitTranscript(_ text: String) {
        let cb = onTranscript
        Task { @MainActor in cb?(text) }
    }

    private func emitLevel(_ level: Float) {
        let cb = onLevel
        Task { @MainActor in cb?(level) }
    }
}

private struct ShareStreamEvent: Decodable {
    var type: String
    var text: String?
    var fullFinal: String?
    var partial: String?

    enum CodingKeys: String, CodingKey {
        case type
        case text
        case fullFinal = "full_final"
        case partial
    }
}
