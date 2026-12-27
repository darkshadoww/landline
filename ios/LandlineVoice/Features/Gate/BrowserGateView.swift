import SwiftUI
import UIKit

/// Focused remote verification screen for CAPTCHAs, 2FA/PIN prompts, and macOS Passkey sheets.
/// Authenticated with this paired iPhone's Bearer token; auto-closes on Solved, Done, or TTL expiry.
struct BrowserGateView: View {
    @Environment(\.dismiss) private var dismiss

    let session: PairedSession
    let sessionID: String

    @State private var stream: BrowserGateStream?
    @State private var frame: UIImage?
    @State private var title: String = "Verification"
    @State private var isLive = false
    @State private var sheetActive = false
    @State private var sheetLabel = "Passkey"
    @State private var expiresAt: Date?
    @State private var remainingText: String = ""
    @State private var solved = false
    @State private var closedReason: String?
    @State private var errorMessage: String?

    // Interaction state
    @State private var mode: PointerMode = .direct
    @State private var viewMode: String = "fit"
    @State private var cursorNorm = CGPoint(x: 0.5, y: 0.5)
    @State private var cursorVisible = false
    @State private var pointerDown = false
    @State private var lastDragSentAt: TimeInterval = 0

    // Trackpad state
    @State private var tpLastPoint: CGPoint?
    @State private var tpMoved: CGFloat = 0
    @State private var tpHolding = false

    // Keyboard state (supports true iOS .numberPad + .oneTimeCode vs .default)
    @State private var showKeyboard = false
    @State private var numericPad = true
    @State private var userPickedPad = false
    @State private var textBuffer = ""
    @State private var kbdFocusToken = 0

    enum PointerMode { case direct, trackpad }

    private let timer = Timer.publish(every: 1, on: .main, in: .common).autoconnect()

    var body: some View {
        VStack(spacing: 0) {
            topBar
            stageArea
            if mode == .trackpad {
                trackpadStrip
            }
            if showKeyboard {
                keyboardBar
            }
            bottomToolbar
        }
        .background(Color(red: 0.05, green: 0.06, blue: 0.08).ignoresSafeArea())
        .toolbar(.hidden, for: .navigationBar)
        .onAppear { startStream() }
        .onDisappear {
            stream?.disconnect()
            stream = nil
        }
        .onReceive(timer) { now in
            updateCountdown(now: now)
        }
    }

    // MARK: Top Bar

    private var topBar: some View {
        HStack(spacing: 8) {
            Button {
                dismiss()
            } label: {
                Image(systemName: "chevron.left")
                    .font(.system(size: 16, weight: .semibold))
                    .foregroundStyle(.white.opacity(0.85))
                    .frame(width: 34, height: 34)
            }
            .accessibilityLabel("Back")

            Circle()
                .fill(sheetActive ? Color.blue : (isLive ? Color.green : Color.orange))
                .frame(width: 8, height: 8)

            Text(title)
                .font(.system(size: 15, weight: .semibold))
                .foregroundStyle(.white)
                .lineLimit(1)

            if sheetActive {
                Text(sheetLabel)
                    .font(.system(size: 11, weight: .semibold))
                    .foregroundStyle(Color(red: 0.65, green: 0.82, blue: 1.0))
                    .padding(.horizontal, 8)
                    .padding(.vertical, 3)
                    .background(Capsule().fill(Color.blue.opacity(0.22)))
            }

            Spacer(minLength: 4)

            if !remainingText.isEmpty && closedReason == nil {
                Text(remainingText)
                    .font(.system(size: 12, weight: .medium, design: .monospaced))
                    .foregroundStyle(.white.opacity(0.6))
            }

            Button {
                markDone()
            } label: {
                Text("Done")
                    .font(.system(size: 13, weight: .semibold))
                    .foregroundStyle(Color(red: 0.03, green: 0.14, blue: 0.06))
                    .padding(.horizontal, 13)
                    .padding(.vertical, 7)
                    .background(Capsule().fill(Color.green))
            }
            .accessibilityLabel("Done")
        }
        .padding(.horizontal, 10)
        .frame(height: 50)
        .background(Color(red: 0.08, green: 0.10, blue: 0.14))
    }

