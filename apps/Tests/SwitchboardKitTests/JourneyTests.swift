import Foundation
import Testing
@testable import SwitchboardKit
@testable import SwitchboardUI

// Intent (SCR-34 piece 1, finding "mac-account-workflow"): from the running Mac app's own models and client,
// pair with a real hub by QR picture, add a disposable IMAP mailbox, see its conversations and find a word.
// The hub and the IMAP server are cmd/testhub: loopback only, fixture mail, no real account or Keychain.
// This journey is required: a missing testhub is a failure, never a skip.

struct TestHub {
    struct Info: Decodable {
        let hubURL: String, pairingCode: String, pairingLink: String, pairingQrPng: String
        let imapAddr: String, imapUser: String, imapPassword: String
        enum CodingKeys: String, CodingKey {
            case hubURL = "hub_url", pairingCode = "pairing_code", pairingLink = "pairing_link", pairingQrPng = "pairing_qr_png"
            case imapAddr = "imap_addr", imapUser = "imap_user", imapPassword = "imap_password"
        }
    }
    let process = Process()
    let stdin = Pipe()
    let info: Info

    init() throws {
        guard let path = ProcessInfo.processInfo.environment["SWITCHBOARD_TESTHUB"], FileManager.default.isExecutableFile(atPath: path) else {
            throw Failure("SWITCHBOARD_TESTHUB must name the built testhub binary; apps/test.sh builds it")
        }
        let out = Pipe()
        process.executableURL = URL(fileURLWithPath: path)
        process.standardInput = stdin
        process.standardOutput = out
        try process.run()
        var line = Data()
        while let b = try out.fileHandleForReading.read(upToCount: 1), !b.isEmpty, b[0] != 10 { line.append(b) }
        info = try JSONDecoder().decode(Info.self, from: line)
    }

    /// Closing stdin is how testhub is told to stop.
    func stop() { try? stdin.fileHandleForWriting.close(); process.waitUntilExit() }
}

struct Failure: Error, CustomStringConvertible { let description: String; init(_ d: String) { description = d } }

@MainActor @Suite(.serialized) struct MacJourneyTests {
    @Test func pairByQrAddAMailboxFindAWordAndRevoke() async throws {
        let hub = try TestHub()
        defer { hub.stop() }
        let store = MemoryCredentialStore()
        let session = Session(store: store, deviceName: "Journey Mac")

        // The hub's own QR picture pairs the Mac.
        await session.pair(qrImage: try Data(contentsOf: URL(fileURLWithPath: hub.info.pairingQrPng)))
        #expect(session.pairingError == nil)
        let inbox = try #require(session.inbox)
        let accounts = try #require(session.accounts)
        #expect(store.load()?.hub.absoluteString == hub.info.hubURL)

        // A fresh hub has no mailbox and no mail.
        await accounts.refresh()
        await inbox.refresh()
        #expect(accounts.accounts.value.isEmpty)
        #expect(inbox.list.value.isEmpty)

        // A wrong password is reported on the form, not as an empty inbox.
        let bad = await accounts.add(name: "Disposable", server: hub.info.imapAddr, security: "none", user: hub.info.imapUser, password: "wrong")
        #expect(!bad)
        guard case .failed(let why) = accounts.adding.state else { throw Failure("wrong password was not reported") }
        #expect(why.contains("user name or password"))
        #expect(accounts.accounts.value.isEmpty)

        let ok = await accounts.add(name: "Disposable", server: hub.info.imapAddr, security: "none", user: hub.info.imapUser, password: hub.info.imapPassword)
        #expect(ok)
        #expect(accounts.accounts.value.first?.capabilities.readOnly == true)

        await inbox.refresh()
        #expect(inbox.list.value.count == 4)
        #expect(inbox.list.value.map(\.subject).contains("Lease renewal for Maple Street"))

        await inbox.open(try #require(inbox.list.value.first { $0.subject.hasPrefix("Lease") }).id)
        #expect(inbox.thread.value.count == 3)

        // A word only in a message body, then a word only in a subject.
        inbox.query = "quokka"
        await inbox.runSearch()
        #expect(inbox.search.value.count == 1)
        #expect(inbox.search.value[0].snippet.contains("[quokka]"))
        inbox.query = "renewal"
        await inbox.runSearch()
        #expect(inbox.search.value.map(\.conversation.subject) == ["Lease renewal for Maple Street"])

        // Revoking removes the device at the hub; the old token is then refused over HTTP.
        let saved = try #require(store.load())
        await session.revokeAndForget()
        #expect(session.inbox == nil)
        #expect(store.load() == nil)
        await #expect(throws: HubError.unauthorized) { try await HubClient(baseURL: saved.hub, token: saved.token).conversations() }
    }

    @Test func aPairingCodeCannotBeUsedTwice() async throws {
        let hub = try TestHub()
        defer { hub.stop() }
        let first = Session(store: MemoryCredentialStore(), deviceName: "One")
        await first.pair(hub: hub.info.pairingLink, code: "")
        #expect(first.inbox != nil)
        let second = Session(store: MemoryCredentialStore(), deviceName: "Two")
        await second.pair(hub: hub.info.pairingLink, code: "")
        #expect(second.inbox == nil)
        #expect(second.pairingError == HubError.pairingRejected.errorDescription)
    }
}
