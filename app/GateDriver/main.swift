import Foundation
import AppKit
import CoreGraphics
import CoreMedia
import CoreVideo
import CoreImage
import ImageIO
import UniformTypeIdentifiers
import ScreenCaptureKit
import ApplicationServices

// CLI permission probe mode: `landline-gate-driver --check-permissions`
if CommandLine.arguments.contains("--check-permissions") {
    let sc = CGPreflightScreenCaptureAccess()
    let ax = AXIsProcessTrusted()
    let payload: [String: Any] = ["screen_recording": sc, "accessibility": ax]
    if let data = try? JSONSerialization.data(withJSONObject: payload, options: []),
       let str = String(data: data, encoding: .utf8) {
        print(str)
    }
    exit(0)
}

// CLI native macOS prompt modes: registers Landline in System Settings and pops macOS's prompt.
if CommandLine.arguments.contains("--request-accessibility") {
    let opts = [kAXTrustedCheckOptionPrompt.takeUnretainedValue() as String: true] as CFDictionary
    let ax = AXIsProcessTrustedWithOptions(opts)
    let payload: [String: Any] = ["accessibility": ax, "requested": true]
    if let data = try? JSONSerialization.data(withJSONObject: payload, options: []),
       let str = String(data: data, encoding: .utf8) {
        print(str)
    }
    exit(0)
}

if CommandLine.arguments.contains("--request-screen-recording") {
    let granted = CGRequestScreenCaptureAccess()
    let payload: [String: Any] = ["screen_recording": granted, "requested": true]
    if let data = try? JSONSerialization.data(withJSONObject: payload, options: []),
       let str = String(data: data, encoding: .utf8) {
        print(str)
    }
    exit(0)
}

// Binary stdout writer: [4-byte tag "FRAM"|"JSON"][4-byte big-endian uint32 len][payload]
final class WireWriter {
    private let lock = NSLock()
    private let handle = FileHandle.standardOutput

    func send(tag: String, payload: Data) {
        guard tag.utf8.count == 4 else { return }
        var lenBE = UInt32(payload.count).bigEndian
        var header = Data(tag.utf8)
        withUnsafeBytes(of: &lenBE) { header.append(contentsOf: $0) }
        lock.lock()
        defer { lock.unlock() }
        do {
            try handle.write(contentsOf: header)
            if !payload.isEmpty {
                try handle.write(contentsOf: payload)
            }
        } catch {
            exit(0)
        }
    }

    func sendJSON(_ obj: [String: Any]) {
        if let data = try? JSONSerialization.data(withJSONObject: obj, options: []) {
            send(tag: "JSON", payload: data)
        }
    }

    func sendFrame(_ jpeg: Data) {
        send(tag: "FRAM", payload: jpeg)
    }
}

let wire = WireWriter()
let ciContext = CIContext(options: [.useSoftwareRenderer: false])

// MARK: - Window raising & focus
func titleMatches(_ windowTitle: String?, hint: String?) -> Bool {
    guard let wt = windowTitle, !wt.isEmpty, let h = hint, !h.isEmpty else { return false }
    if wt.localizedCaseInsensitiveContains(h) { return true }
    if h.count > 20 {
        let prefix = String(h.prefix(20))
        if wt.localizedCaseInsensitiveContains(prefix) { return true }
    }
    return false
}

func raiseChromeWindow(pid: pid_t, frame: CGRect, titleHint: String?) {
    if let app = NSRunningApplication(processIdentifier: pid) {
        app.activate()
    }
    let axApp = AXUIElementCreateApplication(pid)
    AXUIElementSetAttributeValue(axApp, kAXFrontmostAttribute as CFString, kCFBooleanTrue)
    var ref: CFTypeRef?
    let err = AXUIElementCopyAttributeValue(axApp, kAXWindowsAttribute as CFString, &ref)
    guard err == .success, let axWindows = ref as? [AXUIElement] else { return }

    var best: AXUIElement?
    var bestScore = Double.greatestFiniteMagnitude

    for win in axWindows {
        var posRef: CFTypeRef?
        var sizeRef: CFTypeRef?
        var pos = CGPoint.zero
        var size = CGSize.zero
        if AXUIElementCopyAttributeValue(win, kAXPositionAttribute as CFString, &posRef) == .success,
           let pv = posRef, CFGetTypeID(pv) == AXValueGetTypeID() {
            AXValueGetValue(pv as! AXValue, .cgPoint, &pos)
        }
        if AXUIElementCopyAttributeValue(win, kAXSizeAttribute as CFString, &sizeRef) == .success,
           let sv = sizeRef, CFGetTypeID(sv) == AXValueGetTypeID() {
            AXValueGetValue(sv as! AXValue, .cgSize, &size)
        }
        let dist = abs(pos.x - frame.origin.x) + abs(pos.y - frame.origin.y)
            + abs(size.width - frame.width) + abs(size.height - frame.height)
        var score = Double(dist)
        var titleRef: CFTypeRef?
        if AXUIElementCopyAttributeValue(win, kAXTitleAttribute as CFString, &titleRef) == .success,
           let t = titleRef as? String, titleMatches(t, hint: titleHint) {
            score -= 100_000.0
        }
        if score < bestScore {
            bestScore = score
            best = win
        }
    }

    if let target = best {
        AXUIElementSetAttributeValue(target, kAXMinimizedAttribute as CFString, kCFBooleanFalse)
        AXUIElementSetAttributeValue(target, kAXMainAttribute as CFString, kCFBooleanTrue)
        AXUIElementSetAttributeValue(target, kAXFocusedAttribute as CFString, kCFBooleanTrue)
        AXUIElementPerformAction(target, kAXRaiseAction as CFString)
    }
}