    // MARK: Focused Stage

    private var stageArea: some View {
        GeometryReader { geo in
            ZStack {
                if let closedReason {
                    closedCard(reason: closedReason)
                } else if let errorMessage, frame == nil {
                    errorCard(message: errorMessage)
                } else if let image = frame {
                    let fitted = fittedSize(imageSize: image.size, in: CGSize(width: geo.size.width - 20, height: geo.size.height - 20))
                    ZStack(alignment: .topLeading) {
                        Image(uiImage: image)
                            .resizable()
                            .interpolation(.high)
                            .frame(width: fitted.width, height: fitted.height)

                        if cursorVisible {
                            Circle()
                                .strokeBorder(pointerDown || tpHolding ? Color.green : Color.blue, lineWidth: 2)
                                .background(Circle().fill((pointerDown || tpHolding ? Color.green : Color.blue).opacity(0.24)))
                                .frame(width: 24, height: 24)
                                .position(x: cursorNorm.x * fitted.width, y: cursorNorm.y * fitted.height)
                                .allowsHitTesting(false)
                        }
                    }
                    .frame(width: fitted.width, height: fitted.height)
                    .clipShape(RoundedRectangle(cornerRadius: 14, style: .continuous))
                    .overlay(
                        RoundedRectangle(cornerRadius: 14, style: .continuous)
                            .strokeBorder(.white.opacity(0.10), lineWidth: 1)
                    )
                    .shadow(color: .black.opacity(0.55), radius: 22, y: 10)
                    .contentShape(Rectangle())
                    .gesture(
                        DragGesture(minimumDistance: 0, coordinateSpace: .local)
                            .onChanged { value in
                                handleDragChanged(value.location, size: fitted)
                            }
                            .onEnded { value in
                                handleDragEnded(value.location, size: fitted)
                            }
                    )
                } else {
                    VStack(spacing: 10) {
                        ProgressView()
                            .tint(.white.opacity(0.75))
                        Text("Connecting…")
                            .font(.system(size: 14, weight: .medium))
                            .foregroundStyle(.white.opacity(0.65))
                    }
                }

                if solved && closedReason == nil {
                    VStack {
                        Text("Verified ✓")
                            .font(.system(size: 13, weight: .bold))
                            .foregroundStyle(Color(red: 0.03, green: 0.14, blue: 0.06))
                            .padding(.horizontal, 16)
                            .padding(.vertical, 8)
                            .background(Capsule().fill(Color.green))
                            .padding(.top, 14)
                        Spacer()
                    }
                }
            }
            .frame(maxWidth: .infinity, maxHeight: .infinity)
        }
    }

    private func closedCard(reason: String) -> some View {
        VStack(spacing: 14) {
            Image(systemName: solved || reason == "user_done" || reason == "solved" ? "checkmark.circle.fill" : "lock.fill")
                .font(.system(size: 44))
                .foregroundStyle(solved || reason == "user_done" || reason == "solved" ? Color.green : Color.white.opacity(0.6))
            Text(solved || reason == "user_done" || reason == "solved" ? "Verification complete" : "Session closed")
                .font(.system(size: 18, weight: .semibold))
                .foregroundStyle(.white)
            Button("Close") { dismiss() }
                .font(.system(size: 14, weight: .semibold))
                .foregroundStyle(.white)
                .padding(.horizontal, 20)
                .padding(.vertical, 10)
                .background(Capsule().fill(Color.white.opacity(0.14)))
        }
    }

