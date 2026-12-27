import os
import SwiftUI
import UIKit

private let shareHandoffLog = Logger(subsystem: "app.landline.voice.share", category: "handoff")

@objc(ShareViewController)
final class ShareViewController: UIViewController {
    private let model = ShareSheetModel()
    private var didAppear = false
    private var didAttemptHandoff = false

    override func viewDidLoad() {
        super.viewDidLoad()

        model.onExtractionFinished = { [weak self] in
            self?.tryHandoffOrStartMic()
        }
        let items = (extensionContext?.inputItems as? [NSExtensionItem]) ?? []
        model.start(extensionItems: items)

        let root = ShareSheetView(
            model: model,
            onCancel: { [weak self] in
                self?.finish(cancelled: true)
            },
            onDone: { [weak self] in
                self?.finish(cancelled: false)
            },
            onOpenInApp: { [weak self] url in
                self?.openContainingApp(url: url, completeOnSuccess: true)
            }
        )
        let host = UIHostingController(rootView: root)
        host.view.translatesAutoresizingMaskIntoConstraints = false
        host.view.backgroundColor = .clear

        addChild(host)
        view.addSubview(host.view)
        NSLayoutConstraint.activate([
            host.view.leadingAnchor.constraint(equalTo: view.leadingAnchor),
            host.view.trailingAnchor.constraint(equalTo: view.trailingAnchor),
            host.view.topAnchor.constraint(equalTo: view.topAnchor),
            host.view.bottomAnchor.constraint(equalTo: view.bottomAnchor),
        ])
        host.didMove(toParent: self)
    }

    override func viewDidAppear(_ animated: Bool) {
        super.viewDidAppear(animated)
        didAppear = true
        tryHandoffOrStartMic()
    }

    private func tryHandoffOrStartMic() {
        guard didAppear, !model.isExtracting, !didAttemptHandoff else { return }
        didAttemptHandoff = true

        if let handoff = model.handoffURL {
            shareHandoffLog.info("attempting landline://share handoff to foreground app")
            openContainingApp(url: handoff, completeOnSuccess: true) { [weak self] opened in
                guard let self else { return }
                if !opened {
                    shareHandoffLog.warning("landline://share handoff returned false; falling back to in-extension mic")
                    self.model.startInExtensionMicIfNeeded()
                }
            }
            return
        }

        model.startInExtensionMicIfNeeded()
    }

    private func openContainingApp(url: URL, completeOnSuccess: Bool, completion: ((Bool) -> Void)? = nil) {
        var responder: UIResponder? = self
        while let current = responder {
            if let application = current as? UIApplication {
                application.open(url, options: [:]) { [weak self] success in
                    shareHandoffLog.info("UIApplication.open landline://share success=\(success)")
                    completion?(success)
                    if success && completeOnSuccess {
                        self?.finish(cancelled: false)
                    }
                }
                return
            }
            responder = current.next
        }
        shareHandoffLog.warning("UIApplication not found in ShareViewController responder chain")
        completion?(false)
    }

    private func finish(cancelled: Bool) {
        model.cleanup()
        if cancelled {
            let err = NSError(domain: "app.landline.voice.share", code: 0, userInfo: [NSLocalizedDescriptionKey: "Cancelled"])
            extensionContext?.cancelRequest(withError: err)
        } else {
            extensionContext?.completeRequest(returningItems: nil)
        }
    }
}
