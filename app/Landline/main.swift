// Landline.app: a menu-bar wrapper around the landline daemon, its local dashboard,
// and an upfront macOS permissions sheet (with native drag-and-drop for Full Disk Access).
import ApplicationServices
import Cocoa
import Contacts
import WebKit

/// Thread-safe loopback client for talking to the local landline daemon without putting secrets in argv.
/// Exchanges a one-time `landline launch-code` via `POST /v1/launch` and caches the admin token in memory.
final class DaemonClient {
    let addr: String
    private let outputCLI: ([String]) -> String
    private let lock = NSLock()
    private var cachedToken: String?

    init(addr: String, outputCLI: @escaping ([String]) -> String) {
        self.addr = addr
        self.outputCLI = outputCLI
    }

    func invalidateToken() {
        lock.lock()
        cachedToken = nil
        lock.unlock()
    }

    private func obtainToken(forceRefresh: Bool) -> String? {
        lock.lock()
        if !forceRefresh, let tok = cachedToken, !tok.isEmpty {
            lock.unlock()
            return tok
        }
        lock.unlock()

        let code = outputCLI(["launch-code"])
        guard !code.isEmpty, let url = URL(string: "http://\(addr)/v1/launch") else { return nil }

        var req = URLRequest(url: url, cachePolicy: .reloadIgnoringLocalCacheData, timeoutInterval: 4)
        req.httpMethod = "POST"
        req.setValue("application/json", forHTTPHeaderField: "Content-Type")
        req.httpBody = try? JSONSerialization.data(withJSONObject: ["code": code])

        let (status, json) = syncRequest(req)
        guard status == 200, let key = json?["key"] as? String, !key.isEmpty else { return nil }

        lock.lock()
        cachedToken = key
        lock.unlock()
        return key
    }

    func isHealthy() -> Bool {
        guard let url = URL(string: "http://\(addr)/healthz") else { return false }
        var req = URLRequest(url: url, cachePolicy: .reloadIgnoringLocalCacheData, timeoutInterval: 1.5)
        req.httpMethod = "GET"
        let (status, _) = syncRequest(req)
        return status == 200
    }

    func request(method: String, path: String, body: [String: Any]? = nil, timeout: TimeInterval = 5, startIfNeeded: Bool = true) -> (Int, [String: Any]?) {
        guard let url = URL(string: "http://\(addr)\(path)") else { return (0, nil) }
        if !startIfNeeded {
            lock.lock()
            let hasToken = !(cachedToken?.isEmpty ?? true)
            lock.unlock()
            if !hasToken && !isHealthy() {
                return (0, nil)
            }
        }
        guard let token = obtainToken(forceRefresh: false) else { return (0, nil) }

        let first = perform(method: method, url: url, token: token, body: body, timeout: timeout)
        if first.0 == 401, let refreshed = obtainToken(forceRefresh: true) {
            return perform(method: method, url: url, token: refreshed, body: body, timeout: timeout)
        }
        return first
    }

    private func perform(method: String, url: URL, token: String, body: [String: Any]?, timeout: TimeInterval) -> (Int, [String: Any]?) {
        var req = URLRequest(url: url, cachePolicy: .reloadIgnoringLocalCacheData, timeoutInterval: timeout)
        req.httpMethod = method
        req.setValue("Bearer \(token)", forHTTPHeaderField: "Authorization")
        if let body = body {
            req.setValue("application/json", forHTTPHeaderField: "Content-Type")
            req.httpBody = try? JSONSerialization.data(withJSONObject: body)
        }
        return syncRequest(req)
    }

    private func syncRequest(_ req: URLRequest) -> (Int, [String: Any]?) {
        let sem = DispatchSemaphore(value: 0)
        var status = 0
        var parsed: [String: Any]?
        URLSession.shared.dataTask(with: req) { data, resp, _ in
            status = (resp as? HTTPURLResponse)?.statusCode ?? 0
            if let data = data {
                parsed = try? JSONSerialization.jsonObject(with: data) as? [String: Any]
            }
            sem.signal()
        }.resume()
        _ = sem.wait(timeout: .now() + req.timeoutInterval + 1)
        return (status, parsed)
    }
}

/// Tactile draggable app tile. Dragging it into System Settings -> Privacy & Security -> Full Disk Access
/// registers the signed Landline.app bundle directly without hunting through Finder.
final class AppDragView: NSView, NSDraggingSource {
    let appURL: URL
    private let iconView = NSImageView()
    private let titleLabel = NSTextField(labelWithString: "")
    private let pathLabel = NSTextField(labelWithString: "")
    private let actionPill = NSTextField(labelWithString: "")
    private var tracking: NSTrackingArea?
    private var isHovered = false
    private var isDragging = false
    var isGranted = false {
        didSet { updateAppearance() }
    }

    init(appURL: URL) {
        self.appURL = appURL
        super.init(frame: NSRect(x: 0, y: 0, width: 504, height: 64))
        wantsLayer = true
        layer?.cornerRadius = 10
        layer?.borderWidth = 1

        iconView.frame = NSRect(x: 34, y: 12, width: 40, height: 40)
        iconView.image = NSWorkspace.shared.icon(forFile: appURL.path)
        iconView.imageScaling = .scaleProportionallyUpOrDown
        addSubview(iconView)

        titleLabel.frame = NSRect(x: 86, y: 32, width: 224, height: 18)
        titleLabel.font = .systemFont(ofSize: 13.5, weight: .semibold)
        titleLabel.stringValue = appURL.lastPathComponent
        addSubview(titleLabel)

        pathLabel.frame = NSRect(x: 86, y: 13, width: 244, height: 16)
        pathLabel.font = .monospacedSystemFont(ofSize: 11, weight: .regular)
        pathLabel.textColor = .secondaryLabelColor
        pathLabel.lineBreakMode = .byTruncatingMiddle
        pathLabel.stringValue = appURL.path
        addSubview(pathLabel)

        actionPill.frame = NSRect(x: 336, y: 20, width: 152, height: 24)
        actionPill.alignment = .center
        actionPill.font = .systemFont(ofSize: 11.5, weight: .semibold)
        actionPill.wantsLayer = true
        actionPill.layer?.cornerRadius = 6
        actionPill.layer?.borderWidth = 1
        addSubview(actionPill)

        updateAppearance()
    }

    required init?(coder: NSCoder) { nil }

    override func updateTrackingAreas() {
        super.updateTrackingAreas()
        if let t = tracking { removeTrackingArea(t) }
        let area = NSTrackingArea(rect: bounds, options: [.mouseEnteredAndExited, .activeInKeyWindow, .cursorUpdate], owner: self, userInfo: nil)
        addTrackingArea(area)
        tracking = area
    }

    override func cursorUpdate(with event: NSEvent) {
        (isDragging ? NSCursor.closedHand : NSCursor.openHand).set()
    }

    override func mouseEntered(with event: NSEvent) {
        isHovered = true
        NSCursor.openHand.set()
        updateAppearance()
    }

    override func mouseExited(with event: NSEvent) {
        isHovered = false
        NSCursor.arrow.set()
        updateAppearance()
    }

    override func mouseDown(with event: NSEvent) {
        NSCursor.closedHand.set()
    }

    override func mouseUp(with event: NSEvent) {
        (isHovered ? NSCursor.openHand : NSCursor.arrow).set()
    }

    override func viewDidChangeEffectiveAppearance() {
        super.viewDidChangeEffectiveAppearance()
        updateAppearance()
    }