    private func errorCard(message: String) -> some View {
        VStack(spacing: 12) {
            Image(systemName: "exclamationmark.triangle.fill")
                .font(.system(size: 36))
                .foregroundStyle(Color.orange)
            Text(message)
                .font(.system(size: 14, weight: .medium))
                .foregroundStyle(.white.opacity(0.85))
                .multilineTextAlignment(.center)
                .padding(.horizontal, 28)
            Button("Close") { dismiss() }
                .font(.system(size: 14, weight: .semibold))
                .foregroundStyle(.white)
                .padding(.horizontal, 20)
                .padding(.vertical, 9)
                .background(Capsule().fill(Color.white.opacity(0.14)))
        }
    }

    // MARK: Trackpad Strip

    private var trackpadStrip: some View {
        HStack(spacing: 8) {
            Text(tpHolding ? "Dragging…" : "Hold to Drag")
                .font(.system(size: 14, weight: .semibold))
                .foregroundStyle(tpHolding ? Color(red: 0.03, green: 0.14, blue: 0.06) : Color(red: 0.86, green: 0.92, blue: 1.0))
                .frame(maxWidth: .infinity)
                .frame(height: 44)
                .background(
                    RoundedRectangle(cornerRadius: 12, style: .continuous)
                        .fill(tpHolding ? Color.green : Color.blue.opacity(0.18))
                )
                .overlay(
                    RoundedRectangle(cornerRadius: 12, style: .continuous)
                        .strokeBorder(tpHolding ? Color.green : Color.blue.opacity(0.45), lineWidth: 1)
                )
                .gesture(
                    DragGesture(minimumDistance: 0)
                        .onChanged { _ in
                            if !tpHolding {
                                tpHolding = true
                                cursorVisible = true
                                stream?.send(["op": "down", "u": cursorNorm.x, "v": cursorNorm.y])
                            }
                        }
                        .onEnded { _ in
                            if tpHolding {
                                tpHolding = false
                                stream?.send(["op": "up", "u": cursorNorm.x, "v": cursorNorm.y])
                            }
                        }
                )

            Button {
                cursorVisible = true
                stream?.send(["op": "down", "u": cursorNorm.x, "v": cursorNorm.y])
                DispatchQueue.main.asyncAfter(deadline: .now() + 0.04) {
                    stream?.send(["op": "up", "u": cursorNorm.x, "v": cursorNorm.y])
                }
            } label: {
                Text("Click")
                    .font(.system(size: 14, weight: .semibold))
                    .foregroundStyle(.white)
                    .frame(width: 92, height: 44)
                    .background(RoundedRectangle(cornerRadius: 12, style: .continuous).fill(Color.white.opacity(0.12)))
            }
        }
        .padding(.horizontal, 12)
        .padding(.top, 6)
    }

    // MARK: Native iOS Keyboard Bar (with true .numberPad + .oneTimeCode)

    private var keyboardBar: some View {
        HStack(spacing: 6) {
            Button {
                userPickedPad = true
                numericPad.toggle()
                kbdFocusToken += 1
            } label: {
                Text(numericPad ? "123" : "ABC")
                    .font(.system(size: 13, weight: .semibold))
                    .foregroundStyle(numericPad ? Color(red: 0.62, green: 0.80, blue: 1.0) : .white)
                    .frame(width: 44, height: 40)
                    .background(RoundedRectangle(cornerRadius: 10, style: .continuous).fill(Color.white.opacity(0.10)))
            }
            .accessibilityLabel("Switch keypad")

            GateTextField(
                text: $textBuffer,
                numeric: numericPad,
                placeholder: numericPad ? "PIN / Code" : "Type text",
                focusToken: kbdFocusToken,
                onSubmit: sendBufferOrEnter
            )
            .frame(height: 40)

            Button {
                stream?.send(["op": "key", "name": "Backspace"])
            } label: {
                Text("⌫")
                    .font(.system(size: 15, weight: .semibold))
                    .foregroundStyle(.white)
                    .frame(width: 38, height: 40)
                    .background(RoundedRectangle(cornerRadius: 10, style: .continuous).fill(Color.white.opacity(0.10)))
            }

            Button {
                sendBufferOrEnter()
            } label: {
                Text("Send")
                    .font(.system(size: 13, weight: .semibold))
                    .foregroundStyle(.white)
                    .padding(.horizontal, 12)
                    .frame(height: 40)
                    .background(RoundedRectangle(cornerRadius: 10, style: .continuous).fill(Color.blue))
            }

            Button {
                if !textBuffer.isEmpty {
                    stream?.send(["op": "text", "value": textBuffer])
                    textBuffer = ""
                }
                stream?.send(["op": "key", "name": "Enter"])
            } label: {
                Text("↵")
                    .font(.system(size: 15, weight: .semibold))
                    .foregroundStyle(.white)
                    .frame(width: 38, height: 40)
                    .background(RoundedRectangle(cornerRadius: 10, style: .continuous).fill(Color.white.opacity(0.10)))
            }
        }
        .padding(.horizontal, 10)
        .padding(.vertical, 8)
        .background(Color(red: 0.08, green: 0.10, blue: 0.14))
    }

