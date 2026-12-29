import AppKit
import SwiftUI
import Testing
@testable import SwitchboardKit
@testable import SwitchboardUI

// Intent (finding "mac-after-pictures"): draw each Mac view from fixture data at laptop size and at the
// supported minimum. Pictures are written only when SWITCHBOARD_SHOTS names a folder; the test also proves
// each view draws something other than a blank window.

@MainActor @Suite(.serialized) struct PictureTests {
    func render<V: View>(_ view: V, size: CGSize, name: String) throws -> Int {
        _ = NSApplication.shared
        let host = NSHostingView(rootView: view.frame(width: size.width, height: size.height).background(Color(nsColor: .windowBackgroundColor)))
        let window = NSWindow(contentRect: NSRect(origin: .zero, size: size), styleMask: [.titled], backing: .buffered, defer: false)
        window.appearance = NSAppearance(named: .aqua)
        window.contentView = host
        window.orderFrontRegardless()
        host.frame = NSRect(origin: .zero, size: size)
        host.layoutSubtreeIfNeeded()
        RunLoop.current.run(until: Date().addingTimeInterval(0.5)) // lets SwiftUI lay out lazy columns
        host.layoutSubtreeIfNeeded()
        let rep = try #require(host.bitmapImageRepForCachingDisplay(in: host.bounds))
        host.cacheDisplay(in: host.bounds, to: rep)
        // Count distinct pixel values on a coarse grid: a blank window has one.
        var seen = Set<UInt32>()
        for x in stride(from: 0, to: rep.pixelsWide, by: 7) { for y in stride(from: 0, to: rep.pixelsHigh, by: 7) {
            if let c = rep.colorAt(x: x, y: y)?.usingColorSpace(.sRGB) {
                seen.insert(UInt32(c.redComponent * 255) << 16 | UInt32(c.greenComponent * 255) << 8 | UInt32(c.blueComponent * 255))
            }
        } }
        if let dir = ProcessInfo.processInfo.environment["SWITCHBOARD_SHOTS"], let png = rep.representation(using: .png, properties: [:]) {
            try FileManager.default.createDirectory(atPath: dir, withIntermediateDirectories: true)
            try png.write(to: URL(fileURLWithPath: dir).appendingPathComponent("\(name).png"))
        }
        return seen.count
    }

    func models(failing: Bool = false) async throws -> (InboxModel, AccountsModel) {
        let cs = try decode(ConversationList.self, "conversations").conversations
        let ms = try decode(MessageList.self, "messages").messages
        let found = try decode(SearchResponse.self, "search").results
        let acct = try decode(AccountList.self, "accounts").accounts
        var s = FakeService(convs: { _ in if failing { throw HubError.unreachable("the hub did not answer") }; return cs },
                            found: { _ in found }, msgs: { _ in ms }, accountList: acct)
        for k in ["list:all", "open:\(cs[0].id)", "search:quokka"] { await s.gate.release(k) }
        s.syncFailure = nil
        let inbox = InboxModel(service: s), accounts = AccountsModel(service: s)
        await inbox.refresh()
        await accounts.refresh()
        if !failing { await inbox.open(cs[0].id) }
        return (inbox, accounts)
    }

    nonisolated static let sizes: [(String, CGSize)] = [("laptop", CGSize(width: 1100, height: 700)), ("minimum", CGSize(width: 820, height: 520))]

    @Test(arguments: sizes) func pairing(_ s: (String, CGSize)) throws {
        let session = Session(store: MemoryCredentialStore())
        #expect(try render(PairingView(session: session), size: s.1, name: "pairing-\(s.0)") > 5)
    }

    @Test(arguments: sizes) func inboxAndThread(_ s: (String, CGSize)) async throws {
        let (inbox, accounts) = try await models()
        let session = Session(store: MemoryCredentialStore())
        #expect(try render(MainView(session: session, inbox: inbox, accounts: accounts, selection: inbox.openConversation), size: s.1, name: "inbox-thread-\(s.0)") > 5)
    }

    @Test(arguments: sizes) func search(_ s: (String, CGSize)) async throws {
        let (inbox, accounts) = try await models()
        inbox.query = "quokka"
        await inbox.runSearch()
        let session = Session(store: MemoryCredentialStore())
        #expect(try render(MainView(session: session, inbox: inbox, accounts: accounts), size: s.1, name: "search-\(s.0)") > 5)
    }

    @Test(arguments: sizes) func error(_ s: (String, CGSize)) async throws {
        let (inbox, accounts) = try await models(failing: true)
        let session = Session(store: MemoryCredentialStore())
        #expect(try render(MainView(session: session, inbox: inbox, accounts: accounts), size: s.1, name: "error-\(s.0)") > 5)
    }

    @Test(arguments: sizes) func accounts(_ s: (String, CGSize)) async throws {
        let (_, accounts) = try await models()
        #expect(try render(AccountsView(model: accounts, onChanged: {}), size: s.1, name: "accounts-\(s.0)") > 5)
    }
}