func isTargetChromeWindowFrontmost(pid: pid_t, frame: CGRect, titleHint: String?) -> Bool {
    guard NSWorkspace.shared.frontmostApplication?.processIdentifier == pid else { return false }
    let axApp = AXUIElementCreateApplication(pid)
    var mainRef: CFTypeRef?
    guard AXUIElementCopyAttributeValue(axApp, kAXMainWindowAttribute as CFString, &mainRef) == .success,
          let mainWin = mainRef else { return false }
    let axWin = mainWin as! AXUIElement
    if let th = titleHint, !th.isEmpty {
        var titleRef: CFTypeRef?
        if AXUIElementCopyAttributeValue(axWin, kAXTitleAttribute as CFString, &titleRef) == .success,
           let t = titleRef as? String {
            return titleMatches(t, hint: th)
        }
    }
    var posRef: CFTypeRef?
    var sizeRef: CFTypeRef?
    var pos = CGPoint.zero
    var size = CGSize.zero
    if AXUIElementCopyAttributeValue(axWin, kAXPositionAttribute as CFString, &posRef) == .success,
       let pv = posRef, CFGetTypeID(pv) == AXValueGetTypeID() {
        AXValueGetValue(pv as! AXValue, .cgPoint, &pos)
    }
    if AXUIElementCopyAttributeValue(axWin, kAXSizeAttribute as CFString, &sizeRef) == .success,
       let sv = sizeRef, CFGetTypeID(sv) == AXValueGetTypeID() {
        AXValueGetValue(sv as! AXValue, .cgSize, &size)
    }
    let dist = abs(pos.x - frame.origin.x) + abs(pos.y - frame.origin.y)
        + abs(size.width - frame.width) + abs(size.height - frame.height)
    return dist <= 24
}

// MARK: - Input dispatch (CGEvent)
final class InputDriver {
    private var lastClickPos = CGPoint.zero
    private var lastClickTime: TimeInterval = 0
    private var clickState: Int64 = 1

    private func postMouse(_ type: CGEventType, at pt: CGPoint, button: CGMouseButton = .left, clickCount: Int64 = 1) {
        guard let ev = CGEvent(mouseEventSource: nil, mouseType: type, mouseCursorPosition: pt, mouseButton: button) else { return }
        if type == .leftMouseDown || type == .leftMouseUp || type == .rightMouseDown || type == .rightMouseUp {
            ev.setIntegerValueField(.mouseEventClickState, value: clickCount)
        }
        ev.post(tap: .cgSessionEventTap)
    }

    func move(x: Double, y: Double) {
        let pt = CGPoint(x: x, y: y)
        CGWarpMouseCursorPosition(pt)
        postMouse(.mouseMoved, at: pt)
    }

    func down(x: Double, y: Double, button: String = "left") {
        let pt = CGPoint(x: x, y: y)
        let now = Date().timeIntervalSinceReferenceDate
        let dx = abs(pt.x - lastClickPos.x)
        let dy = abs(pt.y - lastClickPos.y)
        if now - lastClickTime < 0.35 && dx < 8 && dy < 8 {
            clickState = min(clickState + 1, 3)
        } else {
            clickState = 1
        }
        lastClickPos = pt
        lastClickTime = now

        CGWarpMouseCursorPosition(pt)
        postMouse(.mouseMoved, at: pt)
        usleep(8000)
        if button == "right" {
            postMouse(.rightMouseDown, at: pt, button: .right, clickCount: 1)
        } else {
            postMouse(.leftMouseDown, at: pt, button: .left, clickCount: clickState)
        }
    }

    func drag(x: Double, y: Double) {
        let pt = CGPoint(x: x, y: y)
        postMouse(.leftMouseDragged, at: pt, button: .left, clickCount: clickState)
    }

    func up(x: Double, y: Double, button: String = "left") {
        let pt = CGPoint(x: x, y: y)
        if button == "right" {
            postMouse(.rightMouseUp, at: pt, button: .right, clickCount: 1)
        } else {
            postMouse(.leftMouseUp, at: pt, button: .left, clickCount: clickState)
        }
    }