    // MARK: Bottom Toolbar

    private var bottomToolbar: some View {
        HStack(spacing: 8) {
            HStack(spacing: 2) {
                segButton("Direct", active: mode == .direct) {
                    mode = .direct
                    cursorVisible = false
                }
                segButton("Trackpad", active: mode == .trackpad) {
                    mode = .trackpad
                    cursorVisible = true
                }
            }
            .padding(2)
            .background(RoundedRectangle(cornerRadius: 10, style: .continuous).fill(Color.white.opacity(0.07)))

            HStack(spacing: 2) {
                segButton("Fit", active: viewMode == "fit") {
                    viewMode = "fit"
                    stream?.send(["op": "cropAdjust", "mode": "fit"])
                }
                segButton("Wide", active: viewMode == "wide") {
                    viewMode = "wide"
                    stream?.send(["op": "cropAdjust", "mode": "wide"])
                }
            }
            .padding(2)
            .background(RoundedRectangle(cornerRadius: 10, style: .continuous).fill(Color.white.opacity(0.07)))

            Spacer(minLength: 4)

            Button {
                showKeyboard.toggle()
                if showKeyboard { kbdFocusToken += 1 }
            } label: {
                Image(systemName: "keyboard")
                    .font(.system(size: 15, weight: .semibold))
                    .foregroundStyle(.white)
                    .frame(width: 38, height: 36)
                    .background(RoundedRectangle(cornerRadius: 9, style: .continuous).fill(showKeyboard ? Color.blue : Color.white.opacity(0.10)))
            }
            .accessibilityLabel("Keyboard")

            Button {
                viewMode = "fit"
                stream?.send(["op": "recenter"])
            } label: {
                Image(systemName: "arrow.clockwise")
                    .font(.system(size: 14, weight: .semibold))
                    .foregroundStyle(.white)
                    .frame(width: 38, height: 36)
                    .background(RoundedRectangle(cornerRadius: 9, style: .continuous).fill(Color.white.opacity(0.10)))
            }
            .accessibilityLabel("Recenter")
        }
        .padding(.horizontal, 10)
        .padding(.vertical, 8)
        .background(Color(red: 0.08, green: 0.10, blue: 0.14))
    }

    private func segButton(_ label: String, active: Bool, action: @escaping () -> Void) -> some View {
        Button(action: action) {
            Text(label)
                .font(.system(size: 13, weight: .semibold))
                .foregroundStyle(active ? .white : .white.opacity(0.55))
                .padding(.horizontal, 10)
                .frame(height: 32)
                .background(RoundedRectangle(cornerRadius: 8, style: .continuous).fill(active ? Color.white.opacity(0.16) : .clear))
        }
    }

    // MARK: Pointer & Stream Handling

    private func fittedSize(imageSize: CGSize, in bounds: CGSize) -> CGSize {
        guard imageSize.width > 0, imageSize.height > 0, bounds.width > 0, bounds.height > 0 else {
            return CGSize(width: max(1, bounds.width), height: max(1, bounds.height))
        }
        let scale = min(bounds.width / imageSize.width, bounds.height / imageSize.height)
        return CGSize(width: max(1, imageSize.width * scale), height: max(1, imageSize.height * scale))
    }

