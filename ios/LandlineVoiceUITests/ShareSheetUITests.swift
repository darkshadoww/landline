import XCTest

final class ShareSheetUITests: XCTestCase {
    override func setUpWithError() throws {
        continueAfterFailure = false
    }

    private func openLandlineFromSafariShare(_ safari: XCUIApplication, springboard: XCUIApplication) {
        let shareBtn = safari.buttons["ShareButton"].firstMatch
        let moreBtn = safari.buttons["MoreButton"].firstMatch
        let ellipsisBtn = safari.buttons["More"].firstMatch

        if shareBtn.waitForExistence(timeout: 2) && shareBtn.isHittable {
            shareBtn.tap()
        } else if moreBtn.waitForExistence(timeout: 2) && moreBtn.isHittable {
            moreBtn.tap()
            let sheetShare = safari.buttons["Share"].firstMatch
            XCTAssertTrue(sheetShare.waitForExistence(timeout: 4), "Could not find Share in More menu")
            sheetShare.tap()
        } else if ellipsisBtn.waitForExistence(timeout: 3) && ellipsisBtn.isHittable {
            ellipsisBtn.tap()
            let sheetShare = safari.buttons["Share"].firstMatch
            XCTAssertTrue(sheetShare.waitForExistence(timeout: 4), "Could not find Share in ellipsis menu")
            sheetShare.tap()
        } else {
            XCTFail("No Share or More button found in Safari")
        }

        sleep(2)
        var tappedLandline = false
        for host in [safari, springboard] {
            let landlineCell = host.cells.matching(NSPredicate(format: "label CONTAINS[c] 'Landline'")).firstMatch
            if landlineCell.waitForExistence(timeout: 3) {
                landlineCell.tap()
                tappedLandline = true
                break
            }
        }
        XCTAssertTrue(tappedLandline, "Could not find Landline in Share Sheet")
    }

    func testShareFromSafariHandsOffAndAutoStartsMic() throws {
        let safari = XCUIApplication(bundleIdentifier: "com.apple.mobilesafari")
        let springboard = XCUIApplication(bundleIdentifier: "com.apple.springboard")
        let landlineApp = XCUIApplication(bundleIdentifier: "app.landline.voice")

        safari.activate()
        openLandlineFromSafariShare(safari, springboard: springboard)

        // Check if system 'Open in "Landline"?' alert appears on first share
        var sawOpenAlert1 = false
        for host in [safari, springboard] {
            let openBtn = host.buttons["Open"].firstMatch
            if openBtn.waitForExistence(timeout: 3) {
                sawOpenAlert1 = true
                openBtn.tap()
                break
            }
        }

        let openedMainApp1 = landlineApp.wait(for: .runningForeground, timeout: 6)
        print("SHARE_TEST_PASS1 sawOpenAlert=\(sawOpenAlert1) openedMainApp=\(openedMainApp1)")
        XCTAssertTrue(openedMainApp1, "Landline main app did not open after share handoff!")

        // On a fresh Simulator install, accept the system Microphone permission alert if shown.
        let micAllow = springboard.buttons["Allow"].firstMatch
        if micAllow.waitForExistence(timeout: 2) {
            micAllow.tap()
        }

        // Verify shared URL card is displayed in ShareComposerView
        let linkVisible = landlineApp.staticTexts.matching(NSPredicate(format: "label CONTAINS[c] 'example.com'")).firstMatch
        XCTAssertTrue(linkVisible.waitForExistence(timeout: 5), "Shared example.com link not visible in Landline main app")

        // Verify mic auto-started recording/listening (never 'Mic unavailable')
        let micBtn = landlineApp.buttons["shareMicButton"].firstMatch
        XCTAssertTrue(micBtn.waitForExistence(timeout: 6), "shareMicButton not found in ShareComposerView!")
        let activeMic = landlineApp.buttons.matching(NSPredicate(format: "identifier == 'shareMicButton' AND (label == 'Listening' OR label == 'Recording')")).firstMatch
        XCTAssertTrue(activeMic.waitForExistence(timeout: 6), "Mic did NOT auto-start recording! micBtn.label=\(micBtn.label)")

        // Capture proof screenshot while mic is actively recording automatically
        let shot = XCUIScreen.main.screenshot()
        try? shot.pngRepresentation.write(to: URL(fileURLWithPath: "/tmp/landline_share_composer_auto_mic.png"))

        let unavailable = landlineApp.staticTexts.matching(NSPredicate(format: "label CONTAINS[c] 'Mic unavailable'")).firstMatch
        XCTAssertFalse(unavailable.exists, "Unexpected 'Mic unavailable' label shown")

        // Verify manual Type button stops mic and focuses text field
        let typeBtn = landlineApp.buttons.matching(NSPredicate(format: "label CONTAINS[c] 'Type'")).firstMatch
        XCTAssertTrue(typeBtn.waitForExistence(timeout: 3), "Type button not found")
        typeBtn.tap()

        let idleMic = landlineApp.buttons.matching(NSPredicate(format: "identifier == 'shareMicButton' AND label == 'Mic'")).firstMatch
        XCTAssertTrue(idleMic.waitForExistence(timeout: 4), "Mic did not stop when tapping Type; label=\(micBtn.label)")

        // Verify typing into the instructions field works
        let textField = landlineApp.textViews.firstMatch.exists ? landlineApp.textViews.firstMatch : landlineApp.textFields.firstMatch
        if textField.exists {
            textField.typeText("check this link")
        }

        // Verify tapping Mic restarts recording without 'Mic unavailable'
        idleMic.tap()
        XCTAssertTrue(activeMic.waitForExistence(timeout: 6), "Mic did not restart when tapping Mic button; label=\(micBtn.label)")
        XCTAssertFalse(unavailable.exists, "Unexpected 'Mic unavailable' after tapping Mic button")

        // Dismiss ShareComposerView via Cancel and test SECOND share to see if iOS skips 'Open in "Landline"?'
        let cancelBtn = landlineApp.buttons["Cancel"].firstMatch
        XCTAssertTrue(cancelBtn.waitForExistence(timeout: 3))
        cancelBtn.tap()
        sleep(1)

        safari.activate()
        sleep(1)
        openLandlineFromSafariShare(safari, springboard: springboard)

        var sawOpenAlert2 = false
        for host in [safari, springboard] {
            let openBtn = host.buttons["Open"].firstMatch
            if openBtn.waitForExistence(timeout: 2) {
                sawOpenAlert2 = true
                openBtn.tap()
                break
            }
        }
        let openedMainApp2 = landlineApp.wait(for: .runningForeground, timeout: 6)
        print("SHARE_TEST_PASS2 sawOpenAlert=\(sawOpenAlert2) openedMainApp=\(openedMainApp2)")
        XCTAssertTrue(openedMainApp2, "Landline main app did not open on second share!")
        XCTAssertTrue(activeMic.waitForExistence(timeout: 6), "Mic did NOT auto-start on second share!")
    }
}