    func wheel(x: Double, y: Double, dx: Int32, dy: Int32) {
        let pt = CGPoint(x: x, y: y)
        postMouse(.mouseMoved, at: pt)
        if let ev = CGEvent(scrollWheelEvent2Source: nil, units: .pixel, wheelCount: 2, wheel1: dy, wheel2: dx, wheel3: 0) {
            ev.post(tap: .cgSessionEventTap)
        }
    }

    func typeText(_ text: String) {
        let utf16 = Array(text.utf16)
        for ch in utf16 {
            var c = ch
            if let down = CGEvent(keyboardEventSource: nil, virtualKey: 0, keyDown: true),
               let up = CGEvent(keyboardEventSource: nil, virtualKey: 0, keyDown: false) {
                down.keyboardSetUnicodeString(stringLength: 1, unicodeString: &c)
                up.keyboardSetUnicodeString(stringLength: 1, unicodeString: &c)
                down.post(tap: .cgSessionEventTap)
                up.post(tap: .cgSessionEventTap)
                usleep(6000)
            }
        }
    }

    func pressKey(name: String, modifiers: [String]) {
        let map: [String: CGKeyCode] = [
            "Enter": 36, "Return": 36,
            "Tab": 48,
            "Space": 49, " ": 49,
            "Backspace": 51,
            "Escape": 53,
            "Delete": 117,
            "ArrowLeft": 123,
            "ArrowRight": 124,
            "ArrowDown": 125,
            "ArrowUp": 126,
            "a": 0, "c": 8, "v": 9, "x": 7, "z": 6
        ]
        guard let keyCode = map[name] else {
            if name.count == 1 {
                typeText(name)
            }
            return
        }
        var flags: CGEventFlags = []
        for m in modifiers {
            switch m.lowercased() {
            case "cmd", "meta", "command": flags.insert(.maskCommand)
            case "shift": flags.insert(.maskShift)
            case "ctrl", "control": flags.insert(.maskControl)
            case "alt", "option": flags.insert(.maskAlternate)
            default: break
            }
        }
        if let down = CGEvent(keyboardEventSource: nil, virtualKey: keyCode, keyDown: true),
           let up = CGEvent(keyboardEventSource: nil, virtualKey: keyCode, keyDown: false) {
            down.flags = flags
            up.flags = flags
            down.post(tap: .cgSessionEventTap)
            usleep(10000)
            up.post(tap: .cgSessionEventTap)
        }
    }
}

// MARK: - Stream Controller (window crop + automatic macOS Passkey / Auth sheet tracking)
final class StreamController: NSObject, SCStreamOutput, SCStreamDelegate {
    private var stream: SCStream?
    private let videoQueue = DispatchQueue(label: "com.landline.gate.video", qos: .userInteractive)
    private var currentWindow: SCWindow?
    private var currentTitleHint: String?
    private var currentDisplay: SCDisplay?
    private var baseWindowCrop: CGRect = .zero
    private var activeSheetId: CGWindowID?
    private var activeSheetRect: CGRect?
    private var activeSheetApp: String?
    private var watchSheets: Bool = true
    private var sheetPollTask: Task<Void, Never>?
    private var currentFps: Int = 20
    private var currentQuality: Double = 0.78
    private var jpegQuality: CGFloat = 0.78
    private var lastFrameSentAt: TimeInterval = 0
    private var minInterval: TimeInterval = 1.0 / 20.0
    private var encoding = false
    private var activeGen: Int = 0
    private let encodeLock = NSLock()

    private func bumpGen(resetFrameTimer: Bool = false) {
        encodeLock.lock()
        activeGen += 1
        if resetFrameTimer { lastFrameSentAt = 0 }
        encodeLock.unlock()
    }

    private func findWindow(in content: SCShareableContent, windowId: Int?, rectHint: CGRect?, titleHint: String?) -> SCWindow? {
        let wins = content.windows.filter {
            $0.owningApplication?.applicationName == "Google Chrome" && $0.frame.width > 200 && $0.frame.height > 200
        }
        if let wid = windowId, let exact = wins.first(where: { Int($0.windowID) == wid }) {
            return exact
        }
        if let hint = rectHint {
            var best: SCWindow?
            var bestScore = Double.greatestFiniteMagnitude
            for w in wins {
                let dx = abs(Double(w.frame.origin.x) - Double(hint.origin.x))
                let dy = abs(Double(w.frame.origin.y) - Double(hint.origin.y))
                let dw = abs(Double(w.frame.width) - Double(hint.width))
                let dh = abs(Double(w.frame.height) - Double(hint.height))
                var score = dx + dy + dw + dh
                if titleMatches(w.title, hint: titleHint) {
                    score -= 100_000.0
                }
                if !w.isOnScreen { score += 500.0 }
                if score < bestScore {
                    bestScore = score
                    best = w
                }
            }
            if let b = best { return b }
        }
        if let th = titleHint, !th.isEmpty,
           let matched = wins.first(where: { titleMatches($0.title, hint: th) }) {
            return matched
        }
        return wins.first(where: { $0.isOnScreen }) ?? wins.first
    }