    private func norm(_ pt: CGPoint, in size: CGSize) -> CGPoint {
        CGPoint(
            x: max(0, min(1, pt.x / max(1, size.width))),
            y: max(0, min(1, pt.y / max(1, size.height)))
        )
    }

    private func handleDragChanged(_ loc: CGPoint, size: CGSize) {
        if mode == .direct {
            let p = norm(loc, in: size)
            cursorNorm = p
            cursorVisible = true
            if !pointerDown {
                pointerDown = true
                lastDragSentAt = CACurrentMediaTime()
                stream?.send(["op": "down", "u": p.x, "v": p.y])
            } else {
                let now = CACurrentMediaTime()
                if now - lastDragSentAt >= 0.016 {
                    lastDragSentAt = now
                    stream?.send(["op": "drag", "u": p.x, "v": p.y])
                }
            }
        } else {
            cursorVisible = true
            if let last = tpLastPoint {
                let dx = loc.x - last.x
                let dy = loc.y - last.y
                tpMoved += hypot(dx, dy)
                let gain: CGFloat = 0.85
                cursorNorm = CGPoint(
                    x: max(0, min(1, cursorNorm.x + (dx * gain) / max(1, size.width))),
                    y: max(0, min(1, cursorNorm.y + (dy * gain) / max(1, size.height)))
                )
                let now = CACurrentMediaTime()
                if now - lastDragSentAt >= 0.016 {
                    lastDragSentAt = now
                    stream?.send(["op": tpHolding ? "drag" : "move", "u": cursorNorm.x, "v": cursorNorm.y])
                }
            } else {
                tpMoved = 0
            }
            tpLastPoint = loc
        }
    }

    private func handleDragEnded(_ loc: CGPoint, size: CGSize) {
        if mode == .direct {
            let p = norm(loc, in: size)
            cursorNorm = p
            pointerDown = false
            stream?.send(["op": "up", "u": p.x, "v": p.y])
            DispatchQueue.main.asyncAfter(deadline: .now() + 0.22) {
                if !pointerDown && mode == .direct { cursorVisible = false }
            }
        } else {
            if tpMoved < 8 && !tpHolding {
                stream?.send(["op": "down", "u": cursorNorm.x, "v": cursorNorm.y])
                DispatchQueue.main.asyncAfter(deadline: .now() + 0.04) {
                    stream?.send(["op": "up", "u": cursorNorm.x, "v": cursorNorm.y])
                }
            }
            tpLastPoint = nil
        }
    }

    private func sendBufferOrEnter() {
        if !textBuffer.isEmpty {
            stream?.send(["op": "text", "value": textBuffer])
            textBuffer = ""
        } else {
            stream?.send(["op": "key", "name": "Enter"])
        }
    }

    private func markDone() {
        stream?.send(["op": "done"])
        Task {
            try? await session.client.doneBrowserGateSession(id: sessionID)
            await session.refresh()
        }
        closedReason = "user_done"
        Haptics.shared.routed()
    }

    private func updateCountdown(now: Date) {
        guard let exp = expiresAt else { return }
        let rem = max(0, Int(exp.timeIntervalSince(now)))
        remainingText = "\(rem / 60):" + String(format: "%02d", rem % 60)
        if rem == 0 && closedReason == nil {
            closedReason = "expired"
            stream?.disconnect()
        }
    }

