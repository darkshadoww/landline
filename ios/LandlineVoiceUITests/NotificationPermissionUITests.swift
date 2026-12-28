import XCTest

final class NotificationPermissionUITests: XCTestCase {
    override func setUpWithError() throws {
        continueAfterFailure = false
    }

    func testNotificationPermissionPromptAppearsOnHomeLaunch() throws {
        let springboard = XCUIApplication(bundleIdentifier: "com.apple.springboard")
        let app = XCUIApplication(bundleIdentifier: "app.landline.voice")
        app.launch()

        // Native iOS system dialog should pop automatically when paired and notifications are not yet determined.
        let allowBtn = springboard.buttons["Allow"].firstMatch
        let promptAppeared = allowBtn.waitForExistence(timeout: 8)
        let shot = XCUIScreen.main.screenshot()
        try? shot.pngRepresentation.write(to: URL(fileURLWithPath: "/tmp/landline_notification_prompt.png"))
        XCTAssertTrue(promptAppeared, "Expected native iOS notification permission dialog ('Allow' button) on Home launch")
        allowBtn.tap()

        // Verify Settings -> App notifications reflects granted ("On") state.
        let settingsBtn = app.buttons.matching(NSPredicate(format: "label BEGINSWITH 'Settings'")).firstMatch
        XCTAssertTrue(settingsBtn.waitForExistence(timeout: 6), "Settings button not found on Home")
        settingsBtn.tap()

        let notifRow = app.buttons["settingsNotificationsButton"].firstMatch
        XCTAssertTrue(notifRow.waitForExistence(timeout: 6), "App notifications row not found in Settings")
        let onText = notifRow.staticTexts["On"].firstMatch
        XCTAssertTrue(onText.waitForExistence(timeout: 5), "Expected App notifications status to be 'On' after granting permission")
    }
}
