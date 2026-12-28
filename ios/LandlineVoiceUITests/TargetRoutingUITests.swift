import XCTest

final class TargetRoutingUITests: XCTestCase {
    override func setUpWithError() throws {
        continueAfterFailure = false
    }

    func testViewingThreadDoesNotHijackInboxAndOneShotThreadResetsToInbox() throws {
        let app = XCUIApplication(bundleIdentifier: "app.landline.voice")

        // 1. Open directly into a thread via deep link (simulating tapping an ntfy alert).
        app.launchArguments = ["-LLEntry", "landline://thread?harness=antigravity-app&thread_id=thread-old-123"]
        app.launch()

        // Confirm ThreadDetailView loaded the mock thread title.
        let threadTitle = app.staticTexts["Old Task Thread"].firstMatch
        XCTAssertTrue(threadTitle.waitForExistence(timeout: 8), "Expected ThreadDetailView to load Old Task Thread")

        // Go back to Home and verify the pill is STILL 'Landline inbox' (viewing a thread never hijacks target).
        let backBtn = app.navigationBars.buttons.element(boundBy: 0)
        XCTAssertTrue(backBtn.waitForExistence(timeout: 5), "Expected back button in ThreadDetailView")
        backBtn.tap()

        let inboxPill = app.buttons.matching(NSPredicate(format: "label CONTAINS[c] 'Landline inbox'")).firstMatch
        XCTAssertTrue(inboxPill.waitForExistence(timeout: 6), "Expected Home pill to stay on 'Landline inbox' after viewing a thread")

        // 2. Explicitly pick 'Old Task Thread' from the target picker for one prompt.
        inboxPill.tap()
        let threadOption = app.buttons.matching(NSPredicate(format: "label CONTAINS[c] 'Old Task Thread'")).firstMatch
        XCTAssertTrue(threadOption.waitForExistence(timeout: 6), "Expected 'Old Task Thread' in TargetPickerSheet")
        threadOption.tap()

        let selectedPill = app.buttons.matching(NSPredicate(format: "label CONTAINS[c] 'Old Task Thread'")).firstMatch
        XCTAssertTrue(selectedPill.waitForExistence(timeout: 5), "Expected Home pill to show 'Old Task Thread' after explicit pick")

        // 3. Send one typed prompt to 'Old Task Thread', then verify target automatically resets to 'Landline inbox'.
        let typeBtn = app.buttons.matching(NSPredicate(format: "label CONTAINS[c] 'Type'")).firstMatch
        XCTAssertTrue(typeBtn.waitForExistence(timeout: 5), "Expected Type button on Home")
        typeBtn.tap()

        let textField = app.textViews.firstMatch.exists ? app.textViews.firstMatch : app.textFields.firstMatch
        XCTAssertTrue(textField.waitForExistence(timeout: 5), "Expected text input in Type mode")
        textField.tap()
        textField.typeText("one-shot reply to old thread")

        let sendBtn = app.buttons.matching(NSPredicate(format: "label CONTAINS[c] 'Send' OR label CONTAINS[c] 'Route'")).firstMatch
        XCTAssertTrue(sendBtn.waitForExistence(timeout: 5), "Expected Send button in Type mode")
        sendBtn.tap()

        // After dispatch, Home pill must snap back to 'Landline inbox'.
        XCTAssertTrue(inboxPill.waitForExistence(timeout: 8), "Expected Home pill to auto-reset to 'Landline inbox' after one-shot thread dispatch")

        // 4. Verify external Listen action defaults to 'Landline inbox' even if another target was picked.
        app.terminate()
        app.launchArguments = ["-LLEntry", "landline://listen"]
        app.launch()
        XCTAssertTrue(inboxPill.waitForExistence(timeout: 8), "Expected Listen entry action to default target to 'Landline inbox'")

        // 5. Verify Share Sheet handoff defaults to 'Landline inbox'.
        app.terminate()
        app.launchArguments = ["-LLEntry", "landline://share?url=https%3A%2F%2Fexample.com"]
        app.launch()
        let shareInbox = app.buttons.matching(NSPredicate(format: "label CONTAINS[c] 'Landline inbox'")).firstMatch
        XCTAssertTrue(shareInbox.waitForExistence(timeout: 8), "Expected Share Sheet composer to default target to 'Landline inbox'")
    }
}