    private func findAuthSheet(in content: SCShareableContent, mainWin: SCWindow) -> SCWindow? {
        let mainFrame = mainWin.frame
        let authApps: Set<String> = [
            "CoreServicesUIAgent",
            "SecurityAgent",
            "AuthenticationServicesAgent",
            "AutoFill",
            "1Password",
            "Passwords"
        ]
        var candidates: [(SCWindow, Int)] = []
        for w in content.windows {
            guard w.isOnScreen, w.windowID != mainWin.windowID else { continue }
            let f = w.frame
            guard f.width >= 200 && f.width <= 920 && f.height >= 140 && f.height <= 820 else { continue }
            let app = w.owningApplication?.applicationName ?? ""
            let title = w.title ?? ""

            if authApps.contains(app) {
                if app == "1Password" && f.width > 760 { continue }
                candidates.append((w, 1))
                continue
            }

            if app == "Google Chrome" {
                let lowerTitle = title.lowercased()
                let isChromeAuthSheet = title.isEmpty ||
                    lowerTitle.contains("passkey") ||
                    lowerTitle.contains("security key") ||
                    lowerTitle.contains("verify your identity") ||
                    lowerTitle.contains("sign in with")
                if isChromeAuthSheet {
                    let inter = mainFrame.intersection(f)
                    let overlapRatio = inter.isNull ? 0 : (inter.width * inter.height) / (f.width * f.height)
                    if overlapRatio > 0.65 && f.width < mainFrame.width * 0.85 && f.height < mainFrame.height * 0.85 {
                        candidates.append((w, 2))
                    }
                }
            }
        }
        candidates.sort { $0.1 < $1.1 }
        return candidates.first?.0
    }