    private func startStream() {
        let s = BrowserGateStream(
            baseURL: session.pairing.serverURL,
            token: session.pairing.token,
            sessionID: sessionID
        )
        s.onEvent = { event in
            switch event {
            case .connected:
                isLive = true
                errorMessage = nil
            case .frame(let img):
                frame = img
                isLive = true
            case .meta(let t, let kbd, let vm, let exp, let isSolved):
                title = t
                viewMode = vm
                expiresAt = exp
                if !userPickedPad {
                    numericPad = (kbd == "numeric")
                }
                if isSolved { solved = true }
                updateCountdown(now: Date())
            case .sheet(let active, let app):
                sheetActive = active
                if let app, !app.isEmpty, app != "Google Chrome" {
                    sheetLabel = app
                } else {
                    sheetLabel = "Passkey"
                }
            case .inputHint(let kbd, let autoOpen):
                if !userPickedPad {
                    numericPad = (kbd == "numeric")
                }
                if autoOpen && !showKeyboard {
                    showKeyboard = true
                    kbdFocusToken += 1
                }
            case .crop(let vm):
                viewMode = vm
            case .solved:
                solved = true
                Haptics.shared.routed()
            case .done:
                solved = true
                closedReason = "user_done"
                Task { await session.refresh() }
            case .closed(let reason):
                closedReason = reason
                isLive = false
                Task { await session.refresh() }
            case .error(let msg):
                errorMessage = msg
                isLive = false
            case .disconnected:
                isLive = false
            }
        }
        self.stream = s
        s.connect()
    }
}

/// Native UITextField wrapper so switching between `.numberPad` + `.oneTimeCode` and `.default`
/// swaps the iOS keyboard immediately without leaving the screen.
private struct GateTextField: UIViewRepresentable {
    @Binding var text: String
    var numeric: Bool
    var placeholder: String
    var focusToken: Int
    var onSubmit: () -> Void

    func makeCoordinator() -> Coordinator { Coordinator(self) }

    func makeUIView(context: Context) -> UITextField {
        let tf = UITextField()
        tf.delegate = context.coordinator
        tf.backgroundColor = UIColor(red: 0.05, green: 0.06, blue: 0.09, alpha: 1)
        tf.textColor = .white
        tf.tintColor = .systemBlue
        tf.font = .systemFont(ofSize: 16)
        tf.layer.cornerRadius = 10
        tf.layer.borderWidth = 1
        tf.layer.borderColor = UIColor.white.withAlphaComponent(0.14).cgColor
        tf.leftView = UIView(frame: CGRect(x: 0, y: 0, width: 10, height: 1))
        tf.leftViewMode = .always
        tf.autocapitalizationType = .none
        tf.autocorrectionType = .no
        tf.spellCheckingType = .no
        tf.returnKeyType = .send
        tf.addTarget(context.coordinator, action: #selector(Coordinator.changed(_:)), for: .editingChanged)
        applyMode(tf)
        return tf
    }

    func updateUIView(_ tf: UITextField, context: Context) {
        context.coordinator.parent = self
        if tf.text != text { tf.text = text }
        let wantType: UIKeyboardType = numeric ? .numberPad : .default
        let modeChanged = tf.keyboardType != wantType
        applyMode(tf)
        if modeChanged && tf.isFirstResponder {
            tf.reloadInputViews()
        }
        if context.coordinator.lastFocusToken != focusToken {
            context.coordinator.lastFocusToken = focusToken
            tf.becomeFirstResponder()
            if modeChanged { tf.reloadInputViews() }
        }
    }

    private func applyMode(_ tf: UITextField) {
        tf.keyboardType = numeric ? .numberPad : .default
        tf.textContentType = numeric ? .oneTimeCode : nil
        tf.attributedPlaceholder = NSAttributedString(
            string: placeholder,
            attributes: [.foregroundColor: UIColor.white.withAlphaComponent(0.42)]
        )
    }

    final class Coordinator: NSObject, UITextFieldDelegate {
        var parent: GateTextField
        var lastFocusToken: Int = -1

        init(_ parent: GateTextField) { self.parent = parent }

        @objc func changed(_ tf: UITextField) {
            parent.text = tf.text ?? ""
        }

        func textFieldShouldReturn(_ textField: UITextField) -> Bool {
            parent.onSubmit()
            return false
        }
    }
}