    override func draw(_ dirtyRect: NSRect) {
        super.draw(dirtyRect)
        // Draw crisp 6-dot tactile drag grip on the left edge.
        let dotColor = (isHovered || isDragging) ? NSColor.controlAccentColor.withAlphaComponent(0.75) : NSColor.tertiaryLabelColor
        dotColor.setFill()
        for col in 0..<2 {
            for row in 0..<3 {
                let x = 13.0 + Double(col) * 6.0
                let y = 22.0 + Double(row) * 8.0
                NSBezierPath(ovalIn: NSRect(x: x, y: y, width: 3.0, height: 3.0)).fill()
            }
        }
    }

    private func updateAppearance() {
        guard let l = layer else { return }
        let accent = NSColor.controlAccentColor
        let okColor = NSColor.systemGreen
        if isDragging {
            alphaValue = 0.58
            l.borderColor = accent.cgColor
            l.backgroundColor = accent.withAlphaComponent(0.08).cgColor
            actionPill.stringValue = "Drop in list"
            actionPill.textColor = accent
            actionPill.layer?.borderColor = accent.withAlphaComponent(0.55).cgColor
            actionPill.layer?.backgroundColor = accent.withAlphaComponent(0.12).cgColor
        } else if isGranted {
            alphaValue = 1.0
            l.borderColor = okColor.withAlphaComponent(isHovered ? 0.55 : 0.35).cgColor
            l.backgroundColor = okColor.withAlphaComponent(isHovered ? 0.08 : 0.05).cgColor
            actionPill.stringValue = "Granted"
            actionPill.textColor = okColor
            actionPill.layer?.borderColor = okColor.withAlphaComponent(0.4).cgColor
            actionPill.layer?.backgroundColor = okColor.withAlphaComponent(0.12).cgColor
        } else if isHovered {
            alphaValue = 1.0
            l.borderColor = accent.withAlphaComponent(0.75).cgColor
            l.backgroundColor = accent.withAlphaComponent(0.07).cgColor
            actionPill.stringValue = "Drag into list  \u{2192}"
            actionPill.textColor = accent
            actionPill.layer?.borderColor = accent.withAlphaComponent(0.5).cgColor
            actionPill.layer?.backgroundColor = accent.withAlphaComponent(0.12).cgColor
        } else {
            alphaValue = 1.0
            l.borderColor = NSColor.separatorColor.cgColor
            l.backgroundColor = NSColor.controlBackgroundColor.cgColor
            actionPill.stringValue = "Drag into list  \u{2192}"
            actionPill.textColor = .secondaryLabelColor
            actionPill.layer?.borderColor = NSColor.separatorColor.cgColor
            actionPill.layer?.backgroundColor = NSColor.clear.cgColor
        }
        needsDisplay = true
    }

    private func compositeDragPreview() -> NSImage {
        let size = NSSize(width: 196, height: 52)
        let img = NSImage(size: size)
        img.lockFocus()
        let rect = NSRect(origin: .zero, size: size).insetBy(dx: 2, dy: 2)
        let path = NSBezierPath(roundedRect: rect, xRadius: 10, yRadius: 10)
        NSColor.windowBackgroundColor.withAlphaComponent(0.95).setFill()
        path.fill()
        NSColor.controlAccentColor.withAlphaComponent(0.7).setStroke()
        path.lineWidth = 1.5
        path.stroke()
        let appIcon = NSWorkspace.shared.icon(forFile: appURL.path)
        appIcon.draw(in: NSRect(x: 10, y: 8, width: 36, height: 36))
        let attrs: [NSAttributedString.Key: Any] = [
            .font: NSFont.systemFont(ofSize: 13, weight: .semibold),
            .foregroundColor: NSColor.labelColor,
        ]
        (appURL.lastPathComponent as NSString).draw(at: NSPoint(x: 54, y: 24), withAttributes: attrs)
        let subAttrs: [NSAttributedString.Key: Any] = [
            .font: NSFont.systemFont(ofSize: 10.5, weight: .medium),
            .foregroundColor: NSColor.secondaryLabelColor,
        ]
        ("Drop into Full Disk Access" as NSString).draw(at: NSPoint(x: 54, y: 10), withAttributes: subAttrs)
        img.unlockFocus()
        return img
    }

    override func mouseDragged(with event: NSEvent) {
        let item = NSDraggingItem(pasteboardWriter: appURL as NSURL)
        let preview = compositeDragPreview()
        let p = convert(event.locationInWindow, from: nil)
        item.setDraggingFrame(NSRect(x: max(0, p.x - 42), y: max(0, p.y - 26), width: preview.size.width, height: preview.size.height), contents: preview)
        isDragging = true
        updateAppearance()
        beginDraggingSession(with: [item], event: event, source: self)
    }

    func draggingSession(_ session: NSDraggingSession, sourceOperationMaskFor context: NSDraggingContext) -> NSDragOperation {
        .copy
    }

    func draggingSession(_ session: NSDraggingSession, endedAt screenPoint: NSPoint, operation: NSDragOperation) {
        isDragging = false
        NSCursor.arrow.set()
        updateAppearance()
    }
}

/// Upfront macOS permissions sheet: guides Full Disk Access (with native drag-and-drop), Contacts,
/// and Start at Login. Automation (Messages) is intentionally omitted here and only requested
/// just-in-time when the user enables Texts: Send in Agents.
final class PermissionsController: NSWindowController {
    private let onContinue: () -> Void
    private let daemon: DaemonClient
    private let isTestEnv: Bool
    private var pollTimer: Timer?
    private var isRefreshing = false
    private var isEnablingLogin = false

    private let progressPill = NSTextField(labelWithString: "")
    private let progressTrack = NSView()
    private let progressFill = NSView()
    private let appPathWarn = NSTextField(wrappingLabelWithString: "")

    private let step1Circle = NSTextField(labelWithString: "1")
    private let step2Circle = NSTextField(labelWithString: "2")
    private let step3Circle = NSTextField(labelWithString: "3")
    private let step4Circle = NSTextField(labelWithString: "4")
    private let step5Circle = NSTextField(labelWithString: "5")
    private let fdaBadge = NSTextField(labelWithString: "")
    private let contactsBadge = NSTextField(labelWithString: "")
    private let loginBadge = NSTextField(labelWithString: "")
    private let screenRecBadge = NSTextField(labelWithString: "")
    private let accessibilityBadge = NSTextField(labelWithString: "")
    private let allowContactsBtn = NSButton(title: "Allow Contacts", target: nil, action: nil)
    private let enableLoginBtn = NSButton(title: "Enable", target: nil, action: nil)
    private let allowScreenRecBtn = NSButton(title: "Allow", target: nil, action: nil)
    private let allowAccessibilityBtn = NSButton(title: "Allow", target: nil, action: nil)
    private var dragTile: AppDragView!

    init(daemon: DaemonClient, isTestEnv: Bool, onContinue: @escaping () -> Void) {
        self.daemon = daemon
        self.isTestEnv = isTestEnv
        self.onContinue = onContinue
        let w = NSWindow(
            contentRect: NSRect(x: 0, y: 0, width: 584, height: 674),
            styleMask: [.titled, .closable],
            backing: .buffered,
            defer: false
        )
        w.title = "Landline: Mac Permissions"
        w.isReleasedWhenClosed = false
        w.center()
        super.init(window: w)
        buildUI(in: w.contentView!)
        applyLocalFallbackStatus()
        refresh()
    }

    required init?(coder: NSCoder) { nil }

    func show() {
        refresh()
        pollTimer?.invalidate()
        pollTimer = Timer.scheduledTimer(withTimeInterval: 2, repeats: true) { [weak self] _ in self?.refresh() }
        NSApp.activate(ignoringOtherApps: true)
        window?.makeKeyAndOrderFront(nil)
    }