    private func buildConfig(sourceRect: CGRect, bounds: CGRect, fps: Int, quality: Double) -> SCStreamConfiguration {
        let clampedX = max(bounds.origin.x, min(sourceRect.origin.x, bounds.maxX - 20))
        let clampedY = max(bounds.origin.y, min(sourceRect.origin.y, bounds.maxY - 20))
        let clampedW = max(20, min(sourceRect.width, bounds.maxX - clampedX))
        let clampedH = max(20, min(sourceRect.height, bounds.maxY - clampedY))
        let src = CGRect(x: clampedX, y: clampedY, width: clampedW, height: clampedH)

        let maxDim: CGFloat = 1080
        let scale = min(2.0, maxDim / max(src.width, src.height))
        let outW = max(64, Int((src.width * scale).rounded()) & ~1)
        let outH = max(64, Int((src.height * scale).rounded()) & ~1)

        let cfg = SCStreamConfiguration()
        cfg.sourceRect = src
        cfg.width = outW
        cfg.height = outH
        cfg.scalesToFit = true
        if #available(macOS 14.0, *) {
            cfg.preservesAspectRatio = true
        }
        cfg.pixelFormat = kCVPixelFormatType_32BGRA
        cfg.showsCursor = true
        cfg.capturesAudio = false
        cfg.queueDepth = 2
        cfg.minimumFrameInterval = CMTime(value: 1, timescale: CMTimeScale(max(1, min(fps, 30))))
        self.jpegQuality = CGFloat(max(0.35, min(quality, 0.95)))
        self.minInterval = 1.0 / Double(max(1, min(fps, 30)))
        return cfg
    }

    private func swapStream(_ next: SCStream?, resetFrameTimer: Bool = true) -> SCStream? {
        encodeLock.lock()
        let prev = stream
        stream = next
        activeGen += 1
        if resetFrameTimer { lastFrameSentAt = 0 }
        encodeLock.unlock()
        return prev
    }

    private func clearStreamIfMatches(_ target: SCStream) {
        encodeLock.lock()
        if stream === target {
            stream = nil
            activeGen += 1
        }
        encodeLock.unlock()
    }

    private func startUnderlyingStream(filter: SCContentFilter, cfg: SCStreamConfiguration) async throws {
        if let old = swapStream(nil, resetFrameTimer: true) {
            do { try await old.stopCapture() } catch {}
        }
        let s = SCStream(filter: filter, configuration: cfg, delegate: self)
        try s.addStreamOutput(self, type: .screen, sampleHandlerQueue: videoQueue)
        // Assign self.stream BEFORE startCapture() so the initial .complete frame
        // delivered on videoQueue during startCapture() is never dropped on static pages.
        _ = swapStream(s, resetFrameTimer: true)
        do {
            try await s.startCapture()
        } catch {
            clearStreamIfMatches(s)
            throw error
        }
    }

    private func startSheetWatcher() {
        sheetPollTask?.cancel()
        sheetPollTask = Task { [weak self] in
            while !Task.isCancelled {
                try? await Task.sleep(nanoseconds: 450_000_000)
                guard !Task.isCancelled, let self = self else { break }
                await self.pollSheetsOnce()
            }
        }
    }

    private func pollSheetsOnce() async {
        guard watchSheets, let win = currentWindow, let disp = currentDisplay, stream != nil else { return }
        do {
            let content = try await SCShareableContent.excludingDesktopWindows(false, onScreenWindowsOnly: true)
            let sheet = findAuthSheet(in: content, mainWin: win)

            if let sh = sheet {
                let pad: CGFloat = 20
                let dispBounds = CGRect(x: 0, y: 0, width: CGFloat(disp.width), height: CGFloat(disp.height))
                let padded = CGRect(
                    x: sh.frame.origin.x - pad,
                    y: sh.frame.origin.y - pad,
                    width: sh.frame.width + pad * 2,
                    height: sh.frame.height + pad * 2
                ).intersection(dispBounds)

                let changed: Bool
                if activeSheetId != sh.windowID {
                    changed = true
                } else if let prev = activeSheetRect {
                    changed = abs(prev.origin.x - padded.origin.x) > 8 ||
                              abs(prev.origin.y - padded.origin.y) > 8 ||
                              abs(prev.width - padded.width) > 8 ||
                              abs(prev.height - padded.height) > 8
                } else {
                    changed = true
                }

                if changed {
                    let appName = sh.owningApplication?.applicationName ?? "System"
                    let cfg = buildConfig(sourceRect: padded, bounds: dispBounds, fps: currentFps, quality: currentQuality)
                    if activeSheetId == nil {
                        let excluded = content.windows.filter { ["UserNotificationCenter", "Notification Center"].contains($0.owningApplication?.applicationName ?? "") }
                        let filter = SCContentFilter(display: disp, excludingWindows: excluded)
                        try await startUnderlyingStream(filter: filter, cfg: cfg)
                    } else if let s = stream {
                        try await s.updateConfiguration(cfg)
                    }
                    activeSheetId = sh.windowID
                    activeSheetRect = cfg.sourceRect
                    activeSheetApp = appName
                    wire.sendJSON([
                        "event": "sheet",
                        "active": true,
                        "app": appName,
                        "screenCrop": [
                            "x": Double(cfg.sourceRect.origin.x),
                            "y": Double(cfg.sourceRect.origin.y),
                            "width": Double(cfg.sourceRect.width),
                            "height": Double(cfg.sourceRect.height)
                        ],
                        "outWidth": cfg.width,
                        "outHeight": cfg.height
                    ])
                }
            } else if activeSheetId != nil {
                activeSheetId = nil
                activeSheetRect = nil
                activeSheetApp = nil
                let winBounds = CGRect(x: 0, y: 0, width: win.frame.width, height: win.frame.height)
                let cfg = buildConfig(sourceRect: baseWindowCrop, bounds: winBounds, fps: currentFps, quality: currentQuality)
                let filter = SCContentFilter(desktopIndependentWindow: win)
                try await startUnderlyingStream(filter: filter, cfg: cfg)
                wire.sendJSON([
                    "event": "sheet",
                    "active": false,
                    "crop": [
                        "x": Double(cfg.sourceRect.origin.x),
                        "y": Double(cfg.sourceRect.origin.y),
                        "width": Double(cfg.sourceRect.width),
                        "height": Double(cfg.sourceRect.height)
                    ],
                    "outWidth": cfg.width,
                    "outHeight": cfg.height
                ])
            }
        } catch {}
    }

    func start(windowId: Int?, rectHint: CGRect?, titleHint: String?, crop: CGRect, fps: Int, quality: Double, raise: Bool, watchSheets: Bool) async {
        await stop()
        do {
            let content = try await SCShareableContent.excludingDesktopWindows(false, onScreenWindowsOnly: false)
            guard let win = findWindow(in: content, windowId: windowId, rectHint: rectHint, titleHint: titleHint) else {
                wire.sendJSON(["event": "error", "message": "No Chrome window found"])
                return
            }
            if raise, let pid = win.owningApplication?.processID {
                let effectiveHint = (titleHint?.isEmpty == false) ? titleHint : win.title
                await MainActor.run {
                    raiseChromeWindow(pid: pid, frame: win.frame, titleHint: effectiveHint)
                }
            }
            self.currentWindow = win
            self.currentTitleHint = (titleHint?.isEmpty == false) ? titleHint : win.title
            self.currentDisplay = content.displays.first
            self.currentFps = fps
            self.currentQuality = quality
            self.watchSheets = watchSheets
            self.activeSheetId = nil
            self.activeSheetRect = nil
            self.activeSheetApp = nil

            let winBounds = CGRect(x: 0, y: 0, width: win.frame.width, height: win.frame.height)
            let cfg = buildConfig(sourceRect: crop, bounds: winBounds, fps: fps, quality: quality)
            self.baseWindowCrop = cfg.sourceRect

            if watchSheets, let disp = self.currentDisplay, let sh = findAuthSheet(in: content, mainWin: win) {
                let pad: CGFloat = 20
                let dispBounds = CGRect(x: 0, y: 0, width: CGFloat(disp.width), height: CGFloat(disp.height))
                let padded = CGRect(
                    x: sh.frame.origin.x - pad,
                    y: sh.frame.origin.y - pad,
                    width: sh.frame.width + pad * 2,
                    height: sh.frame.height + pad * 2
                ).intersection(dispBounds)
                let shCfg = buildConfig(sourceRect: padded, bounds: dispBounds, fps: fps, quality: quality)
                let excluded = content.windows.filter { ["UserNotificationCenter", "Notification Center"].contains($0.owningApplication?.applicationName ?? "") }
                let filter = SCContentFilter(display: disp, excludingWindows: excluded)
                try await startUnderlyingStream(filter: filter, cfg: shCfg)
                self.activeSheetId = sh.windowID
                self.activeSheetRect = shCfg.sourceRect
                self.activeSheetApp = sh.owningApplication?.applicationName ?? "System"
                wire.sendJSON([
                    "event": "started",
                    "windowId": Int(win.windowID),
                    "pid": Int(win.owningApplication?.processID ?? 0),
                    "windowFrame": [
                        "x": Double(win.frame.origin.x),
                        "y": Double(win.frame.origin.y),
                        "width": Double(win.frame.width),
                        "height": Double(win.frame.height)
                    ],
                    "crop": [
                        "x": Double(cfg.sourceRect.origin.x),
                        "y": Double(cfg.sourceRect.origin.y),
                        "width": Double(cfg.sourceRect.width),
                        "height": Double(cfg.sourceRect.height)
                    ],
                    "outWidth": shCfg.width,
                    "outHeight": shCfg.height
                ])
                wire.sendJSON([
                    "event": "sheet",
                    "active": true,
                    "app": self.activeSheetApp ?? "System",
                    "screenCrop": [
                        "x": Double(shCfg.sourceRect.origin.x),
                        "y": Double(shCfg.sourceRect.origin.y),
                        "width": Double(shCfg.sourceRect.width),
                        "height": Double(shCfg.sourceRect.height)
                    ],
                    "outWidth": shCfg.width,
                    "outHeight": shCfg.height
                ])
            } else {
                let filter = SCContentFilter(desktopIndependentWindow: win)
                try await startUnderlyingStream(filter: filter, cfg: cfg)
                wire.sendJSON([
                    "event": "started",
                    "windowId": Int(win.windowID),
                    "pid": Int(win.owningApplication?.processID ?? 0),
                    "windowFrame": [
                        "x": Double(win.frame.origin.x),
                        "y": Double(win.frame.origin.y),
                        "width": Double(win.frame.width),
                        "height": Double(win.frame.height)
                    ],
                    "crop": [
                        "x": Double(cfg.sourceRect.origin.x),
                        "y": Double(cfg.sourceRect.origin.y),
                        "width": Double(cfg.sourceRect.width),
                        "height": Double(cfg.sourceRect.height)
                    ],
                    "outWidth": cfg.width,
                    "outHeight": cfg.height
                ])
            }

            if watchSheets {
                startSheetWatcher()
            }
        } catch {
            wire.sendJSON(["event": "error", "message": "startCapture failed: \(error.localizedDescription)"])
        }
    }

    func updateCrop(crop: CGRect, fps: Int, quality: Double) async {
        guard let win = currentWindow else { return }
        self.currentFps = fps
        self.currentQuality = quality
        let winBounds = CGRect(x: 0, y: 0, width: win.frame.width, height: win.frame.height)
        let cfg = buildConfig(sourceRect: crop, bounds: winBounds, fps: fps, quality: quality)
        self.baseWindowCrop = cfg.sourceRect
        do {
            if activeSheetId == nil, let s = stream {
                bumpGen(resetFrameTimer: true)
                try await s.updateConfiguration(cfg)
                wire.sendJSON([
                    "event": "cropped",
                    "crop": [
                        "x": Double(cfg.sourceRect.origin.x),
                        "y": Double(cfg.sourceRect.origin.y),
                        "width": Double(cfg.sourceRect.width),
                        "height": Double(cfg.sourceRect.height)
                    ],
                    "outWidth": cfg.width,
                    "outHeight": cfg.height
                ])
            }
        } catch {
            wire.sendJSON(["event": "error", "message": "updateCrop failed: \(error.localizedDescription)"])
        }
    }

    func focusCurrent(titleHint: String? = nil) async {
        guard activeSheetId == nil, let win = currentWindow, let pid = win.owningApplication?.processID else { return }
        if let th = titleHint, !th.isEmpty {
            self.currentTitleHint = th
        }
        let effectiveHint = self.currentTitleHint ?? win.title
        await MainActor.run {
            raiseChromeWindow(pid: pid, frame: win.frame, titleHint: effectiveHint)
        }
    }

    func ensureFrontmostIfNeeded() async {
        guard let win = currentWindow, let pid = win.owningApplication?.processID else { return }
        if activeSheetId != nil {
            let needsActivate = await MainActor.run { () -> Bool in
                NSWorkspace.shared.frontmostApplication?.processIdentifier != pid
            }
            if needsActivate {
                await MainActor.run {
                    if let app = NSRunningApplication(processIdentifier: pid) {
                        app.activate()
                    }
                }
                try? await Task.sleep(nanoseconds: 50_000_000)
            }
            return
        }
        let effectiveHint = self.currentTitleHint ?? win.title
        let needsRaise = await MainActor.run { () -> Bool in
            !isTargetChromeWindowFrontmost(pid: pid, frame: win.frame, titleHint: effectiveHint)
        }
        if needsRaise {
            await MainActor.run {
                raiseChromeWindow(pid: pid, frame: win.frame, titleHint: effectiveHint)
            }
            try? await Task.sleep(nanoseconds: 50_000_000)
        }
    }

    func stop() async {
        sheetPollTask?.cancel()
        sheetPollTask = nil
        if let s = swapStream(nil, resetFrameTimer: false) {
            do { try await s.stopCapture() } catch {}
        }
        currentWindow = nil
        currentDisplay = nil
        activeSheetId = nil
        activeSheetRect = nil
        activeSheetApp = nil
    }

    func stream(_ stream: SCStream, didStopWithError error: Error) {
        wire.sendJSON(["event": "stopped", "error": error.localizedDescription])
    }

    func stream(_ stream: SCStream, didOutputSampleBuffer sampleBuffer: CMSampleBuffer, of type: SCStreamOutputType) {
        guard type == .screen, sampleBuffer.isValid else { return }
        guard let attachments = CMSampleBufferGetSampleAttachmentsArray(sampleBuffer, createIfNecessary: false) as? [[SCStreamFrameInfo: Any]],
              let firstAtt = attachments.first,
              let statusRaw = firstAtt[.status] as? Int,
              let status = SCFrameStatus(rawValue: statusRaw),
              status == .complete else { return }

        let now = Date().timeIntervalSinceReferenceDate
        encodeLock.lock()
        guard stream === self.stream else {
            encodeLock.unlock()
            return
        }
        let gen = activeGen
        if encoding || (now - lastFrameSentAt) < (minInterval * 0.85) {
            encodeLock.unlock()
            return
        }
        encoding = true
        lastFrameSentAt = now
        encodeLock.unlock()

        defer {
            encodeLock.lock()
            encoding = false
            encodeLock.unlock()
        }

        guard let pixelBuffer = CMSampleBufferGetImageBuffer(sampleBuffer) else { return }
        let ciImage = CIImage(cvPixelBuffer: pixelBuffer)
        var cropRect = ciImage.extent

        if let rectDict = firstAtt[.contentRect] as? NSDictionary,
           let contentRect = CGRect(dictionaryRepresentation: rectDict),
           contentRect.width > 10 && contentRect.height > 10 {
            let scaleFactor = (firstAtt[.scaleFactor] as? CGFloat) ?? 1.0
            let pw = contentRect.width * scaleFactor
            let ph = contentRect.height * scaleFactor
            let px = contentRect.origin.x * scaleFactor
            let py = ciImage.extent.height - (contentRect.origin.y * scaleFactor) - ph
            let candidate = CGRect(x: px, y: py, width: pw, height: ph).intersection(ciImage.extent)
            if candidate.width > 10 && candidate.height > 10 {
                cropRect = candidate
            }
        }

        guard let cgImage = ciContext.createCGImage(ciImage, from: cropRect) else { return }

        let mutableData = NSMutableData()
        guard let dest = CGImageDestinationCreateWithData(mutableData, UTType.jpeg.identifier as CFString, 1, nil) else { return }
        let opts: [CFString: Any] = [kCGImageDestinationLossyCompressionQuality: jpegQuality]
        CGImageDestinationAddImage(dest, cgImage, opts as CFDictionary)
        guard CGImageDestinationFinalize(dest) else { return }

        encodeLock.lock()
        let stillValid = (gen == activeGen && stream === self.stream)
        encodeLock.unlock()
        if stillValid {
            wire.sendFrame(mutableData as Data)
        }
    }
}

