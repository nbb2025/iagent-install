import XCTest

final class SafariTap: XCTestCase {
    @MainActor func testSendWithSoftwareKeyboard() {
        continueAfterFailure = false
        let safari = XCUIApplication(bundleIdentifier: "com.apple.mobilesafari")
        safari.activate()
        let input = safari.webViews.textViews["给 iAgent 发消息"].firstMatch
        XCTAssertTrue(input.waitForExistence(timeout: 15), "The Coding composer should be accessible in Safari")
        input.tap()
        input.typeText("APPROVAL_FIXTURE SAFARI")
        let send = safari.webViews.buttons["发送"].firstMatch
        let keyboard = safari.keyboards.firstMatch
        XCTAssertTrue(keyboard.exists && keyboard.frame.height > 120, "Software keyboard must be on screen")
        let deadline = Date(timeIntervalSinceNow: 6)
        var previous = CGRect.null
        var stableSince = Date()
        while Date() < deadline {
            let frame = send.frame.integral
            if frame != previous { previous = frame; stableSince = Date() }
            if Date().timeIntervalSince(stableSince) >= 0.6 { break }
            RunLoop.current.run(until: Date(timeIntervalSinceNow: 0.1))
        }
        XCTAssertGreaterThanOrEqual(Date().timeIntervalSince(stableSince), 0.6)
        XCTAssertTrue(send.isHittable)
        let screenshot = XCTAttachment(screenshot: safari.screenshot())
        screenshot.name = "Software keyboard before send"
        screenshot.lifetime = .keepAlways
        add(screenshot)
        send.tap()
        XCTAssertTrue(safari.webViews.buttons["允许执行"].firstMatch.waitForExistence(timeout: 20))
    }

    @MainActor func testApproveFromSafari() {
        continueAfterFailure = false
        let safari = XCUIApplication(bundleIdentifier: "com.apple.mobilesafari")
        safari.activate()
        let approval = safari.webViews.buttons["允许执行"].firstMatch
        XCTAssertTrue(approval.waitForExistence(timeout: 30))
        XCTAssertTrue(approval.isHittable)
        approval.tap()
        expectation(for: NSPredicate(format: "exists == false"), evaluatedWith: approval)
        waitForExpectations(timeout: 12)
    }
}