    override func close() {
        pollTimer?.invalidate()
        pollTimer = nil
        super.close()
    }

    private func makeStepCircle(_ field: NSTextField, frame: NSRect) {
        field.frame = frame
        field.alignment = .center
        field.font = .systemFont(ofSize: 11.5, weight: .bold)
        field.wantsLayer = true
        field.layer?.cornerRadius = frame.height / 2
        field.layer?.borderWidth = 1
    }

    private func makeCard(frame: NSRect) -> NSView {
        let v = NSView(frame: frame)
        v.wantsLayer = true
        v.layer?.cornerRadius = 11
        v.layer?.borderWidth = 1
        v.layer?.borderColor = NSColor.separatorColor.cgColor
        v.layer?.backgroundColor = NSColor.controlBackgroundColor.withAlphaComponent(0.55).cgColor
        return v
    }

    private func buildUI(in root: NSView) {
        let dy: CGFloat = 148
        // Header with app icon, title, trust note, and progress pill
        let icon = NSImageView(frame: NSRect(x: 24, y: 468 + dy, width: 34, height: 34))
        icon.image = NSWorkspace.shared.icon(forFile: Bundle.main.bundlePath)
        icon.imageScaling = .scaleProportionallyUpOrDown
        root.addSubview(icon)

        let title = NSTextField(labelWithString: "Set up Mac permissions")
        title.font = .systemFont(ofSize: 17.5, weight: .semibold)
        title.frame = NSRect(x: 68, y: 482 + dy, width: 340, height: 22)
        root.addSubview(title)

        let trust = NSTextField(labelWithString: "All texts, calls, contacts, and mail stay local on this Mac.")
        trust.font = .systemFont(ofSize: 12)
        trust.textColor = .secondaryLabelColor
        trust.frame = NSRect(x: 68, y: 464 + dy, width: 360, height: 16)
        root.addSubview(trust)

        progressPill.frame = NSRect(x: 432, y: 475 + dy, width: 128, height: 22)
        progressPill.alignment = .center
        progressPill.font = .systemFont(ofSize: 11.5, weight: .semibold)
        progressPill.wantsLayer = true
        progressPill.layer?.cornerRadius = 11
        progressPill.layer?.borderWidth = 1
        root.addSubview(progressPill)

        progressTrack.frame = NSRect(x: 24, y: 452 + dy, width: 536, height: 3)
        progressTrack.wantsLayer = true
        progressTrack.layer?.cornerRadius = 1.5
        progressTrack.layer?.backgroundColor = NSColor.separatorColor.withAlphaComponent(0.5).cgColor
        root.addSubview(progressTrack)

        progressFill.frame = NSRect(x: 0, y: 0, width: 0, height: 3)
        progressFill.wantsLayer = true
        progressFill.layer?.cornerRadius = 1.5
        progressFill.layer?.backgroundColor = NSColor.systemGreen.cgColor
        progressTrack.addSubview(progressFill)

        appPathWarn.font = .systemFont(ofSize: 11.5, weight: .medium)
        appPathWarn.textColor = .systemOrange
        appPathWarn.frame = NSRect(x: 24, y: 430 + dy, width: 536, height: 18)
        root.addSubview(appPathWarn)

        // Step 1: Full Disk Access + tactile drag-and-drop card
        let fdaCard = makeCard(frame: NSRect(x: 24, y: 240 + dy, width: 536, height: 184))
        root.addSubview(fdaCard)

        makeStepCircle(step1Circle, frame: NSRect(x: 16, y: 144, width: 22, height: 22))
        fdaCard.addSubview(step1Circle)

        let fdaTitle = NSTextField(labelWithString: "Full Disk Access")
        fdaTitle.font = .systemFont(ofSize: 14, weight: .semibold)
        fdaTitle.frame = NSRect(x: 46, y: 146, width: 140, height: 18)
        fdaCard.addSubview(fdaTitle)

        let fdaScope = NSTextField(labelWithString: "iMessage, SMS, Call History")
        fdaScope.font = .systemFont(ofSize: 12)
        fdaScope.textColor = .secondaryLabelColor
        fdaScope.frame = NSRect(x: 182, y: 147, width: 195, height: 16)
        fdaCard.addSubview(fdaScope)

        fdaBadge.alignment = .right
        fdaBadge.font = .systemFont(ofSize: 11.5, weight: .semibold)
        fdaBadge.frame = NSRect(x: 386, y: 147, width: 134, height: 16)
        fdaCard.addSubview(fdaBadge)

        let fdaSteps = NSTextField(labelWithString: "1. Open System Settings   2. Drag the Landline.app tile below into the list")
        fdaSteps.font = .systemFont(ofSize: 12)
        fdaSteps.textColor = .secondaryLabelColor
        fdaSteps.frame = NSRect(x: 16, y: 120, width: 504, height: 16)
        fdaCard.addSubview(fdaSteps)

        let openFDA = NSButton(title: "Open Full Disk Access", target: self, action: #selector(openFullDiskAccess))
        openFDA.bezelStyle = .rounded
        openFDA.contentTintColor = .controlAccentColor
        openFDA.frame = NSRect(x: 16, y: 86, width: 174, height: 28)
        fdaCard.addSubview(openFDA)

        let revealApp = NSButton(title: "Reveal in Finder", target: self, action: #selector(revealInFinder))
        revealApp.bezelStyle = .rounded
        revealApp.frame = NSRect(x: 198, y: 86, width: 130, height: 28)
        fdaCard.addSubview(revealApp)

        dragTile = AppDragView(appURL: Bundle.main.bundleURL)
        dragTile.frame = NSRect(x: 16, y: 14, width: 504, height: 64)
        fdaCard.addSubview(dragTile)

        // Step 2: Contacts
        let contactsCard = makeCard(frame: NSRect(x: 24, y: 158 + dy, width: 536, height: 70))
        root.addSubview(contactsCard)

        makeStepCircle(step2Circle, frame: NSRect(x: 16, y: 24, width: 22, height: 22))
        contactsCard.addSubview(step2Circle)

        let contactsTitle = NSTextField(labelWithString: "Contacts")
        contactsTitle.font = .systemFont(ofSize: 13.5, weight: .semibold)
        contactsTitle.frame = NSRect(x: 48, y: 36, width: 220, height: 18)
        contactsCard.addSubview(contactsTitle)

        let contactsSub = NSTextField(labelWithString: "Resolve phone numbers and emails to sender names")
        contactsSub.font = .systemFont(ofSize: 11.5)
        contactsSub.textColor = .secondaryLabelColor
        contactsSub.frame = NSRect(x: 48, y: 16, width: 320, height: 15)
        contactsCard.addSubview(contactsSub)

        contactsBadge.alignment = .right
        contactsBadge.font = .systemFont(ofSize: 11.5, weight: .semibold)
        contactsBadge.frame = NSRect(x: 340, y: 26, width: 92, height: 16)
        contactsCard.addSubview(contactsBadge)

        allowContactsBtn.target = self
        allowContactsBtn.action = #selector(requestContacts)
        allowContactsBtn.bezelStyle = .rounded
        allowContactsBtn.frame = NSRect(x: 438, y: 21, width: 84, height: 28)
        contactsCard.addSubview(allowContactsBtn)

        // Step 3: Start at Login
        let loginCard = makeCard(frame: NSRect(x: 24, y: 76 + dy, width: 536, height: 70))
        root.addSubview(loginCard)

        makeStepCircle(step3Circle, frame: NSRect(x: 16, y: 24, width: 22, height: 22))
        loginCard.addSubview(step3Circle)

        let loginTitle = NSTextField(labelWithString: "Start at Login")
        loginTitle.font = .systemFont(ofSize: 13.5, weight: .semibold)
        loginTitle.frame = NSRect(x: 48, y: 36, width: 220, height: 18)
        loginCard.addSubview(loginTitle)

        let loginSub = NSTextField(labelWithString: "Run Landline automatically in the background")
        loginSub.font = .systemFont(ofSize: 11.5)
        loginSub.textColor = .secondaryLabelColor
        loginSub.frame = NSRect(x: 48, y: 16, width: 320, height: 15)
        loginCard.addSubview(loginSub)

        loginBadge.alignment = .right
        loginBadge.font = .systemFont(ofSize: 11.5, weight: .semibold)
        loginBadge.frame = NSRect(x: 340, y: 26, width: 92, height: 16)
        loginCard.addSubview(loginBadge)

        enableLoginBtn.target = self
        enableLoginBtn.action = #selector(enableStartAtLogin)
        enableLoginBtn.bezelStyle = .rounded
        enableLoginBtn.frame = NSRect(x: 438, y: 21, width: 84, height: 28)
        loginCard.addSubview(enableLoginBtn)

        // Step 4: Screen Recording
        let screenRecCard = makeCard(frame: NSRect(x: 24, y: 150, width: 536, height: 64))
        root.addSubview(screenRecCard)

        makeStepCircle(step4Circle, frame: NSRect(x: 16, y: 21, width: 22, height: 22))
        screenRecCard.addSubview(step4Circle)

        let screenRecTitle = NSTextField(labelWithString: "Screen Recording")
        screenRecTitle.font = .systemFont(ofSize: 13.5, weight: .semibold)
        screenRecTitle.frame = NSRect(x: 48, y: 23, width: 220, height: 18)
        screenRecCard.addSubview(screenRecTitle)

        screenRecBadge.alignment = .right
        screenRecBadge.font = .systemFont(ofSize: 11.5, weight: .semibold)
        screenRecBadge.frame = NSRect(x: 340, y: 23, width: 92, height: 16)
        screenRecCard.addSubview(screenRecBadge)

        allowScreenRecBtn.target = self
        allowScreenRecBtn.action = #selector(requestScreenRecording)
        allowScreenRecBtn.bezelStyle = .rounded
        allowScreenRecBtn.frame = NSRect(x: 438, y: 18, width: 84, height: 28)
        screenRecCard.addSubview(allowScreenRecBtn)

        // Step 5: Accessibility
        let accessibilityCard = makeCard(frame: NSRect(x: 24, y: 76, width: 536, height: 64))
        root.addSubview(accessibilityCard)

        makeStepCircle(step5Circle, frame: NSRect(x: 16, y: 21, width: 22, height: 22))
        accessibilityCard.addSubview(step5Circle)

        let accessibilityTitle = NSTextField(labelWithString: "Accessibility")
        accessibilityTitle.font = .systemFont(ofSize: 13.5, weight: .semibold)
        accessibilityTitle.frame = NSRect(x: 48, y: 23, width: 220, height: 18)
        accessibilityCard.addSubview(accessibilityTitle)

        accessibilityBadge.alignment = .right
        accessibilityBadge.font = .systemFont(ofSize: 11.5, weight: .semibold)
        accessibilityBadge.frame = NSRect(x: 340, y: 23, width: 92, height: 16)
        accessibilityCard.addSubview(accessibilityBadge)

        allowAccessibilityBtn.target = self
        allowAccessibilityBtn.action = #selector(requestAccessibility)
        allowAccessibilityBtn.bezelStyle = .rounded
        allowAccessibilityBtn.frame = NSRect(x: 438, y: 18, width: 84, height: 28)
        accessibilityCard.addSubview(allowAccessibilityBtn)

        // Footer bar with divider, live check status, quiet Reset menu, and Continue
        let sep = NSBox(frame: NSRect(x: 0, y: 60, width: 584, height: 1))
        sep.boxType = .separator
        root.addSubview(sep)

        let liveNote = NSTextField(labelWithString: "Checking permissions automatically")
        liveNote.font = .systemFont(ofSize: 11.5)
        liveNote.textColor = .tertiaryLabelColor
        liveNote.frame = NSRect(x: 24, y: 22, width: 220, height: 16)
        root.addSubview(liveNote)

        let resetPop = NSPopUpButton(frame: NSRect(x: 256, y: 16, width: 136, height: 26), pullsDown: true)
        resetPop.bezelStyle = .rounded
        resetPop.addItem(withTitle: "Reset permission")
        let resetFDAItem = NSMenuItem(title: "Reset Full Disk Access…", action: #selector(resetFullDiskAccess), keyEquivalent: "")
        resetFDAItem.target = self
        resetPop.menu?.addItem(resetFDAItem)
        let resetContactsItem = NSMenuItem(title: "Reset Contacts…", action: #selector(resetContacts), keyEquivalent: "")
        resetContactsItem.target = self
        resetPop.menu?.addItem(resetContactsItem)
        let resetScreenRecItem = NSMenuItem(title: "Reset Screen Recording…", action: #selector(resetScreenRecording), keyEquivalent: "")
        resetScreenRecItem.target = self
        resetPop.menu?.addItem(resetScreenRecItem)
        let resetAccessibilityItem = NSMenuItem(title: "Reset Accessibility…", action: #selector(resetAccessibility), keyEquivalent: "")
        resetAccessibilityItem.target = self
        resetPop.menu?.addItem(resetAccessibilityItem)
        root.addSubview(resetPop)

        let cont = NSButton(title: "Continue to Landline", target: self, action: #selector(continuePressed))
        cont.bezelStyle = .rounded
        cont.keyEquivalent = "\r"
        cont.frame = NSRect(x: 402, y: 14, width: 158, height: 32)
        root.addSubview(cont)
    }

    static func launchAgentLabel() -> String {
        let env = ProcessInfo.processInfo.environment
        if let label = env["LANDLINE_LAUNCHD_LABEL"], !label.isEmpty, label.hasPrefix("com.landline.") {
            return label
        }
        return "com.landline.serve"
    }

    static func launchAgentPlistPath() -> String {
        NSHomeDirectory() + "/Library/LaunchAgents/\(launchAgentLabel()).plist"
    }

    static func hasFullDiskAccess() -> Bool {
        let paths = [
            NSHomeDirectory() + "/Library/Messages/chat.db",
            NSHomeDirectory() + "/Library/Application Support/CallHistoryDB/CallHistory.storedata",
            NSHomeDirectory() + "/Library/Safari/Bookmarks.plist",
        ]
        for p in paths where FileManager.default.fileExists(atPath: p) {
            if let fh = FileHandle(forReadingAtPath: p) {
                try? fh.close()
                return true
            }
            return false
        }
        return false
    }

    private func styleStepCircle(_ field: NSTextField, num: String, ok: Bool) {
        field.stringValue = ok ? "\u{2713}" : num
        if ok {
            field.textColor = .systemGreen
            field.layer?.borderColor = NSColor.systemGreen.withAlphaComponent(0.5).cgColor
            field.layer?.backgroundColor = NSColor.systemGreen.withAlphaComponent(0.14).cgColor
        } else {
            field.textColor = .secondaryLabelColor
            field.layer?.borderColor = NSColor.separatorColor.cgColor
            field.layer?.backgroundColor = NSColor.clear.cgColor
        }
    }

    private func setBadge(_ field: NSTextField, ok: Bool, text: String) {
        field.stringValue = ok ? "\u{25CF} \(text)" : "\u{25CB} \(text)"
        field.textColor = ok ? .systemGreen : .systemOrange
    }

    private func applyAppPathWarning(inApplications: Bool) {
        appPathWarn.stringValue = inApplications ? "" : "Move Landline.app to /Applications so macOS keeps permissions across updates."
    }

    private func applyStatus(fda: Bool, contactsGranted: Bool, loginOn: Bool, screenRecGranted: Bool, accessibilityGranted: Bool, inApplications: Bool) {
        applyAppPathWarning(inApplications: inApplications)
        let cGranted = contactsGranted || CNContactStore.authorizationStatus(for: .contacts) == .authorized

        styleStepCircle(step1Circle, num: "1", ok: fda)
        styleStepCircle(step2Circle, num: "2", ok: cGranted)
        styleStepCircle(step3Circle, num: "3", ok: loginOn)
        styleStepCircle(step4Circle, num: "4", ok: screenRecGranted)
        styleStepCircle(step5Circle, num: "5", ok: accessibilityGranted)

        dragTile.isGranted = fda
        setBadge(fdaBadge, ok: fda, text: fda ? "Granted" : "Needs access")

        if cGranted {
            setBadge(contactsBadge, ok: true, text: "Granted")
            allowContactsBtn.title = "Granted"
            allowContactsBtn.isEnabled = false
        } else {
            let cStatus = CNContactStore.authorizationStatus(for: .contacts)
            switch cStatus {
            case .denied, .restricted:
                setBadge(contactsBadge, ok: false, text: "Denied")
                allowContactsBtn.title = "Settings"
            default:
                setBadge(contactsBadge, ok: false, text: "Needed")
                allowContactsBtn.title = "Allow"
            }
            allowContactsBtn.isEnabled = true
        }

        setBadge(loginBadge, ok: loginOn, text: loginOn ? "On" : "Off")
        if !isEnablingLogin {
            enableLoginBtn.isEnabled = !loginOn
            enableLoginBtn.title = loginOn ? "On" : "Enable"
        }

        setBadge(screenRecBadge, ok: screenRecGranted, text: screenRecGranted ? "Granted" : "Needs access")
        allowScreenRecBtn.title = screenRecGranted ? "Granted" : "Allow"
        allowScreenRecBtn.isEnabled = !screenRecGranted

        setBadge(accessibilityBadge, ok: accessibilityGranted, text: accessibilityGranted ? "Granted" : "Needs access")
        allowAccessibilityBtn.title = accessibilityGranted ? "Granted" : "Allow"
        allowAccessibilityBtn.isEnabled = !accessibilityGranted

        let readyCount = (fda ? 1 : 0) + (cGranted ? 1 : 0) + (loginOn ? 1 : 0) + (screenRecGranted ? 1 : 0) + (accessibilityGranted ? 1 : 0)
        progressFill.frame = NSRect(x: 0, y: 0, width: (536.0 * Double(readyCount)) / 5.0, height: 3)
        if readyCount == 5 {
            progressPill.stringValue = "All 5 ready"
            progressPill.textColor = .systemGreen
            progressPill.layer?.borderColor = NSColor.systemGreen.withAlphaComponent(0.45).cgColor
            progressPill.layer?.backgroundColor = NSColor.systemGreen.withAlphaComponent(0.12).cgColor
        } else {
            progressPill.stringValue = "\(readyCount) of 5 ready"
            progressPill.textColor = .systemOrange
            progressPill.layer?.borderColor = NSColor.systemOrange.withAlphaComponent(0.45).cgColor
            progressPill.layer?.backgroundColor = NSColor.systemOrange.withAlphaComponent(0.10).cgColor
        }
    }

    private func applyLocalFallbackStatus() {
        let inApps = Bundle.main.bundlePath.hasPrefix("/Applications/")
        let fda = PermissionsController.hasFullDiskAccess()
        let contacts = CNContactStore.authorizationStatus(for: .contacts) == .authorized
        let hasLogin = FileManager.default.fileExists(atPath: PermissionsController.launchAgentPlistPath())
        let screenRec = CGPreflightScreenCaptureAccess()
        let accessibility = AXIsProcessTrusted()
        applyStatus(fda: fda, contactsGranted: contacts, loginOn: hasLogin, screenRecGranted: screenRec, accessibilityGranted: accessibility, inApplications: inApps)
    }

    private func refresh() {
        if isRefreshing { return }
        isRefreshing = true
        DispatchQueue.global().async {
            let (status, json) = self.daemon.request(method: "GET", path: "/v1/permissions", timeout: 2.5, startIfNeeded: false)
            DispatchQueue.main.async {
                self.isRefreshing = false
                if status == 200, let json = json {
                    let fda = ((json["full_disk_access"] as? [String: Any])?["granted"] as? Bool) ?? PermissionsController.hasFullDiskAccess()
                    let contacts = ((json["contacts"] as? [String: Any])?["granted"] as? Bool) ?? (CNContactStore.authorizationStatus(for: .contacts) == .authorized)
                    let loginOn = ((json["start_at_login"] as? [String: Any])?["on"] as? Bool) ?? FileManager.default.fileExists(atPath: PermissionsController.launchAgentPlistPath())
                    let screenRec = ((json["screen_recording"] as? [String: Any])?["granted"] as? Bool) ?? CGPreflightScreenCaptureAccess()
                    let accessibility = ((json["accessibility"] as? [String: Any])?["granted"] as? Bool) ?? AXIsProcessTrusted()
                    let inApps = ((json["app"] as? [String: Any])?["in_applications"] as? Bool) ?? Bundle.main.bundlePath.hasPrefix("/Applications/")
                    self.applyStatus(fda: fda, contactsGranted: contacts, loginOn: loginOn, screenRecGranted: screenRec, accessibilityGranted: accessibility, inApplications: inApps)
                } else {
                    // Fallback to local checks only while the daemon is still booting.
                    self.applyLocalFallbackStatus()
                }
            }
        }
    }

    private func openSettings(_ anchor: String) {
        if let u = URL(string: "x-apple.systempreferences:com.apple.preference.security?\(anchor)") {
            NSWorkspace.shared.open(u)
        }
    }

    @objc private func openFullDiskAccess() { openSettings("Privacy_AllFiles") }
    @objc private func revealInFinder() { NSWorkspace.shared.activateFileViewerSelecting([Bundle.main.bundleURL]) }

    /// Called just-in-time from the Web UI bridge when the user enables Texts: Send in Agents.
    @objc func requestAutomation() {
        DispatchQueue.global().async {
            let p = Process()
            p.executableURL = URL(fileURLWithPath: "/usr/bin/osascript")
            p.arguments = ["-e", "tell application \"Messages\" to count of accounts"]
            p.standardOutput = FileHandle.nullDevice
            p.standardError = FileHandle.nullDevice
            try? p.run()
            p.waitUntilExit()
            DispatchQueue.main.async { self.refresh() }
        }
    }

    @objc func requestContacts() {
        let status = CNContactStore.authorizationStatus(for: .contacts)
        if status == .denied || status == .restricted {
            openSettings("Privacy_Contacts")
            return
        }
        CNContactStore().requestAccess(for: .contacts) { _, _ in
            DispatchQueue.main.async { self.refresh() }
        }
    }

    @objc func requestAccessibility() {
        let opts = [kAXTrustedCheckOptionPrompt.takeUnretainedValue() as String: true] as CFDictionary
        _ = AXIsProcessTrustedWithOptions(opts)
        DispatchQueue.main.async { self.refresh() }
    }

    @objc func requestScreenRecording() {
        _ = CGRequestScreenCaptureAccess()
        DispatchQueue.main.async { self.refresh() }
    }

    @objc private func resetFullDiskAccess() {
        confirmAndReset(service: "full_disk_access", tccService: "SystemPolicyAllFiles", label: "Full Disk Access", settingsAnchor: "Privacy_AllFiles")
    }

    @objc private func resetContacts() {
        confirmAndReset(service: "contacts", tccService: "AddressBook", label: "Contacts", settingsAnchor: "Privacy_Contacts")
    }

    @objc private func resetScreenRecording() {
        confirmAndReset(service: "screen_recording", tccService: "ScreenCapture", label: "Screen Recording", settingsAnchor: "Privacy_ScreenCapture")
    }

    @objc private func resetAccessibility() {
        confirmAndReset(service: "accessibility", tccService: "Accessibility", label: "Accessibility", settingsAnchor: "Privacy_Accessibility")
    }

    private func confirmAndReset(service: String, tccService: String, label: String, settingsAnchor: String) {
        let alert = NSAlert()
        alert.messageText = "Reset \(label) permission?"
        alert.informativeText = "This clears the macOS \(label) permission for com.landline.app and com.landline.cli so macOS can ask again cleanly. You will need to grant \(label) again in System Settings."
        alert.alertStyle = .warning
        alert.addButton(withTitle: "Reset")
        alert.addButton(withTitle: "Cancel")
        guard alert.runModal() == .alertFirstButtonReturn else { return }

        DispatchQueue.global().async {
            let (status, _) = self.daemon.request(method: "POST", path: "/v1/permissions/reset", body: ["service": service], timeout: 10)
            if status != 200 && !self.isTestEnv {
                for bid in ["com.landline.app", "com.landline.cli"] {
                    let p = Process()
                    p.executableURL = URL(fileURLWithPath: "/usr/bin/tccutil")
                    p.arguments = ["reset", tccService, bid]
                    p.standardOutput = FileHandle.nullDevice
                    p.standardError = FileHandle.nullDevice
                    try? p.run()
                    p.waitUntilExit()
                }
            }
            DispatchQueue.main.async {
                self.refresh()
                if !self.isTestEnv {
                    self.openSettings(settingsAnchor)
                }
            }
        }
    }

    @objc private func enableStartAtLogin() {
        if isEnablingLogin { return }
        isEnablingLogin = true
        enableLoginBtn.isEnabled = false
        enableLoginBtn.title = "Enabling…"
        DispatchQueue.global().async {
            let (status, json) = self.daemon.request(method: "POST", path: "/v1/permissions/start-at-login", body: ["enabled": true], timeout: 15)
            let restarting = (json?["restarting"] as? Bool) ?? false
            let errMsg = json?["error"] as? String
            let fixMsg = json?["fix"] as? String
            if restarting {
                self.daemon.invalidateToken()
            }
            DispatchQueue.main.async {
                self.isEnablingLogin = false
                if status != 200 {
                    let alert = NSAlert()
                    alert.messageText = "Could not enable Start at Login"
                    var info = errMsg ?? "The Landline daemon did not answer (status \(status))."
                    if let fix = fixMsg, !fix.isEmpty {
                        info += "\n\n" + fix
                    }
                    alert.informativeText = info
                    alert.alertStyle = .warning
                    alert.addButton(withTitle: "OK")
                    alert.runModal()
                }
                self.refresh()
                if restarting {
                    DispatchQueue.main.asyncAfter(deadline: .now() + 2.0) { [weak self] in self?.refresh() }
                }
            }
        }
    }

    @objc private func continuePressed() {
        close()
        onContinue()
    }
}

final class AppDelegate: NSObject, NSApplicationDelegate, WKNavigationDelegate, WKUIDelegate, WKScriptMessageHandler {
    let item = NSStatusBar.system.statusItem(withLength: NSStatusItem.variableLength)
    var window: NSWindow?
    var web: WKWebView?
    var perms: PermissionsController?
    var timer: Timer?
    var paused = false
    var downCount = 0
    var isStartingDaemon = false
    var webLoaded = false
    let pauseItem = NSMenuItem(title: "Pause Outside Access and Sends", action: #selector(togglePause), keyEquivalent: "p")
    let addr = ProcessInfo.processInfo.environment["LANDLINE_ADDR"] ?? "127.0.0.1:47600"
    let isTestEnv = ProcessInfo.processInfo.environment["LANDLINE_HOME"] != nil
    lazy var daemon = DaemonClient(addr: addr) { [weak self] args in self?.output(args) ?? "" }

    var cli: String {
        let bundled = Bundle.main.bundlePath + "/Contents/MacOS/landline"
        if FileManager.default.isExecutableFile(atPath: bundled) { return bundled }
        for p in ["/opt/homebrew/bin/landline", "/usr/local/bin/landline"] where FileManager.default.isExecutableFile(atPath: p) { return p }
        return bundled
    }
    var home: String {
        ProcessInfo.processInfo.environment["LANDLINE_HOME"] ?? NSHomeDirectory() + "/Library/Application Support/Landline"
    }
    var expectedPort: Int? {
        guard let colon = addr.lastIndex(of: ":") else { return nil }
        return Int(addr[addr.index(after: colon)...])
    }

    func applicationDidFinishLaunching(_ note: Notification) {
        NSApp.setActivationPolicy(.accessory)
        item.button?.title = "◌ Landline"
        let menu = NSMenu()
        menu.addItem(withTitle: "Open Landline", action: #selector(open), keyEquivalent: "o").target = self
        menu.addItem(withTitle: "Permissions…", action: #selector(openPermissions), keyEquivalent: ",").target = self
        menu.addItem(withTitle: "Check for Updates…", action: #selector(checkForUpdates), keyEquivalent: "u").target = self
        menu.addItem(withTitle: "Send Test Event", action: #selector(test), keyEquivalent: "t").target = self
        pauseItem.target = self
        menu.addItem(pauseItem) // the kill switch
        menu.addItem(.separator())
        menu.addItem(withTitle: "Quit", action: #selector(quit), keyEquivalent: "q").target = self
        item.menu = menu
        ensureDaemon()
        timer = Timer.scheduledTimer(withTimeInterval: 5, repeats: true) { [weak self] _ in self?.poll() }
        poll()
        let firstRun = !FileManager.default.fileExists(atPath: home + "/landline.db")
        let background = ProcessInfo.processInfo.arguments.contains("--background")
            || ProcessInfo.processInfo.environment["LANDLINE_BACKGROUND"] == "1"
        if ProcessInfo.processInfo.environment["LANDLINE_SHOW_PERMISSIONS"] == "1" {
            openPermissions()
        } else if firstRun && !isTestEnv && !PermissionsController.hasFullDiskAccess() {
            openPermissions()
        } else if !background {
            open()
        }
        if isTestEnv, let snapDir = ProcessInfo.processInfo.environment["LANDLINE_SNAPSHOT_DIR"], !snapDir.isEmpty {
            DispatchQueue.main.asyncAfter(deadline: .now() + 2.5) { [weak self] in
                self?.captureTestSnapshots(to: snapDir)
            }
        }
    }

    func applicationShouldHandleReopen(_ sender: NSApplication, hasVisibleWindows flag: Bool) -> Bool {
        open()
        return true
    }

    func application(_ application: NSApplication, open urls: [URL]) {
        for url in urls {
            guard url.scheme?.lowercased() == "landline" else { continue }
            let comps = URLComponents(url: url, resolvingAgainstBaseURL: false)
            let cmd = (comps?.host ?? url.path.trimmingCharacters(in: CharacterSet(charactersIn: "/"))).lowercased()
            let items = comps?.queryItems ?? []
            let param: (String) -> String = { name in
                items.first { $0.name == name }?.value?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
            }
            switch cmd {
            case "permissions":
                openPermissions()
            case "thread":
                let harness = param("harness").lowercased()
                let threadID = param("thread_id").isEmpty ? param("id") : param("thread_id")
                if harness == "codex", !threadID.isEmpty,
                   let safe = threadID.addingPercentEncoding(withAllowedCharacters: .urlPathAllowed),
                   let target = URL(string: "codex://threads/\(safe)?hostId=local") {
                    NSWorkspace.shared.open(target)
                } else if harness.hasPrefix("claude"), !threadID.isEmpty,
                          let safe = threadID.addingPercentEncoding(withAllowedCharacters: .urlQueryAllowed),
                          let target = URL(string: "claude://code/continue?session=\(safe)") {
                    NSWorkspace.shared.open(target)
                } else if harness.hasPrefix("antigravity") || harness == "agy" {
                    if let agyURL = URL(string: "antigravity://open") {
                        NSWorkspace.shared.open(agyURL)
                    }
                } else {
                    open()
                }
            default:
                open()
            }
        }
    }

    private func captureTestSnapshots(to dir: String) {
        if let v = perms?.window?.contentView, let rep = v.bitmapImageRepForCachingDisplay(in: v.bounds) {
            v.cacheDisplay(in: v.bounds, to: rep)
            if let png = rep.representation(using: .png, properties: [:]) {
                try? png.write(to: URL(fileURLWithPath: dir + "/landline-permissions.png"))
            }
        }
        if let w = web {
            w.takeSnapshot(with: nil) { img, _ in
                if let tiff = img?.tiffRepresentation, let rep = NSBitmapImageRep(data: tiff),
                   let png = rep.representation(using: .png, properties: [:]) {
                    try? png.write(to: URL(fileURLWithPath: dir + "/landline-main.png"))
                }
            }
        }
    }

    @discardableResult func run(_ args: [String], wait: Bool = true) -> Int32 {
        let p = Process()
        p.executableURL = URL(fileURLWithPath: cli)
        p.arguments = args
        p.standardOutput = FileHandle.nullDevice
        p.standardError = FileHandle.nullDevice
        do { try p.run() } catch { return -1 }
        if wait { p.waitUntilExit(); return p.terminationStatus }
        return 0
    }

    /// Runs the CLI and captures both stdout and stderr.
    func runCaptured(_ args: [String]) -> (Int32, String) {
        let p = Process()
        let pipe = Pipe()
        p.executableURL = URL(fileURLWithPath: cli)
        p.arguments = args
        p.standardOutput = pipe
        p.standardError = pipe
        do { try p.run() } catch { return (-1, error.localizedDescription) }
        let data = pipe.fileHandleForReading.readDataToEndOfFile()
        p.waitUntilExit()
        let text = String(data: data, encoding: .utf8)?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
        return (p.terminationStatus, text)
    }

    func ensureDaemon() {
        let startBlock = {
            if self.isStartingDaemon { return }
            self.isStartingDaemon = true
            // `landline open --no-browser` starts the daemon if needed and exits.
            DispatchQueue.global().async {
                self.run(["open", "--no-browser"])
                DispatchQueue.main.async {
                    self.isStartingDaemon = false
                }
            }
        }
        if Thread.isMainThread {
            startBlock()
        } else {
            DispatchQueue.main.async(execute: startBlock)
        }
    }

    func poll() {
        guard let url = URL(string: "http://\(addr)/healthz") else { return }
        var req = URLRequest(url: url); req.timeoutInterval = 2
        URLSession.shared.dataTask(with: req) { data, resp, _ in
            let up = (resp as? HTTPURLResponse)?.statusCode == 200
            let info = data.flatMap { try? JSONSerialization.jsonObject(with: $0) as? [String: Any] }
            DispatchQueue.main.async {
                self.paused = (info?["paused"] as? Bool) ?? false
                self.item.button?.title = !up ? "○ Landline" : (self.paused ? "◐ Landline" : "● Landline")
                self.item.button?.toolTip = !up ? "Line down. Choose Open Landline to start it." : (self.paused ? "Paused: outside access and sends are off" : "Line up")
                self.pauseItem.title = self.paused ? "Resume Outside Access and Sends" : "Pause Outside Access and Sends"
                if up { self.downCount = 0 } else {
                    self.downCount += 1 // try again after 1, 2, 4, 8 ... polls, at most once in about 5 minutes
                    if self.downCount & (self.downCount - 1) == 0 || self.downCount % 64 == 0 { self.ensureDaemon() }
                }
            }
        }.resume()
    }

    /// Runs the CLI and returns its standard output.
    func output(_ args: [String]) -> String {
        let p = Process(); let pipe = Pipe()
        p.executableURL = URL(fileURLWithPath: cli); p.arguments = args
        p.standardOutput = pipe; p.standardError = FileHandle.nullDevice
        do { try p.run() } catch { return "" }
        let data = pipe.fileHandleForReading.readDataToEndOfFile(); p.waitUntilExit()
        return String(data: data, encoding: .utf8)?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
    }

    private func ensurePermsController() -> PermissionsController {
        if let p = perms { return p }
        let p = PermissionsController(daemon: daemon, isTestEnv: isTestEnv) { [weak self] in
            self?.open()
        }
        perms = p
        return p
    }

    @objc func openPermissions() {
        ensurePermsController().show()
    }

    @objc func checkForUpdates() {
        DispatchQueue.global().async {
            let (code, json) = self.daemon.request(method: "POST", path: "/v1/update/check", body: [:], timeout: 20)
            DispatchQueue.main.async {
                NSApp.activate(ignoringOtherApps: true)
                let alert = NSAlert()
                alert.messageText = "Landline Updates"
                guard code == 200, let st = json?["status"] as? [String: Any] else {
                    let msg = (json?["error"] as? String) ?? "Could not reach the update server."
                    alert.informativeText = msg
                    alert.alertStyle = .warning
                    alert.addButton(withTitle: "OK")
                    alert.runModal()
                    return
                }
                let avail = (st["update_available"] as? Bool) ?? false
                let curVer = (st["current_version"] as? String) ?? ""
                let curCommit = (st["current_commit"] as? String) ?? ""
                let latest = st["latest"] as? [String: Any]
                let newVer = (latest?["version"] as? String) ?? curVer
                let newCommit = String(((latest?["commit"] as? String) ?? "").prefix(7))
                if avail {
                    alert.informativeText = "Landline v\(newVer) (\(newCommit)) is ready. Installed: v\(curVer) (\(String(curCommit.prefix(7))))."
                    alert.alertStyle = .informational
                    alert.addButton(withTitle: "Install & Restart")
                    alert.addButton(withTitle: "Later")
                    if alert.runModal() == .alertFirstButtonReturn {
                        DispatchQueue.global().async {
                            let (icode, ijson) = self.daemon.request(method: "POST", path: "/v1/update/install", body: [:], timeout: 120)
                            if icode != 200 {
                                DispatchQueue.main.async {
                                    let errAlert = NSAlert()
                                    errAlert.messageText = "Update Failed"
                                    errAlert.informativeText = (ijson?["error"] as? String) ?? "Could not install the update."
                                    errAlert.alertStyle = .warning
                                    errAlert.addButton(withTitle: "OK")
                                    errAlert.runModal()
                                }
                            }
                        }
                    }
                } else {
                    let reason = (st["update_reason"] as? String) ?? "up to date"
                    alert.informativeText = "Landline v\(curVer) (\(String(curCommit.prefix(7)))) is \(reason)."
                    alert.alertStyle = .informational
                    alert.addButton(withTitle: "OK")
                    alert.runModal()
                }
            }
        }
    }

    private func isLandlineURL(_ url: URL?) -> Bool {
        guard let u = url,
              let scheme = u.scheme?.lowercased(), scheme == "http" || scheme == "https",
              let host = u.host?.lowercased(), host == "127.0.0.1" || host == "localhost" else {
            return false
        }
        if let port = expectedPort, let uPort = u.port, uPort != port {
            return false
        }
        return true
    }

    @objc func open() {
        let createdWindow = (window == nil)
        if createdWindow {
            let w = NSWindow(contentRect: NSRect(x: 0, y: 0, width: 1100, height: 780), styleMask: [.titled, .closable, .miniaturizable, .resizable], backing: .buffered, defer: false)
            w.title = "Landline"
            w.isReleasedWhenClosed = false
            w.center()
            let cfg = WKWebViewConfiguration()
            cfg.userContentController.add(self, name: "landline")
            let v = WKWebView(frame: w.contentView!.bounds, configuration: cfg)
            v.autoresizingMask = [.width, .height]
            v.navigationDelegate = self
            v.uiDelegate = self
            w.contentView?.addSubview(v)
            window = w; web = v; webLoaded = false
        }
        NSApp.activate(ignoringOtherApps: true)
        window?.makeKeyAndOrderFront(nil)

        // If the dashboard is already loaded (or loading) on Landline's URL, just focus it without reloading.
        if !createdWindow, let w = web, isLandlineURL(w.url), webLoaded || w.isLoading {
            return
        }

        // `launch-code` starts the service when needed, waits until it answers, and prints a one-time code.
        // The key is read only after the service is up, so the very first launch works too.
        DispatchQueue.global().async {
            var code = ""
            for _ in 0..<5 where code.isEmpty { code = self.output(["launch-code"]); if code.isEmpty { Thread.sleep(forTimeInterval: 0.6) } }
            DispatchQueue.main.async {
                let target = code.isEmpty ? "http://\(self.addr)/?app=1" : "http://\(self.addr)/?app=1#launch=\(code)"
                if let url = URL(string: target) {
                    self.web?.load(URLRequest(url: url, cachePolicy: .reloadIgnoringLocalCacheData, timeoutInterval: 15))
                }
            }
        }
    }

    // Dashboard buttons can call `window.webkit.messageHandlers.landline.postMessage(...)`.
    func userContentController(_ userContentController: WKUserContentController, didReceive message: WKScriptMessage) {
        guard message.frameInfo.isMainFrame else { return }
        let originHost = message.frameInfo.securityOrigin.host.lowercased()
        guard originHost == "127.0.0.1" || originHost == "localhost" else { return }
        guard let s = message.body as? String else { return }
        DispatchQueue.main.async {
            switch s {
            case "permissions":
                self.openPermissions()
            case "request-contacts":
                self.ensurePermsController().requestContacts()
            case "request-automation":
                self.ensurePermsController().requestAutomation()
            case "request-accessibility":
                self.ensurePermsController().requestAccessibility()
            case "request-screen-recording":
                self.ensurePermsController().requestScreenRecording()
            default:
                break
            }
        }
    }

    func webView(_ webView: WKWebView, didFinish navigation: WKNavigation!) {
        webLoaded = isLandlineURL(webView.url)
        if isTestEnv, let snapDir = ProcessInfo.processInfo.environment["LANDLINE_SNAPSHOT_DIR"], !snapDir.isEmpty {
            DispatchQueue.main.asyncAfter(deadline: .now() + 1.0) { [weak self] in
                self?.captureTestSnapshots(to: snapDir)
            }
        }
    }

    func webView(_ webView: WKWebView, didFail navigation: WKNavigation!, withError error: Error) {
        webLoaded = false
    }

    func webView(_ webView: WKWebView, didFailProvisionalNavigation navigation: WKNavigation!, withError error: Error) {
        webLoaded = false
    }

    // WKUIDelegate: native panels for JS confirm()/alert() and external browser opening for target="_blank".
    func webView(_ webView: WKWebView, runJavaScriptConfirmPanelWithMessage message: String, initiatedByFrame frame: WKFrameInfo, completionHandler: @escaping (Bool) -> Void) {
        let alert = NSAlert()
        alert.messageText = "Landline"
        alert.informativeText = message
        alert.alertStyle = .warning
        alert.addButton(withTitle: "OK")
        alert.addButton(withTitle: "Cancel")
        completionHandler(alert.runModal() == .alertFirstButtonReturn)
    }

    func webView(_ webView: WKWebView, runJavaScriptAlertPanelWithMessage message: String, initiatedByFrame frame: WKFrameInfo, completionHandler: @escaping () -> Void) {
        let alert = NSAlert()
        alert.messageText = "Landline"
        alert.informativeText = message
        alert.alertStyle = .informational
        alert.addButton(withTitle: "OK")
        alert.runModal()
        completionHandler()
    }

    func webView(_ webView: WKWebView, createWebViewWith configuration: WKWebViewConfiguration, for navigationAction: WKNavigationAction, windowFeatures: WKWindowFeatures) -> WKWebView? {
        if let url = navigationAction.request.url, let scheme = url.scheme?.lowercased(), scheme == "http" || scheme == "https" {
            NSWorkspace.shared.open(url)
        }
        return nil
    }

    // Only loopback http/https loads in this window; external http/https links open in the default browser; all other schemes are blocked.
    func webView(_ webView: WKWebView, decidePolicyFor action: WKNavigationAction, decisionHandler: @escaping (WKNavigationActionPolicy) -> Void) {
        guard let u = action.request.url, let scheme = u.scheme?.lowercased() else {
            decisionHandler(.cancel)
            return
        }
        if scheme == "landline", u.host?.lowercased() == "permissions" {
            let srcHost = action.sourceFrame.securityOrigin.host.lowercased()
            if action.sourceFrame.isMainFrame && (srcHost == "127.0.0.1" || srcHost == "localhost" || srcHost.isEmpty) {
                DispatchQueue.main.async { self.openPermissions() }
            }
            decisionHandler(.cancel)
            return
        }
        guard scheme == "http" || scheme == "https", let h = u.host?.lowercased(), !h.isEmpty else {
            decisionHandler(.cancel)
            return
        }
        if h == "127.0.0.1" || h == "localhost" {
            decisionHandler(.allow)
            return
        }
        NSWorkspace.shared.open(u)
        decisionHandler(.cancel)
    }

    @objc func test() {
        DispatchQueue.global().async {
            let (status, out) = self.runCaptured([
                "events", "publish",
                "--source", "landline",
                "--kind", "self_test",
                "--bucket", "people",
                "--subject", "Landline test",
                "--text", "Menu-bar test event."
            ])
            if status != 0 {
                DispatchQueue.main.async {
                    let alert = NSAlert()
                    alert.messageText = "Test event failed"
                    alert.informativeText = out.isEmpty ? "Landline exited with status \(status). Check that the Landline daemon is running." : out
                    alert.alertStyle = .warning
                    alert.addButton(withTitle: "OK")
                    NSApp.activate(ignoringOtherApps: true)
                    alert.runModal()
                }
            }
        }
    }

    @objc func togglePause() { let cmd = paused ? "resume" : "pause"; DispatchQueue.global().async { self.run([cmd]); DispatchQueue.main.async { self.poll() } } }
    @objc func quit() { NSApp.terminate(nil) }
}

let app = NSApplication.shared
let delegate = AppDelegate()
app.delegate = delegate
app.run()
