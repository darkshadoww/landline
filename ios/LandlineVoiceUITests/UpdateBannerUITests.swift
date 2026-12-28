import XCTest

final class UpdateBannerUITests: XCTestCase {
    override func setUpWithError() throws {
        continueAfterFailure = false
    }

    func testHomeShowsProminentNonBlockingUpdateBannerAndDismissesCleanly() throws {
        let app = XCUIApplication(bundleIdentifier: "app.landline.voice")
        app.launch()

        // The mock server advertises a newer build (999) so the Home update banner must appear.
        let updateBtn = app.buttons["homeUpdateButton"]
        XCTAssertTrue(updateBtn.waitForExistence(timeout: 8), "Expected prominent Home update banner button when newer TestFlight build exists")
        XCTAssertTrue(app.staticTexts.matching(NSPredicate(format: "label CONTAINS[c] 'Update available'")).firstMatch.exists)

        // Banner is non-blocking: dismiss hides it for this build while Home stays usable.
        let dismissBtn = app.buttons["homeUpdateDismissButton"]
        XCTAssertTrue(dismissBtn.waitForExistence(timeout: 5), "Expected dismiss button on Home update banner")
        dismissBtn.tap()

        XCTAssertFalse(updateBtn.waitForExistence(timeout: 2), "Expected Home update banner to disappear after dismiss")
        let inboxPill = app.buttons.matching(NSPredicate(format: "label CONTAINS[c] 'Landline inbox'")).firstMatch
        XCTAssertTrue(inboxPill.exists, "Expected Home screen to remain interactive after dismissing banner")
    }
}