// MARK: - Main loop
let _ = NSApplication.shared
let _ = CGMainDisplayID()

let controller = StreamController()
let input = InputDriver()

wire.sendJSON(["event": "ready", "screenCapture": CGPreflightScreenCaptureAccess(), "accessibility": AXIsProcessTrusted()])

var streamQueue = Task<Void, Never> {}
func enqueueStream(_ work: @escaping @Sendable () async -> Void) {
    let prev = streamQueue
    streamQueue = Task {
        _ = await prev.value
        await work()
    }
}

// Strict FIFO input queue so fast phone taps (down followed milliseconds later by up)
// never race ensureFrontmostIfNeeded() and post mouseUp before mouseDown.
var inputQueue = Task<Void, Never> {}
func enqueueInput(_ work: @escaping @Sendable () async -> Void) {
    let prev = inputQueue
    inputQueue = Task {
        _ = await prev.value
        await work()
    }
}

DispatchQueue.global(qos: .userInteractive).async {
    while let line = readLine(strippingNewline: true) {
        guard !line.isEmpty,
              let data = line.data(using: .utf8),
              let cmd = try? JSONSerialization.jsonObject(with: data) as? [String: Any],
              let op = cmd["op"] as? String else { continue }

        switch op {
        case "ping":
            wire.sendJSON(["event": "pong"])

        case "start":
            let wid = cmd["windowId"] as? Int
            let titleHint = cmd["titleHint"] as? String
            let rectHint: CGRect? = {
                if let r = cmd["rectHint"] as? [String: Any],
                   let rx = r["x"] as? Double, let ry = r["y"] as? Double,
                   let rw = r["width"] as? Double, let rh = r["height"] as? Double {
                    return CGRect(x: rx, y: ry, width: rw, height: rh)
                }
                return nil
            }()
            let cropDict = cmd["crop"] as? [String: Any] ?? [:]
            let crop = CGRect(
                x: cropDict["x"] as? Double ?? 0,
                y: cropDict["y"] as? Double ?? 140,
                width: cropDict["width"] as? Double ?? 600,
                height: cropDict["height"] as? Double ?? 500
            )
            let fps = cmd["fps"] as? Int ?? 20
            let quality = cmd["quality"] as? Double ?? 0.78
            let raise = cmd["raise"] as? Bool ?? true
            let watchSheets = cmd["watchSheets"] as? Bool ?? true
            enqueueStream {
                await controller.start(windowId: wid, rectHint: rectHint, titleHint: titleHint, crop: crop, fps: fps, quality: quality, raise: raise, watchSheets: watchSheets)
            }

        case "crop":
            let cropDict = cmd["crop"] as? [String: Any] ?? [:]
            let crop = CGRect(
                x: cropDict["x"] as? Double ?? 0,
                y: cropDict["y"] as? Double ?? 140,
                width: cropDict["width"] as? Double ?? 600,
                height: cropDict["height"] as? Double ?? 500
            )
            let fps = cmd["fps"] as? Int ?? 20
            let quality = cmd["quality"] as? Double ?? 0.78
            enqueueStream {
                await controller.updateCrop(crop: crop, fps: fps, quality: quality)
            }

        case "focus":
            let titleHint = cmd["titleHint"] as? String
            enqueueStream { await controller.focusCurrent(titleHint: titleHint) }

        case "stop":
            enqueueStream {
                await controller.stop()
                wire.sendJSON(["event": "stopped"])
            }

        case "move":
            if let x = cmd["x"] as? Double, let y = cmd["y"] as? Double {
                enqueueInput { input.move(x: x, y: y) }
            }

        case "down":
            if let x = cmd["x"] as? Double, let y = cmd["y"] as? Double {
                let btn = cmd["button"] as? String ?? "left"
                enqueueInput {
                    await controller.ensureFrontmostIfNeeded()
                    input.down(x: x, y: y, button: btn)
                }
            }

        case "drag":
            if let x = cmd["x"] as? Double, let y = cmd["y"] as? Double {
                enqueueInput { input.drag(x: x, y: y) }
            }

        case "up":
            if let x = cmd["x"] as? Double, let y = cmd["y"] as? Double {
                let btn = cmd["button"] as? String ?? "left"
                enqueueInput { input.up(x: x, y: y, button: btn) }
            }

        case "wheel":
            if let x = cmd["x"] as? Double, let y = cmd["y"] as? Double {
                let dx = Int32(cmd["dx"] as? Double ?? 0)
                let dy = Int32(cmd["dy"] as? Double ?? 0)
                enqueueInput { input.wheel(x: x, y: y, dx: dx, dy: dy) }
            }

        case "text":
            if let value = cmd["value"] as? String {
                enqueueInput {
                    await controller.ensureFrontmostIfNeeded()
                    input.typeText(value)
                }
            }

        case "key":
            if let name = cmd["name"] as? String {
                let mods = cmd["modifiers"] as? [String] ?? []
                enqueueInput {
                    await controller.ensureFrontmostIfNeeded()
                    input.pressKey(name: name, modifiers: mods)
                }
            }

        default:
            break
        }
    }
    exit(0)
}

RunLoop.main.run()
